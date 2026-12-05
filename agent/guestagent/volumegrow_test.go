package guestagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"briard.io/shared/nodestorage"
)

// volumeFake is a storageFake that holds a volume: a disk, the mapping on it, the PV's extents
// and where the two LVs sit, and the filesystem's size. Its commands change that state the way
// the real ones do and refuse what the real ones refuse, so a test reads the layout the ladder
// left, not the commands it ran.
type volumeFake struct {
	*storageFake
	disk      int64 // the data disk
	crypt     int64 // the mapping; 0 on a volume without encryption
	extent    int64
	total     int64 // the PV's extents, as pvresize last left them
	data      []extents
	meta      extents
	moveTo    *extents // a move LVM holds unfinished
	mounted   bool
	fsSize    int64
	fsUsed    int64    // what the filesystem holds; it cannot be shrunk under it
	lost      []string // every cut that took bytes a layer above was using: what a shrink must never do
	failAfter string   // a command, as "name sub": it takes effect once and then fails, as one cut short by a restart
	failAt    string   // ...or fails before it takes effect
}

const (
	gib           = int64(1) << 30
	volumeExtent  = int64(4) << 20
	volumeLVMHead = int64(1) << 20 // what LVM keeps at the start of a PV
)

// freshLayout is where buildTier puts the two LVs on a PV of pvBytes.
func freshLayout(pvBytes int64) (total int64, data, meta extents) {
	total = (pvBytes - volumeLVMHead) / volumeExtent
	m := metadataExtents(total*volumeExtent, volumeExtent, 4)
	return total, extents{0, total - m - 1}, extents{total - m, total - 1}
}

// newVolumeFake is a lone node's volume as a first start made it on a disk of disk bytes,
// mounted, with the host having since grown the disk to grown bytes.
func newVolumeFake(t *testing.T, disk, grown int64, encrypted bool) *volumeFake {
	t.Helper()
	v := &volumeFake{storageFake: newStorageFake(aesCPU), disk: grown, extent: volumeExtent, mounted: true}
	pv := disk
	if encrypted {
		v.luks = luksFormatted
		v.crypt = disk - luksDataBytes
		pv = v.crypt
	}
	var d extents
	v.total, d, v.meta = freshLayout(pv)
	v.data = []extents{d}
	v.fsSize = d.len() * volumeExtent
	v.runFn = v.volumeRun
	raw, err := json.Marshal(loneSpec(false))
	if err != nil {
		t.Fatal(err)
	}
	_ = v.WriteFile(nodestorage.Path, raw)
	return v
}

func (v *volumeFake) pv() string {
	if v.crypt > 0 {
		return "/dev/mapper/briardvol-crypt"
	}
	return "/dev/vdb"
}

func (v *volumeFake) free(e extents) bool {
	if e.first < 0 || e.last >= v.total || e.last < e.first {
		return false
	}
	for _, o := range append([]extents{v.meta}, v.data...) {
		if e.first <= o.last && o.first <= e.last {
			return false
		}
	}
	return true
}

func (v *volumeFake) volumeRun(name string, args []string) ([]byte, error) {
	if v.failAt != "" && strings.HasPrefix(strings.Join(append([]string{name}, args...), " "), v.failAt) {
		v.failAt = ""
		return []byte("cut short"), errors.New("signal: killed")
	}
	out, err := v.volumeDo(name, args)
	if err == nil && v.failAfter != "" && strings.HasPrefix(strings.Join(append([]string{name}, args...), " "), v.failAfter) {
		v.failAfter = ""
		return []byte("cut short"), errors.New("signal: killed")
	}
	return out, err
}

func (v *volumeFake) volumeDo(name string, args []string) ([]byte, error) {
	refused := errors.New("exit status 5")
	switch {
	case name == "blockdev" && len(args) == 2 && args[0] == "--getsize64":
		switch args[1] {
		case "/dev/vdb":
			return []byte(strconv.FormatInt(v.disk, 10) + "\n"), nil
		case "/dev/mapper/briardvol-crypt":
			return []byte(strconv.FormatInt(v.crypt, 10) + "\n"), nil
		case "/dev/mapper/briardvol-data":
			var n int64
			for _, s := range v.data {
				n += s.len()
			}
			return []byte(strconv.FormatInt(n*v.extent, 10) + "\n"), nil
		}
		return []byte("blockdev: cannot open " + args[1]), refused
	case name == "cryptsetup" && len(args) > 1 && args[0] == "token" && args[1] == "export":
		_ = v.WriteFile(luksTokenPath, []byte(`{"type":"briard-clear","keyslots":["0"],"briard_passphrase":"s3cret"}`))
		return nil, nil
	case name == "cryptsetup" && len(args) > 0 && args[0] == "resize":
		v.crypt = v.disk - luksDataBytes
		for i, a := range args {
			if a == "--size" {
				// In sectors, and cryptsetup asks nothing of what sits on the mapping.
				n, _ := strconv.ParseInt(args[i+1], 10, 64)
				v.crypt = n * 512
				if v.crypt < volumeLVMHead+v.total*v.extent {
					v.lost = append(v.lost, "the mapping was cut under the PV")
				}
			}
		}
		return nil, nil
	case name == "pvs":
		return []byte(fmt.Sprintf("  WARNING: nothing to see here\n  %d\n", volumeLVMHead)), nil
	case name == "pvresize" && len(args) > 2 && args[1] == "--setphysicalvolumesize":
		// pvresize -y --setphysicalvolumesize <n>b pv: LVM refuses while an extent past the new end is in use.
		n, _ := strconv.ParseInt(strings.TrimSuffix(args[2], "b"), 10, 64)
		total := (n - volumeLVMHead) / v.extent
		for _, o := range append([]extents{v.meta}, v.data...) {
			if o.last >= total {
				return []byte("cannot resize to " + strconv.FormatInt(total, 10) + " extents as later ones are allocated"), refused
			}
		}
		v.total = total
		return nil, nil
	case name == "pvresize":
		size := v.disk
		if v.crypt > 0 {
			size = v.crypt
		}
		v.total = (size - volumeLVMHead) / v.extent
		return nil, nil
	case name == "lvreduce":
		// lvreduce --fs ignore -f -l N vg/lv: without the first two LVM refuses an LV under a
		// mounted filesystem, and with them it checks nothing.
		if len(args) != 6 || args[0] != "--fs" || args[1] != "ignore" {
			return []byte("File system reduce is required"), refused
		}
		n, _ := strconv.ParseInt(args[4], 10, 64)
		if strings.HasSuffix(args[5], "/metadata") {
			v.meta.last = v.meta.first + n - 1
			return nil, nil
		}
		if v.mounted && n*v.extent < v.fsSize {
			v.lost = append(v.lost, "the data LV was cut under the filesystem")
		}
		v.data = []extents{{v.data[0].first, v.data[0].first + n - 1}}
		return nil, nil
	case name == "vgs":
		return []byte(fmt.Sprintf("  WARNING: nothing to see here\n  %d %d\n", v.extent, v.total)), nil
	case name == "lvs" && len(args) > 0 && args[0] == "-a":
		out := "  data\n  metadata\n"
		if v.moveTo != nil {
			out += "  [pvmove0]\n"
		}
		return []byte(out), nil
	case name == "lvs":
		segs := v.data
		if strings.HasSuffix(args[len(args)-1], "/metadata") {
			segs = []extents{v.meta}
		}
		out := "  WARNING: nothing to see here\n"
		for _, s := range segs {
			out += "  " + s.on(v.pv()) + "\n"
		}
		return []byte(out), nil
	case name == "lvextend":
		// lvextend --alloc contiguous -l N vg/lv
		n, _ := strconv.ParseInt(args[3], 10, 64)
		if args[1] != "contiguous" {
			return []byte("the fake only extends contiguously"), refused
		}
		if strings.HasSuffix(args[4], "/metadata") {
			add := extents{v.meta.last + 1, v.meta.first + n - 1}
			if !v.free(add) {
				return []byte("Insufficient suitable contiguous allocatable extents"), refused
			}
			v.meta.last = add.last
			return nil, nil
		}
		last := v.data[len(v.data)-1]
		add := extents{last.last + 1, v.data[0].first + n - 1}
		if !v.free(add) {
			return []byte("Insufficient suitable contiguous allocatable extents"), refused
		}
		v.data[len(v.data)-1].last = add.last
		return nil, nil
	case name == "pvmove" && len(args) == 0:
		if v.moveTo != nil {
			v.meta, v.moveTo = *v.moveTo, nil
		}
		return nil, nil
	case name == "pvmove":
		// pvmove --alloc anywhere -n vg/metadata pv:a-b pv:c-d
		if args[1] != "anywhere" || args[4] != v.meta.on(v.pv()) {
			return []byte("not the metadata LV's extents"), refused
		}
		_, r, _ := cutLast(args[5], ":")
		a, b, _ := strings.Cut(r, "-")
		first, _ := strconv.ParseInt(a, 10, 64)
		last, _ := strconv.ParseInt(b, 10, 64)
		to := extents{first, last}
		if !v.free(to) || to.len() != v.meta.len() {
			return []byte("No extents available for allocation"), refused
		}
		if v.failAfter == "pvmove --alloc" {
			// Cut short: LVM holds the move, and the LV is still where it was.
			v.moveTo = &to
			return nil, nil
		}
		v.meta = to
		return nil, nil
	case name == "findmnt" && len(args) > 1 && args[1] == "SOURCE":
		if !v.mounted {
			return nil, errors.New("exit status 1")
		}
		return []byte("/dev/mapper/briardvol-data\n"), nil
	case name == "btrfs" && len(args) > 1 && args[1] == "show":
		return []byte(fmt.Sprintf("Label: none  uuid: 0\n\tTotal devices 1 FS bytes used 4096\n\tdevid    1 size %d used 4096 path /dev/mapper/briardvol-data\n", v.fsSize)), nil
	case name == "btrfs" && len(args) > 2 && args[1] == "resize" && args[2] != "max":
		n, _ := strconv.ParseInt(args[2], 10, 64)
		if n < v.fsUsed {
			return []byte("ERROR: unable to resize: No space left on device"), errors.New("exit status 1")
		}
		v.fsSize = n
		return nil, nil
	case name == "btrfs" && len(args) > 1 && args[1] == "resize":
		v.fsSize = v.data[0].len() * v.extent
		return nil, nil
	case name == "btrfs" && len(args) > 1 && args[1] == "usage":
		free := v.fsSize - v.fsUsed
		return []byte(fmt.Sprintf("Overall:\n    Device size:\t\t%d\n    Device allocated:\t\t%d\n    Used:\t\t\t%d\n    Free (estimated):\t\t%d\t(min: %d)\n    Data ratio:\t\t\t1.00\n    Metadata ratio:\t\t2.00\n", v.fsSize, v.fsUsed, v.fsUsed, free, free/2)), nil
	}
	return v.storageRun(name, args)
}

// laidOutAsFresh fails the test unless the volume is laid out as buildTier lays one out on a
// disk of disk bytes, with the filesystem filling the data LV.
func (v *volumeFake) laidOutAsFresh(t *testing.T, disk int64, encrypted bool) {
	t.Helper()
	pv := disk
	if encrypted {
		pv = disk - luksDataBytes
		if v.crypt != pv {
			t.Errorf("the mapping is %d bytes, want %d", v.crypt, pv)
		}
	}
	total, data, meta := freshLayout(pv)
	if v.total != total || len(v.data) != 1 || v.data[0] != data || v.meta != meta {
		t.Errorf("layout: %d extents, data %v, metadata %v; a fresh volume on this disk has %d, [%v], %v", v.total, v.data, v.meta, total, data, meta)
	}
	if v.moveTo != nil {
		t.Errorf("a move is left unfinished")
	}
	if v.mounted && v.fsSize != data.len()*v.extent {
		t.Errorf("the filesystem is %d bytes on a data LV of %d", v.fsSize, data.len()*v.extent)
	}
}

// ★ A volume grown to a size is laid out as one made at that size: the property the host's
// resume, the flock's symmetric peers and every later grow all lean on.
func TestVolumeGrowLaysOutAsAFreshVolume(t *testing.T) {
	for _, encrypted := range []bool{true, false} {
		for _, to := range []int64{5 * gib, 20 * gib, 40 * gib, 200 * gib} {
			v := newVolumeFake(t, 4*gib, to, encrypted)
			g, err := growVolume(context.Background(), v, to)
			if err != nil {
				t.Fatalf("encrypted=%v to %d GiB: %v\nruns = %v", encrypted, to/gib, err, v.runs)
			}
			v.laidOutAsFresh(t, to, encrypted)
			if g.Disk != to || g.Data != v.data[0].len()*v.extent || g.Filesystem != g.Data {
				t.Errorf("encrypted=%v to %d GiB: reported %+v", encrypted, to/gib, g)
			}
			if encrypted != v.ran("cryptsetup", "resize", "--key-file", luksKeyPath, "briardvol-crypt") {
				t.Errorf("encrypted=%v: cryptsetup resize ran = %v", encrypted, !encrypted)
			}
		}
	}
}

// The metadata LV grows with the data it covers, and only then: one more extent for every 32 GiB.
func TestVolumeGrowExtendsTheMetadataOnlyWhenItsShareGrows(t *testing.T) {
	small := newVolumeFake(t, 4*gib, 8*gib, true)
	if _, err := growVolume(context.Background(), small, 8*gib); err != nil {
		t.Fatal(err)
	}
	if small.ran("lvextend", "--alloc", "contiguous", "-l", "2", "briardvol/metadata") || small.meta.len() != 2 {
		t.Errorf("4 to 8 GiB changed the metadata LV's size: %v; runs = %v", small.meta, small.runs)
	}
	big := newVolumeFake(t, 4*gib, 40*gib, true)
	if _, err := growVolume(context.Background(), big, 40*gib); err != nil {
		t.Fatal(err)
	}
	if !big.ran("lvextend", "--alloc", "contiguous", "-l", "3", "briardvol/metadata") || big.meta.len() != 3 {
		t.Errorf("4 to 40 GiB left the metadata LV at %v; runs = %v", big.meta, big.runs)
	}
}

// Given again on a volume already grown, the ladder reads every layer and changes none.
func TestVolumeGrowGivenAgainChangesNothing(t *testing.T) {
	v := newVolumeFake(t, 4*gib, 20*gib, true)
	if _, err := growVolume(context.Background(), v, 20*gib); err != nil {
		t.Fatal(err)
	}
	v.runs = nil
	if _, err := growVolume(context.Background(), v, 20*gib); err != nil {
		t.Fatal(err)
	}
	for _, changed := range [][]string{{"cryptsetup", "resize"}, {"lvextend"}, {"pvmove"}, {"btrfs", "filesystem", "resize"}} {
		if v.ran(changed...) {
			t.Errorf("the second run ran %v; runs = %v", changed, v.runs)
		}
	}
	v.laidOutAsFresh(t, 20*gib, true)
}

// ★ A restart at any step, before the step took effect or after, leaves a volume the same ladder
// finishes: the first run fails where it was cut, the second ends on the fresh layout.
func TestVolumeGrowResumesFromEveryStep(t *testing.T) {
	steps := []string{
		"cryptsetup resize",
		"pvresize",
		"lvextend --alloc contiguous -l 3 briardvol/metadata",
		"pvmove --alloc",
		"lvextend --alloc contiguous -l 10232 briardvol/data",
		"btrfs filesystem resize",
	}
	for _, step := range steps {
		for _, after := range []bool{false, true} {
			v := newVolumeFake(t, 4*gib, 40*gib, true)
			if after {
				v.failAfter = step
			} else {
				v.failAt = step
			}
			if _, err := growVolume(context.Background(), v, 40*gib); err == nil {
				t.Fatalf("%q (after=%v) was never reached, so the test cut nothing; runs = %v", step, after, v.runs)
			}
			if _, err := growVolume(context.Background(), v, 40*gib); err != nil {
				t.Fatalf("resuming after %q (after=%v): %v\nruns = %v", step, after, err, v.runs)
			}
			v.laidOutAsFresh(t, 40*gib, true)
		}
	}
}

// A node that does not mount the volume grows its backing and reports no filesystem: nothing to
// do there, and not a failure.
func TestVolumeGrowWhereTheVolumeIsNotMounted(t *testing.T) {
	v := newVolumeFake(t, 4*gib, 20*gib, true)
	v.mounted = false
	g, err := growVolume(context.Background(), v, 20*gib)
	if err != nil {
		t.Fatal(err)
	}
	if g.Filesystem != 0 || v.ran("btrfs", "filesystem", "resize") {
		t.Errorf("an unmounted volume's filesystem was touched: %+v; runs = %v", g, v.runs)
	}
	if g.Data != v.data[0].len()*v.extent {
		t.Errorf("the backing was not grown: %+v", g)
	}
}

// What is refused is refused before any layer is changed.
func TestVolumeGrowRefusals(t *testing.T) {
	changes := [][]string{{"cryptsetup", "resize"}, {"pvresize"}, {"lvextend"}, {"pvmove"}, {"btrfs", "filesystem", "resize"}}
	cases := map[string]func(v *volumeFake){
		"a replicated volume": func(v *volumeFake) {
			raw, _ := json.Marshal(demoSpec(nodestorage.ModeAuto, false))
			_ = v.WriteFile(nodestorage.Path, raw)
		},
		"an encryption probe that cannot read the disk": func(v *volumeFake) { v.luks = luksUnreadable },
		"a data LV in two segments": func(v *volumeFake) {
			v.data = []extents{{0, 500}, {600, v.data[0].last + 99}}
		},
		"a data LV that does not start the PV": func(v *volumeFake) { v.data[0].first = 1 },
		"no spec":                              func(v *volumeFake) { delete(v.files, nodestorage.Path) },
	}
	for name, breakIt := range cases {
		v := newVolumeFake(t, 4*gib, 20*gib, true)
		breakIt(v)
		if _, err := growVolume(context.Background(), v, 20*gib); err == nil {
			t.Errorf("%s: grown", name)
		}
		for _, c := range changes {
			// The mapping and the PV are grown before the LVs are read, and growing either is
			// undone by nothing and harms nothing: what must not have run is a change to an LV.
			if (c[0] == "cryptsetup" || c[0] == "pvresize") && strings.HasPrefix(name, "a data LV") {
				continue
			}
			if v.ran(c...) {
				t.Errorf("%s: ran %v; runs = %v", name, c, v.runs)
			}
		}
	}
}

// A disk smaller than the volume on it is never an occasion to cut an LV down.
func TestVolumeGrowNeverShrinks(t *testing.T) {
	v := newVolumeFake(t, 20*gib, 20*gib, true)
	v.total -= 1000 // the PV reports fewer extents than the LVs hold
	v.failAt = "pvresize"
	_, _ = growVolume(context.Background(), v, 20*gib)
	v.runFn = func(name string, args []string) ([]byte, error) {
		if name == "pvresize" {
			return nil, nil
		}
		return v.volumeDo(name, args)
	}
	if _, err := growVolume(context.Background(), v, 20*gib); err == nil || !strings.Contains(err.Error(), "never shrinks") {
		t.Errorf("err = %v, want the refusal to shrink", err)
	}
	if v.ran("lvreduce") || v.ran("lvextend") || v.ran("pvmove", "--alloc") {
		t.Errorf("an LV was changed on a PV too small for it; runs = %v", v.runs)
	}
}
