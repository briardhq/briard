package outbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"briard.io/shared/notify"
)

func put(t *testing.T, dir, title string) {
	t.Helper()
	if err := Put(dir, KindAlert, notify.Alert{Key: "k", Kind: notify.Event, Title: title}); err != nil {
		t.Fatal(err)
	}
}

func titles(t *testing.T, ms []Message) []string {
	t.Helper()
	var out []string
	for _, m := range ms {
		var a notify.Alert
		if err := json.Unmarshal(m.Payload, &a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a.Title)
	}
	return out
}

func ids(ms []Message) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

// A message is handed over until it is acknowledged, oldest first: a take whose reply was lost
// is taken again.
func TestAMessageStaysUntilItIsAcknowledged(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	if ms, err := Take(dir, nil); err != nil || ms != nil {
		t.Fatalf("an outbox never written: %v, %v; want nothing", ms, err)
	}
	put(t, dir, "one")
	put(t, dir, "two")
	first, err := Take(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := titles(t, first); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("first take = %q; want one, two", got)
	}
	if first[0].Kind != KindAlert {
		t.Fatalf("kind = %q", first[0].Kind)
	}
	again, err := Take(dir, nil)
	if err != nil || len(again) != 2 {
		t.Fatalf("a take with nothing acknowledged = %v, %v; want both again", again, err)
	}
	put(t, dir, "three")
	rest, err := Take(dir, ids(first))
	if err != nil {
		t.Fatal(err)
	}
	if got := titles(t, rest); len(got) != 1 || got[0] != "three" {
		t.Fatalf("after acknowledging the first two = %q; want three", got)
	}
	if ms, _ := Take(dir, ids(rest)); len(ms) != 0 {
		t.Fatalf("everything acknowledged, still %v", ms)
	}
}

// A take holds at most MaxTake; what a file being written, a stray name, an acknowledgement
// that names a path, or a file that does not parse can do to a take: nothing.
func TestATakeHandsOverOnlyWholeMessages(t *testing.T) {
	dir := t.TempDir()
	for range MaxTake + 3 {
		put(t, dir, "m")
	}
	os.WriteFile(filepath.Join(dir, ".half.json"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600)
	outside := filepath.Join(t.TempDir(), "keep.json")
	os.WriteFile(outside, []byte("{}"), 0o600)

	ms, err := Take(dir, []string{"../" + filepath.Base(filepath.Dir(outside)) + "/keep.json"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != MaxTake {
		t.Fatalf("one take = %d messages; want %d", len(ms), MaxTake)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("an acknowledgement naming a path removed it: %v", err)
	}
	rest, err := Take(dir, ids(ms))
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 3 {
		t.Fatalf("the next take = %d; want the 3 left", len(rest))
	}
	for _, m := range rest {
		if m.ID == "bad.json" || m.ID == ".half.json" || m.ID == "notes.txt" {
			t.Fatalf("handed over %s", m.ID)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "bad.json")); err == nil {
		t.Fatal("a file that does not parse stays to be read at every take")
	}
}

// Watch rings for a message put after it started, and stops with its context.
func TestWatchRingsWhenAMessageArrives(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("inotify")
	}
	dir := t.TempDir()
	ring := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		ended <- Watch(ctx, dir, func() {
			select {
			case ring <- struct{}{}:
			default:
			}
		})
	}()
	// The watch is in place once Watch is reading; a put before that is the take at the
	// start of a session's, so keep putting until a ring comes.
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for rung := false; !rung; {
		select {
		case <-ring:
			rung = true
		case <-tick.C:
			put(t, dir, "m")
		case <-deadline:
			t.Fatal("no ring for a message put")
		}
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("Watch ended with %v; want nil on its context", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not end with its context")
	}
}
