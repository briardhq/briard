package guestagent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"briard.io/shared/nodestorage"
)

// Shrinking the data volume, the guest's half: every layer above the disk taken down to what a
// disk of the new size holds, while the apps run, before the host cuts the disk.
//
// It is the grow's ladder from the top: the filesystem first, then the data LV, the metadata LV
// moved down against it, the PV, the encrypted mapping. Done in that order every state between
// two steps is a volume that mounts, the upper layer smaller than the one under it, which is
// what a restart leaves and what the same steps finish.
//
// A grow that stops half-way leaves room nothing uses. A shrink is a row of cuts, and no layer
// asks the one above it whether the bytes it gives up are in use: LVM cuts an LV under a mounted
// filesystem when told to, and cryptsetup cuts a mapping under a PV. So each cut here is made
// only after the layer above it was read at or under the size the cut leaves, and a read that
// fails is an error, never a size.
//
// Only the filesystem's step takes time: it moves what is stored past the new end. The host asks
// for it apart from the cuts, so it can be cancelled (the request's context ends, and the btrfs
// that was moving is killed, which leaves the filesystem its old size) up to the moment the
// first cut is asked for.
//
// The sizes are the ones a fresh volume of the new size is built with, as the grow's are.

// The steps of volume.shrink, asked for one at a time by the host.
const (
	// shrinkPlan changes nothing: what the volume holds, and what a disk of the size would leave it.
	shrinkPlan = "plan"
	// shrinkFilesystem takes the filesystem down, moving what is stored past its new end.
	shrinkFilesystem = "filesystem"
	// shrinkBacking cuts the layers under the filesystem, each after a read of the one above.
	shrinkBacking = "backing"
	// shrinkCut is given once the host has cut the disk: it waits for the kernel to report the
	// smaller disk, and changes nothing.
	shrinkCut = "cut"
)

type volumeShrinkRequest struct {
	// Size is the size in bytes the data disk goes to.
	Size int64  `json:"size"`
	Step string `json:"step"`
}

// VolumeShrunk is volume.shrink's answer, in bytes: what each layer holds after the step, for
// the host to check before it goes on.
type VolumeShrunk struct {
	Disk       int64 `json:"disk"`       // the data disk, as the kernel sees it
	Data       int64 `json:"data"`       // the data LV
	Filesystem int64 `json:"filesystem"` // the mounted filesystem
	// Target is the filesystem's size on a disk of the size asked for.
	Target int64 `json:"target"`
	// Free is what the filesystem can still take, by its own lower estimate. Read by the plan.
	Free int64 `json:"free"`
	// Needs is how much of the disk, from its start, the layers above it occupy: the size the
	// disk can be cut to. Set by the backing step and the cut step, 0 from the others.
	Needs int64 `json:"needs"`
}

// shrinkTarget is where every layer stands on a disk of a given size.
type shrinkTarget struct {
	luks   bool
	pv     string // the PV's device: the mapping, or the disk itself where there is no encryption
	pvSize int64  // the PV's device, in bytes
	extent int64
	total  int64 // the PV's extents
	meta   int64 // the metadata LV's
	data   int64 // the data LV's
}

func (s shrinkTarget) fs() int64 { return s.data * s.extent }

// shrinkVolume is volume.shrink.
func shrinkVolume(ctx context.Context, x Executor, req volumeShrinkRequest) (VolumeShrunk, error) {
	var r VolumeShrunk
	fail := func(format string, a ...any) (VolumeShrunk, error) {
		return r, fmt.Errorf("%s: %s", verbVolumeShrink, fmt.Sprintf(format, a...))
	}
	if req.Size <= 0 {
		return fail("need a size")
	}
	raw, err := x.ReadFile(nodestorage.Path)
	if err != nil {
		return fail("read %s: %v", nodestorage.Path, err)
	}
	spec, err := nodestorage.Parse(raw)
	if err != nil {
		return fail("%v", err)
	}
	t, ok := spec.Tier(nodestorage.TierData)
	if !ok {
		return fail("this node holds no data volume")
	}
	// A replicated volume's size is every member's, and the metadata LV under it is in use.
	if spec.Resource.Replicated {
		return fail("this node's volume is replicated, and a replicated volume is not shrunk one member at a time")
	}
	// The filesystem is the layer every cut below answers to, so a node that does not mount the
	// volume has nothing to read and shrinks nothing.
	if out, err := x.Run(ctx, "findmnt", "-no", "SOURCE", "--mountpoint", dataMountRoot); err != nil || strings.TrimSpace(string(out)) != t.Mapper() {
		return fail("the data volume is not mounted at %s on this node", dataMountRoot)
	}
	if r.Disk, err = blockSize(ctx, x, t.Device); err != nil {
		return fail("%v", err)
	}
	if req.Step == shrinkCut {
		if r.Disk, err = awaitDiskCut(ctx, x, t.Device, req.Size); err != nil {
			return fail("%v", err)
		}
	} else if r.Disk < req.Size {
		return fail("%s is %d bytes, already under the %d asked for", t.Device, r.Disk, req.Size)
	}
	to, err := shrinkTargetOf(ctx, x, t, spec.Resource.MaxPeers, req.Size)
	if err != nil {
		return fail("%v", err)
	}
	r.Target = to.fs()

	switch req.Step {
	case shrinkPlan:
		if r.Free, err = btrfsFreeMin(ctx, x); err != nil {
			return fail("%v", err)
		}
	case shrinkFilesystem:
		if err := shrinkFilesystemTo(ctx, x, to.fs()); err != nil {
			return fail("%v", err)
		}
	case shrinkBacking:
		if r.Needs, err = shrinkBackingTo(ctx, x, t, to); err != nil {
			return fail("%v", err)
		}
	case shrinkCut:
		if r.Needs, err = diskNeeded(ctx, x, t, to); err != nil {
			return fail("%v", err)
		}
	default:
		return fail("no step %q", req.Step)
	}
	if r.Data, err = blockSize(ctx, x, t.Mapper()); err != nil {
		return fail("%v", err)
	}
	if r.Filesystem, err = btrfsDeviceSize(ctx, x); err != nil {
		return fail("%v", err)
	}
	return r, nil
}

// awaitDiskCut waits until the kernel reports the disk at exactly size bytes, as awaitDiskSize
// waits for a grown one.
func awaitDiskCut(ctx context.Context, x Executor, dev string, size int64) (int64, error) {
	deadline := time.Now().Add(volumeGrowWait)
	for {
		have, err := blockSize(ctx, x, dev)
		if err != nil {
			return 0, err
		}
		if have == size {
			return have, nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("%s is %d bytes, not %d, %s after it was cut", dev, have, size, volumeGrowWait)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// shrinkTargetOf computes the layout buildTier gives a disk of size bytes, from what LVM says of
// this PV: its extent size and where its first extent starts.
func shrinkTargetOf(ctx context.Context, x Executor, t nodestorage.Tier, maxPeers int, size int64) (shrinkTarget, error) {
	to := shrinkTarget{pv: t.Device, pvSize: size}
	switch isLuks(ctx, x, t.Device) {
	case luksUnreadable:
		return to, fmt.Errorf("cryptsetup could not read %s: not shrinking a volume whose encryption cannot be told", t.Device)
	case luksFormatted:
		to.luks, to.pv, to.pvSize = true, cryptDevice(t), size-luksDataBytes
	}
	var err error
	if to.extent, _, err = vgExtents(ctx, x, t.VG); err != nil {
		return to, err
	}
	start, err := pvFirstExtent(ctx, x, to.pv)
	if err != nil {
		return to, err
	}
	if to.extent <= 0 || to.pvSize <= start {
		return to, fmt.Errorf("a disk of %d bytes leaves the volume no room", size)
	}
	to.total = (to.pvSize - start) / to.extent
	to.meta = metadataExtents(to.total*to.extent, to.extent, maxPeers)
	to.data = to.total - to.meta
	if to.data <= 0 {
		return to, fmt.Errorf("a disk of %d bytes holds %d extents and the metadata alone needs %d", size, to.total, to.meta)
	}
	return to, nil
}

// pvFirstExtent is where the PV's first extent starts on its device, in bytes: what LVM keeps
// for itself ahead of it.
func pvFirstExtent(ctx context.Context, x Executor, pv string) (int64, error) {
	out, err := x.Run(ctx, "pvs", "--noheadings", "--nosuffix", "--units", "b", "-o", "pe_start", pv)
	if err != nil {
		return 0, fmt.Errorf("pvs %s: %w: %s", pv, err, strings.TrimSpace(string(out)))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	n, err := strconv.ParseInt(strings.TrimSpace(lines[len(lines)-1]), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("pvs %s: cannot read where its extents start from %q", pv, strings.TrimSpace(string(out)))
	}
	return n, nil
}

// btrfsFreeMin is the filesystem's own lower estimate of what it can still take, in bytes: the
// `min` beside "Free (estimated)" in `btrfs filesystem usage`.
func btrfsFreeMin(ctx context.Context, x Executor) (int64, error) {
	out, err := x.Run(ctx, "btrfs", "filesystem", "usage", "-b", dataMountRoot)
	if err != nil {
		return 0, fmt.Errorf("btrfs filesystem usage %s: %w: %s", dataMountRoot, err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "Free (estimated):") {
			continue
		}
		if _, m, ok := strings.Cut(line, "(min:"); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m), ")")), 10, 64); err == nil {
				return n, nil
			}
		}
	}
	return 0, fmt.Errorf("btrfs filesystem usage %s: no free estimate in %q", dataMountRoot, strings.TrimSpace(string(out)))
}

// shrinkFilesystemTo takes the mounted filesystem down to size bytes, and does nothing to one
// already there. btrfs moves what is stored past the new end and refuses by itself when it does
// not fit; the size is read back, since the step under this one cuts by it.
func shrinkFilesystemTo(ctx context.Context, x Executor, size int64) error {
	have, err := btrfsDeviceSize(ctx, x)
	if err != nil {
		return err
	}
	if have <= size {
		return nil
	}
	if out, err := x.Run(ctx, "btrfs", "filesystem", "resize", strconv.FormatInt(size, 10), dataMountRoot); err != nil {
		return fmt.Errorf("btrfs filesystem resize %d %s: %w: %s", size, dataMountRoot, err, strings.TrimSpace(string(out)))
	}
	if have, err = btrfsDeviceSize(ctx, x); err != nil {
		return err
	}
	if have > size {
		return fmt.Errorf("the filesystem at %s is %d bytes after its shrink to %d", dataMountRoot, have, size)
	}
	return nil
}

// shrinkBackingTo cuts the layers under the filesystem down to the target and returns how much
// of the disk they then occupy. Each cut follows a read of the layer above it, taken here and
// not handed in: the filesystem before the data LV, the LVs' places before the PV, the PV before
// the mapping.
func shrinkBackingTo(ctx context.Context, x Executor, t nodestorage.Tier, to shrinkTarget) (int64, error) {
	run := func(name string, args ...string) error {
		out, err := x.Run(ctx, name, args...)
		if err != nil {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	fs, err := btrfsDeviceSize(ctx, x)
	if err != nil {
		return 0, err
	}
	if fs > to.fs() {
		return 0, fmt.Errorf("the filesystem at %s is %d bytes, more than the %d this leaves its volume: nothing under it is cut", dataMountRoot, fs, to.fs())
	}

	// A move a restart interrupted is finished first, as the grow does: the places read below
	// are the LVs' own only once it has.
	moving, err := pvmoveInFlight(ctx, x, t.VG)
	if err != nil {
		return 0, err
	}
	if moving {
		if err := run("pvmove"); err != nil {
			return 0, err
		}
	}
	_, total, err := vgExtents(ctx, x, t.VG)
	if err != nil {
		return 0, err
	}
	dataAt, err := lvPlacement(ctx, x, t.VG, t.LV)
	if err != nil {
		return 0, err
	}
	metaAt, err := lvPlacement(ctx, x, t.VG, t.MetaLV)
	if err != nil {
		return 0, err
	}
	if dataAt.first != 0 {
		return 0, fmt.Errorf("%s/%s starts at extent %d, not at the start of the PV: not a layout this node built", t.VG, t.LV, dataAt.first)
	}
	if total < to.total || dataAt.len() < to.data || metaAt.len() < to.meta {
		return 0, fmt.Errorf("%s holds %d extents, %d of data and %d of metadata, fewer than the %d, %d and %d asked for: this shrinks a volume and never grows one", t.VG, total, dataAt.len(), metaAt.len(), to.total, to.data, to.meta)
	}

	if dataAt.len() > to.data {
		// LVM refuses to reduce an LV under a mounted btrfs unless told to ignore the filesystem,
		// and then checks nothing: the read above is the check.
		if err := run("lvreduce", "--fs", "ignore", "-f", "-l", strconv.FormatInt(to.data, 10), t.VG+"/"+t.LV); err != nil {
			return 0, err
		}
		if dataAt, err = lvPlacement(ctx, x, t.VG, t.LV); err != nil {
			return 0, err
		}
		if want := (extents{first: 0, last: to.data - 1}); dataAt != want {
			return 0, fmt.Errorf("%s/%s is at extents %d-%d after lvreduce, not %d-%d", t.VG, t.LV, dataAt.first, dataAt.last, want.first, want.last)
		}
	}
	// The metadata LV holds nothing on a volume that is not replicated, which is the only kind
	// this runs on, so it is cut to its share and moved without a read of what is in it.
	if metaAt.len() > to.meta {
		if err := run("lvreduce", "--fs", "ignore", "-f", "-l", strconv.FormatInt(to.meta, 10), t.VG+"/"+t.MetaLV); err != nil {
			return 0, err
		}
		if metaAt, err = lvPlacement(ctx, x, t.VG, t.MetaLV); err != nil {
			return 0, err
		}
		if metaAt.len() != to.meta {
			return 0, fmt.Errorf("%s/%s is %d extents after lvreduce, not %d", t.VG, t.MetaLV, metaAt.len(), to.meta)
		}
	}
	if end := (extents{first: to.data, last: to.total - 1}); metaAt != end {
		if metaAt.first <= end.last {
			return 0, fmt.Errorf("%s/%s at extents %d-%d overlaps where it moves to, %d-%d: the PV shrinks by less than the metadata's size", t.VG, t.MetaLV, metaAt.first, metaAt.last, end.first, end.last)
		}
		if err := run("pvmove", "--alloc", "anywhere", "-n", t.VG+"/"+t.MetaLV, metaAt.on(to.pv), end.on(to.pv)); err != nil {
			return 0, err
		}
		if metaAt, err = lvPlacement(ctx, x, t.VG, t.MetaLV); err != nil {
			return 0, err
		}
		if metaAt != end {
			return 0, fmt.Errorf("%s/%s is at extents %d-%d after pvmove, not %d-%d", t.VG, t.MetaLV, metaAt.first, metaAt.last, end.first, end.last)
		}
	}

	if total > to.total {
		// LVM refuses this by itself while an extent past the new end is in use; both LVs were
		// just read under it.
		if err := run("pvresize", "-y", "--setphysicalvolumesize", strconv.FormatInt(to.pvSize, 10)+"b", to.pv); err != nil {
			return 0, err
		}
		if _, total, err = vgExtents(ctx, x, t.VG); err != nil {
			return 0, err
		}
		if total != to.total {
			return 0, fmt.Errorf("%s holds %d extents after pvresize, not %d", t.VG, total, to.total)
		}
	}

	if to.luks {
		have, err := blockSize(ctx, x, to.pv)
		if err != nil {
			return 0, err
		}
		if have < to.pvSize {
			return 0, fmt.Errorf("%s is %d bytes, under the %d a disk of this size leaves it", to.pv, have, to.pvSize)
		}
		if have > to.pvSize {
			// The PV was read at its new extent count above, which is what the mapping is cut to.
			pass, err := clearKey(ctx, x, t.Device)
			if err != nil {
				return 0, err
			}
			if err := withKeyFile(x, pass, func(key string) error {
				return run("cryptsetup", "resize", "--key-file", key, "--size", strconv.FormatInt(to.pvSize/512, 10), cryptName(t))
			}); err != nil {
				return 0, err
			}
			if have, err = blockSize(ctx, x, to.pv); err != nil {
				return 0, err
			}
			if have != to.pvSize {
				return 0, fmt.Errorf("%s is %d bytes after cryptsetup resize, not %d", to.pv, have, to.pvSize)
			}
		}
	}
	return diskNeeded(ctx, x, t, to)
}

// diskNeeded reads how much of the disk, from its start, the layers above it occupy: the mapping
// and the header ahead of it, or without encryption the PV's extents and what LVM keeps ahead
// of them. It is read, not computed from the target, because the host cuts the disk by it.
func diskNeeded(ctx context.Context, x Executor, t nodestorage.Tier, to shrinkTarget) (int64, error) {
	if to.luks {
		have, err := blockSize(ctx, x, to.pv)
		if err != nil {
			return 0, err
		}
		return have + luksDataBytes, nil
	}
	extent, total, err := vgExtents(ctx, x, t.VG)
	if err != nil {
		return 0, err
	}
	start, err := pvFirstExtent(ctx, x, to.pv)
	if err != nil {
		return 0, err
	}
	return start + total*extent, nil
}

// VolumeShrink asks the guest for one step of taking the data volume down to a disk of size
// bytes, and reports what each layer then holds.
func (g *Client) VolumeShrink(ctx context.Context, size int64, step string) (VolumeShrunk, error) {
	var r VolumeShrunk
	err := g.c.Call(ctx, verbVolumeShrink, volumeShrinkRequest{Size: size, Step: step}, &r)
	return r, err
}

// SupportsVolumeShrink reports whether the guest can shrink the data volume.
func (g *Client) SupportsVolumeShrink() bool { return g.Supports(verbVolumeShrink) }

// The steps, for the host to name.
const (
	VolumeShrinkPlan       = shrinkPlan
	VolumeShrinkFilesystem = shrinkFilesystem
	VolumeShrinkBacking    = shrinkBacking
	VolumeShrinkCut        = shrinkCut
)
