package guestagent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"briard.io/shared/nodestorage"
)

// shrinkVolumeTo runs the steps the host asks for, in its order: the filesystem, the backing,
// then the disk cut to what the backing step says it needs (the host's own check is that it is
// no more than the size asked for), then the read that follows the cut.
func shrinkVolumeTo(v *volumeFake, to int64) (VolumeShrunk, error) {
	ctx := context.Background()
	if _, err := shrinkVolume(ctx, v, volumeShrinkRequest{Size: to, Step: shrinkFilesystem}); err != nil {
		return VolumeShrunk{}, err
	}
	b, err := shrinkVolume(ctx, v, volumeShrinkRequest{Size: to, Step: shrinkBacking})
	if err != nil {
		return b, err
	}
	if b.Needs <= 0 || b.Needs > to {
		return b, nil // the host cuts nothing on this answer; the test reads it
	}
	v.disk = to
	return shrinkVolume(ctx, v, volumeShrinkRequest{Size: to, Step: shrinkCut})
}

// cuts are the commands that take bytes away from a layer.
var cuts = [][]string{{"btrfs", "filesystem", "resize"}, {"lvreduce"}, {"pvmove"}, {"pvresize"}, {"cryptsetup", "resize"}}

func ranACut(v *volumeFake) []string {
	for _, c := range cuts {
		if v.ran(c...) {
			return c
		}
	}
	return nil
}

// ★ A volume shrunk to a size is laid out as one made at that size, with no cut having taken a
// byte the layer above it was using.
func TestVolumeShrinkLaysOutAsAFreshVolume(t *testing.T) {
	for _, encrypted := range []bool{true, false} {
		for _, c := range [][2]int64{{8, 4}, {40, 20}, {40, 4}, {200, 26}, {26, 24}, {5, 4}} {
			from, to := c[0]*gib, c[1]*gib
			v := newVolumeFake(t, from, from, encrypted)
			s, err := shrinkVolumeTo(v, to)
			if err != nil {
				t.Fatalf("encrypted=%v %d to %d GiB: %v\nruns = %v", encrypted, c[0], c[1], err, v.runs)
			}
			v.laidOutAsFresh(t, to, encrypted)
			if len(v.lost) != 0 {
				t.Errorf("encrypted=%v %d to %d GiB: %v", encrypted, c[0], c[1], v.lost)
			}
			if s.Disk != to || s.Data != v.data[0].len()*v.extent || s.Filesystem != s.Data || s.Target != s.Data {
				t.Errorf("encrypted=%v %d to %d GiB: reported %+v", encrypted, c[0], c[1], s)
			}
			// With encryption the layers end where the disk does; without, within an extent of it.
			if s.Needs > to || to-s.Needs >= v.extent || (encrypted && s.Needs != to) {
				t.Errorf("encrypted=%v %d to %d GiB: the layers need %d bytes of a disk of %d", encrypted, c[0], c[1], s.Needs, to)
			}
		}
	}
}

// The metadata LV is cut with the data it covers, and only then.
func TestVolumeShrinkReducesTheMetadataOnlyWhenItsShareShrinks(t *testing.T) {
	small := newVolumeFake(t, 8*gib, 8*gib, true)
	if _, err := shrinkVolumeTo(small, 4*gib); err != nil {
		t.Fatal(err)
	}
	if small.ran("lvreduce", "--fs", "ignore", "-f", "-l", "2", "briardvol/metadata") || small.meta.len() != 2 {
		t.Errorf("8 to 4 GiB changed the metadata LV's size: %v; runs = %v", small.meta, small.runs)
	}
	big := newVolumeFake(t, 40*gib, 40*gib, true)
	if big.meta.len() != 3 {
		t.Fatalf("a 40 GiB volume's metadata LV is %d extents, so this test cuts nothing", big.meta.len())
	}
	if _, err := shrinkVolumeTo(big, 8*gib); err != nil {
		t.Fatal(err)
	}
	if !big.ran("lvreduce", "--fs", "ignore", "-f", "-l", "2", "briardvol/metadata") || big.meta.len() != 2 {
		t.Errorf("40 to 8 GiB left the metadata LV at %v; runs = %v", big.meta, big.runs)
	}
}

// Given again on a volume already shrunk, every step reads its layer and changes none.
func TestVolumeShrinkGivenAgainChangesNothing(t *testing.T) {
	v := newVolumeFake(t, 40*gib, 40*gib, true)
	if _, err := shrinkVolumeTo(v, 8*gib); err != nil {
		t.Fatal(err)
	}
	v.runs = nil
	if _, err := shrinkVolumeTo(v, 8*gib); err != nil {
		t.Fatal(err)
	}
	if c := ranACut(v); c != nil {
		t.Errorf("the second run ran %v; runs = %v", c, v.runs)
	}
	v.laidOutAsFresh(t, 8*gib, true)
}

// ★ A restart at any step, before the step took effect or after, leaves a volume the same steps
// finish, and no cut on the way took a byte in use.
func TestVolumeShrinkResumesFromEveryStep(t *testing.T) {
	_, data, _ := freshLayout(8*gib - luksDataBytes)
	steps := []string{
		"btrfs filesystem resize",
		"lvreduce --fs ignore -f -l " + strconv.FormatInt(data.len(), 10) + " briardvol/data",
		"lvreduce --fs ignore -f -l 2 briardvol/metadata",
		"pvmove --alloc",
		"pvresize",
		"cryptsetup resize",
	}
	for _, step := range steps {
		for _, after := range []bool{false, true} {
			v := newVolumeFake(t, 40*gib, 40*gib, true)
			if after {
				v.failAfter = step
			} else {
				v.failAt = step
			}
			if _, err := shrinkVolumeTo(v, 8*gib); err == nil {
				t.Fatalf("%q (after=%v) was never reached, so the test cut nothing; runs = %v", step, after, v.runs)
			}
			if v.disk != 40*gib {
				t.Fatalf("%q (after=%v): the disk was cut after a step that failed", step, after)
			}
			if _, err := shrinkVolumeTo(v, 8*gib); err != nil {
				t.Fatalf("resuming after %q (after=%v): %v\nruns = %v", step, after, err, v.runs)
			}
			v.laidOutAsFresh(t, 8*gib, true)
			if len(v.lost) != 0 {
				t.Errorf("%q (after=%v): %v", step, after, v.lost)
			}
		}
	}
}

// ★ Nothing under the filesystem is cut until the filesystem has been read at or under the size
// the cut leaves: asked for the cuts first, or with a filesystem that cannot be read or is not
// mounted, the backing step refuses and changes nothing.
func TestVolumeShrinkCutsNothingUnderAFilesystemItHasNotReadSmaller(t *testing.T) {
	cases := map[string]func(v *volumeFake){
		"the filesystem still its old size":             func(v *volumeFake) {},
		"a filesystem a byte over":                      func(v *volumeFake) { _, d, _ := freshLayout(8*gib - luksDataBytes); v.fsSize = d.len()*v.extent + 4096 },
		"a filesystem that cannot be read":              func(v *volumeFake) { v.failAt = "btrfs filesystem show" },
		"a volume this node does not mount":             func(v *volumeFake) { v.mounted = false },
		"an encryption probe that cannot read the disk": func(v *volumeFake) { v.luks = luksUnreadable },
	}
	for name, breakIt := range cases {
		v := newVolumeFake(t, 40*gib, 40*gib, true)
		breakIt(v)
		s, err := shrinkVolume(context.Background(), v, volumeShrinkRequest{Size: 8 * gib, Step: shrinkBacking})
		if err == nil {
			t.Errorf("%s: the backing was cut: %+v", name, s)
		}
		if s.Needs != 0 {
			t.Errorf("%s: a refusal named %d bytes as what the disk can be cut to", name, s.Needs)
		}
		if c := ranACut(v); c != nil {
			t.Errorf("%s: ran %v; runs = %v", name, c, v.runs)
		}
		if len(v.lost) != 0 {
			t.Errorf("%s: %v", name, v.lost)
		}
	}
}

// A filesystem that holds more than the new size is btrfs's to refuse, and nothing under it is
// touched after that.
func TestVolumeShrinkOfAFullFilesystemCutsNothing(t *testing.T) {
	v := newVolumeFake(t, 40*gib, 40*gib, true)
	v.fsUsed = 10 * gib
	if _, err := shrinkVolumeTo(v, 8*gib); err == nil || !strings.Contains(err.Error(), "No space left") {
		t.Fatalf("err = %v, want the filesystem's refusal", err)
	}
	if v.ran("lvreduce") || v.ran("pvmove") || v.ran("pvresize") || v.ran("cryptsetup", "resize") {
		t.Errorf("a layer was cut under a filesystem that did not shrink; runs = %v", v.runs)
	}
	v.laidOutAsFresh(t, 40*gib, true)
}

// What is refused is refused before any layer is changed.
func TestVolumeShrinkRefusals(t *testing.T) {
	cases := map[string]func(v *volumeFake) int64{
		"a replicated volume": func(v *volumeFake) int64 {
			raw, _ := json.Marshal(demoSpec(nodestorage.ModeAuto, false))
			_ = v.WriteFile(nodestorage.Path, raw)
			return 8 * gib
		},
		"a data LV in two segments": func(v *volumeFake) int64 {
			v.data = []extents{{0, 500}, {600, v.data[0].last}}
			v.fsSize = 8 * gib / 2 // under the target, so only the layout stands in the way
			return 8 * gib
		},
		"a data LV that does not start the PV": func(v *volumeFake) int64 { v.data[0].first = 1; v.fsSize = 4 * gib; return 8 * gib },
		"no spec":                              func(v *volumeFake) int64 { delete(v.files, nodestorage.Path); return 8 * gib },
		"no size":                              func(v *volumeFake) int64 { return 0 },
		"a size over the disk's":               func(v *volumeFake) int64 { return 41 * gib },
		"a size that leaves no room":           func(v *volumeFake) int64 { return luksDataBytes + volumeLVMHead },
	}
	for name, breakIt := range cases {
		for _, step := range []string{shrinkPlan, shrinkFilesystem, shrinkBacking} {
			v := newVolumeFake(t, 40*gib, 40*gib, true)
			size := breakIt(v)
			// The filesystem's own step does not read the LVs: a layout that is not ours is the
			// backing step's to refuse, which is the one that would cut it.
			if step != shrinkBacking && strings.HasPrefix(name, "a data LV") {
				continue
			}
			if _, err := shrinkVolume(context.Background(), v, volumeShrinkRequest{Size: size, Step: step}); err == nil {
				t.Errorf("%s, %s: not refused", name, step)
			}
			if c := ranACut(v); c != nil {
				t.Errorf("%s, %s: ran %v; runs = %v", name, step, c, v.runs)
			}
		}
	}
	v := newVolumeFake(t, 40*gib, 40*gib, true)
	if _, err := shrinkVolume(context.Background(), v, volumeShrinkRequest{Size: 8 * gib, Step: "everything"}); err == nil {
		t.Error("a step that does not exist was not refused")
	}
}

// The plan changes nothing and says what the host decides by: the filesystem's size, the size a
// disk of the new size leaves it, and what it can still take.
func TestVolumeShrinkPlan(t *testing.T) {
	v := newVolumeFake(t, 40*gib, 40*gib, true)
	v.fsUsed = 3 * gib
	p, err := shrinkVolume(context.Background(), v, volumeShrinkRequest{Size: 8 * gib, Step: shrinkPlan})
	if err != nil {
		t.Fatal(err)
	}
	_, data, _ := freshLayout(8*gib - luksDataBytes)
	if p.Disk != 40*gib || p.Filesystem != v.fsSize || p.Target != data.len()*v.extent || p.Free != v.fsSize-3*gib || p.Needs != 0 {
		t.Errorf("plan = %+v", p)
	}
	if c := ranACut(v); c != nil {
		t.Errorf("the plan ran %v", c)
	}
	v.laidOutAsFresh(t, 40*gib, true)
}

// The read after the cut waits for the kernel to report the disk at its new size, and is an
// error while it does not: the host is not told a disk is cut that the guest still sees whole.
func TestVolumeShrinkCutStepWaitsForTheDisk(t *testing.T) {
	v := newVolumeFake(t, 40*gib, 40*gib, true)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := shrinkVolume(ctx, v, volumeShrinkRequest{Size: 8 * gib, Step: shrinkCut}); err == nil {
		t.Error("the cut step answered for a disk the kernel still sees at its old size")
	}
}
