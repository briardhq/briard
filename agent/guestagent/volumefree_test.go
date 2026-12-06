package guestagent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// freeIs stands in for the mounted volume's free bytes until the test ends.
func freeIs(t *testing.T, free int64, err error) {
	t.Helper()
	real := dataFree
	dataFree = func(string) (int64, error) { return free, err }
	t.Cleanup(func() { dataFree = real })
}

// volume.free answers with the data volume's free bytes, beside whatever act is in flight, and
// with the reason when they cannot be read: a number that is not the volume's is never passed on.
func TestVolumeFreeIsTheFilesystemsOwnCount(t *testing.T) {
	if !slices.Contains(guestCapabilities, verbVolumeFree) || isAct(verbVolumeFree) {
		t.Fatal("volume.free must be advertised, and answered beside an act")
	}
	freeIs(t, 3<<30, nil)
	out, err := dispatch(&fakeExec{})(context.Background(), verbVolumeFree, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := out.(volumeFreeReply); !ok || r.Free != 3<<30 {
		t.Errorf("reply %#v, want 3 GiB free", out)
	}
	freeIs(t, 7<<30, errors.New("not on btrfs"))
	if out, err := dispatch(&fakeExec{})(context.Background(), verbVolumeFree, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "not on btrfs") || out != nil {
		t.Errorf("an unreadable volume answered %#v, %v", out, err)
	}
}

// The real read refuses a directory that is not on btrfs, which is what the volume's mount point
// is while nothing is mounted on it.
func TestFsFreeRefusesWhatIsNotTheVolume(t *testing.T) {
	if free, err := fsFree(t.TempDir()); err == nil {
		t.Skipf("the test's own directory is on btrfs (%d bytes free): nothing to refuse here", free)
	} else if free != 0 {
		t.Errorf("a refusal came with %d bytes", free)
	}
}

// The files tick says what a writer can still write and the filesystem's own free count read with
// it: the files tier's free space where an app has a files area, the volume's less the slack where
// none has, which is a node the tick sets no cap on.
func TestTheTickReportsTheRoomAWriterHas(t *testing.T) {
	freeIs(t, 61*gb, nil)
	v := newUserVolume("immich")
	rep := filesTick(context.Background(), v, tickNow)
	if rep.FilesCap == 0 || rep.Room != rep.FilesFree || rep.Free == nil || *rep.Free != 61*gb {
		t.Errorf("with a files tier: room %d free %v, want the files tier's %d and 61 GB", rep.Room, rep.Free, rep.FilesFree)
	}

	bare := newUserVolume()
	delete(bare.qgroups, tierQgroup(tierFiles))
	bare.dataUsed, bare.own = 10*gb, 200*mb
	rep = filesTick(context.Background(), bare, tickNow)
	want := bare.volume - 10*gb - 200*mb - 2<<30 // what is stored, what btrfs holds, a metadata chunk twice
	if rep.Volume != 0 || rep.Room != want || rep.Free == nil || *rep.Free != 61*gb || len(rep.Errors) != 0 {
		t.Errorf("with no files tier: volume %d room %d free %v errors %v, want no cap measured, room %d", rep.Volume, rep.Room, rep.Free, rep.Errors, want)
	}

	// A volume with nothing free says so: zero is a count, and the node acts on it.
	freeIs(t, 0, nil)
	if rep = filesTick(context.Background(), bare, tickNow); rep.Free == nil || *rep.Free != 0 {
		t.Errorf("a full volume\x27s free count is %v, want 0", rep.Free)
	}

	// A free count that cannot be read fails no tick, and is said as none.
	freeIs(t, 0, errors.New("statfs: no such file"))
	rep = filesTick(context.Background(), newUserVolume("immich"), tickNow)
	if rep.Free != nil || rep.FilesCap == 0 || len(rep.Errors) != 0 {
		t.Errorf("an unread free count: free %v cap %d errors %v", rep.Free, rep.FilesCap, rep.Errors)
	}
}
