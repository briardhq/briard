package guestagent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"briard.io/shared/nodestorage"
)

// Growing the data volume, the guest's half: the host has grown the disk's file and told QEMU its
// new size, and this takes every layer above the disk out to it, while the apps run.
//
// Two steps, kept apart because they belong to different nodes of a flock: the backing (the
// encrypted mapping, the PV, the two LVs) is every node's own, and the filesystem is mounted on
// one node only. On a lone node both run here, one after the other.
//
// Every step reads what its layer holds, does nothing when it is already there, and reads the
// result back as a size: a command's exit code says it ran, not what the layer now is, and the
// step above builds on the number. So the whole ladder can be given again after a restart at any
// point, which is how the host resumes one.
//
// The sizes are the ones a fresh volume is built with (buildTier): the metadata LV's share is
// computed from the whole VG and sits at the end of the PV, the data LV is everything before it
// in one segment. A volume grown to a size is laid out as one made at that size.

// volumeGrowWait bounds how long the kernel may take to report the size the host resized the
// disk to, as stateGrowWait does for the state disk.
const volumeGrowWait = 10 * time.Second

type volumeGrowRequest struct {
	// Size is the disk's size in bytes as the host resized it: what the kernel must report before
	// anything above the disk is touched.
	Size int64 `json:"size"`
}

// VolumeGrown is volume.grow's answer: what each layer holds once the ladder has run, in bytes,
// for the host to check against what it asked for.
type VolumeGrown struct {
	Disk int64 `json:"disk"` // the data disk, as the kernel sees it
	Data int64 `json:"data"` // the data LV
	// Filesystem is the mounted filesystem's size, 0 on a node that does not mount the volume.
	Filesystem int64 `json:"filesystem"`
}

// growVolume is volume.grow: the backing, then the filesystem where it is mounted.
func growVolume(ctx context.Context, x Executor, size int64) (VolumeGrown, error) {
	var g VolumeGrown
	if size <= 0 {
		return g, fmt.Errorf("%s: need a size", verbVolumeGrow)
	}
	raw, err := x.ReadFile(nodestorage.Path)
	if err != nil {
		return g, fmt.Errorf("%s: read %s: %w", verbVolumeGrow, nodestorage.Path, err)
	}
	spec, err := nodestorage.Parse(raw)
	if err != nil {
		return g, fmt.Errorf("%s: %w", verbVolumeGrow, err)
	}
	t, ok := spec.Tier(nodestorage.TierData)
	if !ok {
		return g, fmt.Errorf("%s: this node holds no data volume", verbVolumeGrow)
	}
	// A replicated volume's size is every member's, and the device above the LV is DRBD's to
	// resize once all of them have grown. Nothing here does that, so one member is not grown alone.
	if spec.Resource.Replicated {
		return g, fmt.Errorf("%s: this node's volume is replicated, and a replicated volume is not grown one member at a time", verbVolumeGrow)
	}
	if g.Disk, err = awaitDiskSize(ctx, x, t.Device, size); err != nil {
		return g, err
	}
	if g.Data, err = growBacking(ctx, x, t, spec.Resource.MaxPeers, g.Disk); err != nil {
		return g, err
	}
	if g.Filesystem, err = growFilesystem(ctx, x, t, g.Data); err != nil {
		return g, err
	}
	return g, nil
}

// awaitDiskSize waits until the kernel reports the disk at least size bytes, and returns what it
// reports. Waiting on the size is what makes the order certain: a step that ran before the
// kernel saw the new capacity would find nothing to do and say so.
func awaitDiskSize(ctx context.Context, x Executor, dev string, size int64) (int64, error) {
	deadline := time.Now().Add(volumeGrowWait)
	for {
		have, err := blockSize(ctx, x, dev)
		if err != nil {
			return 0, err
		}
		if have >= size {
			return have, nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("%s: %s is still %d bytes, not %d, after %s", verbVolumeGrow, dev, have, size, volumeGrowWait)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// blockSize is a block device's size in bytes as the kernel has it.
func blockSize(ctx context.Context, x Executor, dev string) (int64, error) {
	out, err := x.Run(ctx, "blockdev", "--getsize64", dev)
	if err != nil {
		return 0, fmt.Errorf("blockdev --getsize64 %s: %w: %s", dev, err, strings.TrimSpace(string(out)))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	n, err := strconv.ParseInt(strings.TrimSpace(lines[len(lines)-1]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("blockdev --getsize64 %s said %q", dev, strings.TrimSpace(string(out)))
	}
	return n, nil
}

// growBacking takes the tier's backing out to a disk of disk bytes and returns the data LV's
// size: the encrypted mapping, the PV, the metadata LV (extended, then moved to the PV's new
// end), and the data LV into the room the move left, still one segment.
//
// The metadata LV goes first and is moved, not left where it is, because it sits right where the
// data LV has to extend to stay contiguous; and it is extended before it is moved because the
// room next to it is the only room that keeps it one segment.
func growBacking(ctx context.Context, x Executor, t nodestorage.Tier, maxPeers int, disk int64) (int64, error) {
	run := func(name string, args ...string) error {
		out, err := x.Run(ctx, name, args...)
		if err != nil {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	pv := t.Device
	switch isLuks(ctx, x, t.Device) {
	case luksUnreadable:
		// Not "no encryption here": going on would resize the PV on the raw disk underneath a
		// mapping this node could not rule out.
		return 0, fmt.Errorf("cryptsetup could not read %s: not growing a volume whose encryption cannot be told", t.Device)
	case luksFormatted:
		pv = cryptDevice(t)
		want := disk - luksDataBytes
		have, err := blockSize(ctx, x, pv)
		if err != nil {
			return 0, err
		}
		if have < want {
			// The mapping is resized with the key the open used: the passphrase in the header's
			// token. Without a size it takes the whole device.
			pass, err := clearKey(ctx, x, t.Device)
			if err != nil {
				return 0, err
			}
			if err := withKeyFile(x, pass, func(key string) error {
				return run("cryptsetup", "resize", "--key-file", key, cryptName(t))
			}); err != nil {
				return 0, err
			}
			if have, err = blockSize(ctx, x, pv); err != nil {
				return 0, err
			}
			if have != want {
				return 0, fmt.Errorf("%s is %d bytes after cryptsetup resize, not the %d a disk of %d leaves it", pv, have, want, disk)
			}
		}
	}

	if err := run("pvresize", pv); err != nil {
		return 0, err
	}
	// A move a restart interrupted is in the VG's own metadata, and LVM finishes it when asked:
	// the placements read below are only the LVs' own once it has.
	moving, err := pvmoveInFlight(ctx, x, t.VG)
	if err != nil {
		return 0, err
	}
	if moving {
		if err := run("pvmove"); err != nil {
			return 0, err
		}
	}

	extent, total, err := vgExtents(ctx, x, t.VG)
	if err != nil {
		return 0, err
	}
	meta := metadataExtents(total*extent, extent, maxPeers)
	if meta >= total {
		return 0, fmt.Errorf("%s has %d extents of %d bytes and the metadata alone needs %d", t.VG, total, extent, meta)
	}
	data := total - meta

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
	if dataAt.len() > data || metaAt.len() > meta {
		return 0, fmt.Errorf("%s holds %d data and %d metadata extents, more than the %d and %d a PV of %d extents gives them: this grows a volume and never shrinks one", t.VG, dataAt.len(), metaAt.len(), data, meta, total)
	}

	if metaAt.len() < meta {
		// Contiguous, so LVM refuses where the extents next to it are not free, and the LV stays
		// one segment or the step fails.
		if err := run("lvextend", "--alloc", "contiguous", "-l", strconv.FormatInt(meta, 10), t.VG+"/"+t.MetaLV); err != nil {
			return 0, err
		}
		if metaAt, err = lvPlacement(ctx, x, t.VG, t.MetaLV); err != nil {
			return 0, err
		}
		if metaAt.len() != meta {
			return 0, fmt.Errorf("%s/%s is %d extents after lvextend, not %d", t.VG, t.MetaLV, metaAt.len(), meta)
		}
	}
	if end := (extents{first: data, last: total - 1}); metaAt != end {
		if metaAt.last >= end.first {
			return 0, fmt.Errorf("%s/%s at extents %d-%d overlaps where it moves to, %d-%d: the PV grew by less than the metadata's size", t.VG, t.MetaLV, metaAt.first, metaAt.last, end.first, end.last)
		}
		// `--alloc anywhere` is what lets a move land on the PV it left.
		if err := run("pvmove", "--alloc", "anywhere", "-n", t.VG+"/"+t.MetaLV, metaAt.on(pv), end.on(pv)); err != nil {
			return 0, err
		}
		if metaAt, err = lvPlacement(ctx, x, t.VG, t.MetaLV); err != nil {
			return 0, err
		}
		if metaAt != end {
			return 0, fmt.Errorf("%s/%s is at extents %d-%d after pvmove, not %d-%d", t.VG, t.MetaLV, metaAt.first, metaAt.last, end.first, end.last)
		}
	}
	if dataAt.len() < data {
		if err := run("lvextend", "--alloc", "contiguous", "-l", strconv.FormatInt(data, 10), t.VG+"/"+t.LV); err != nil {
			return 0, err
		}
		if dataAt, err = lvPlacement(ctx, x, t.VG, t.LV); err != nil {
			return 0, err
		}
		if want := (extents{first: 0, last: data - 1}); dataAt != want {
			return 0, fmt.Errorf("%s/%s is at extents %d-%d after lvextend, not %d-%d", t.VG, t.LV, dataAt.first, dataAt.last, want.first, want.last)
		}
	}
	return blockSize(ctx, x, t.Mapper())
}

// extents is a run of physical extents on the PV, both ends included.
type extents struct{ first, last int64 }

func (e extents) len() int64 { return e.last - e.first + 1 }

// on names the run the way LVM's commands take one: the PV, then first-last.
func (e extents) on(pv string) string {
	return pv + ":" + strconv.FormatInt(e.first, 10) + "-" + strconv.FormatInt(e.last, 10)
}

// lvPlacement reads where an LV sits on the PV, and refuses an LV in more than one segment: the
// data LV is one linear segment by construction, which is what lets its backing be moved under a
// device that never notices, and a layout that is not that one is not grown.
func lvPlacement(ctx context.Context, x Executor, vg, lv string) (extents, error) {
	out, err := x.Run(ctx, "lvs", "--noheadings", "--segments", "-o", "seg_pe_ranges", vg+"/"+lv)
	if err != nil {
		return extents{}, fmt.Errorf("lvs %s/%s: %w: %s", vg, lv, err, strings.TrimSpace(string(out)))
	}
	// LVM's warnings come on stderr ahead of the report (vgExtents), so a segment is a line that
	// parses as one, and anything else is not counted.
	var segs []extents
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 1 {
			continue
		}
		_, r, ok := cutLast(f[0], ":")
		if !ok {
			continue
		}
		a, b, ok := strings.Cut(r, "-")
		if !ok {
			continue
		}
		first, err1 := strconv.ParseInt(a, 10, 64)
		last, err2 := strconv.ParseInt(b, 10, 64)
		if err1 != nil || err2 != nil || last < first {
			continue
		}
		segs = append(segs, extents{first: first, last: last})
	}
	if len(segs) != 1 {
		return extents{}, fmt.Errorf("lvs %s/%s: expected one segment, read %d from %q", vg, lv, len(segs), strings.TrimSpace(string(out)))
	}
	return segs[0], nil
}

// cutLast is strings.Cut at the last sep: a device path may hold a colon, its extent range not.
func cutLast(s, sep string) (before, after string, found bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

// pvmoveInFlight reports whether the VG holds a move LVM has not finished: its temporary LV,
// which `lvs -a` shows in brackets, is there for as long as the move is.
func pvmoveInFlight(ctx context.Context, x Executor, vg string) (bool, error) {
	out, err := x.Run(ctx, "lvs", "-a", "--noheadings", "-o", "lv_name", vg)
	if err != nil {
		return false, fmt.Errorf("lvs -a %s: %w: %s", vg, err, strings.TrimSpace(string(out)))
	}
	for _, f := range strings.Fields(string(out)) {
		if strings.HasPrefix(f, "[pvmove") {
			return true, nil
		}
	}
	return false, nil
}

// growFilesystem has the filesystem on the data LV take the LV's size, where this node mounts
// it, and returns the filesystem's size; 0, and nothing done, on a node that does not mount the
// volume, which is not a failure: the node that does grows it.
func growFilesystem(ctx context.Context, x Executor, t nodestorage.Tier, data int64) (int64, error) {
	out, err := x.Run(ctx, "findmnt", "-no", "SOURCE", "--mountpoint", dataMountRoot)
	if err != nil || strings.TrimSpace(string(out)) != t.Mapper() {
		return 0, nil
	}
	have, err := btrfsDeviceSize(ctx, x)
	if err != nil {
		return 0, err
	}
	if have < data {
		if out, err := x.Run(ctx, "btrfs", "filesystem", "resize", "max", dataMountRoot); err != nil {
			return 0, fmt.Errorf("btrfs filesystem resize max %s: %w: %s", dataMountRoot, err, strings.TrimSpace(string(out)))
		}
		if have, err = btrfsDeviceSize(ctx, x); err != nil {
			return 0, err
		}
	}
	// btrfs keeps whole sectors, so it may sit a fraction of one under the device.
	if have > data || data-have >= 1<<20 {
		return 0, fmt.Errorf("the filesystem at %s is %d bytes on a volume of %d", dataMountRoot, have, data)
	}
	return have, nil
}

// btrfsDeviceSize is the size the mounted filesystem gives its one device, in bytes: the `size`
// on the `devid` line of `btrfs filesystem show`.
func btrfsDeviceSize(ctx context.Context, x Executor) (int64, error) {
	out, err := x.Run(ctx, "btrfs", "filesystem", "show", "--raw", dataMountRoot)
	if err != nil {
		return 0, fmt.Errorf("btrfs filesystem show %s: %w: %s", dataMountRoot, err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 4 && f[0] == "devid" && f[2] == "size" {
			if n, err := strconv.ParseInt(f[3], 10, 64); err == nil {
				return n, nil
			}
		}
	}
	return 0, fmt.Errorf("btrfs filesystem show %s: no device size in %q", dataMountRoot, strings.TrimSpace(string(out)))
}

// VolumeGrow has the guest take the data volume out to a disk the host has grown to size bytes,
// and reports what each layer then holds.
func (g *Client) VolumeGrow(ctx context.Context, size int64) (VolumeGrown, error) {
	var r VolumeGrown
	err := g.c.Call(ctx, verbVolumeGrow, volumeGrowRequest{Size: size}, &r)
	return r, err
}

// SupportsVolumeGrow reports whether the guest can grow the data volume.
func (g *Client) SupportsVolumeGrow() bool { return g.Supports(verbVolumeGrow) }
