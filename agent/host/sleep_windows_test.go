package host

import (
	"testing"
	"time"
)

// TestColdBootSince asks the machine the test runs on how long its kernel has run, so it proves the
// call itself: a plausible time, and the answers either side of the start.
func TestColdBootSince(t *testing.T) {
	up, err := kernelUp()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the kernel has run for %s", up)
	if up <= 0 || up > 10*365*24*time.Hour {
		t.Fatalf("the kernel has run for %s", up)
	}
	start := time.Now().Add(-up)
	for _, c := range []struct {
		name  string
		since time.Time
		up    time.Duration
		want  bool
	}{
		// A minute either side: two reads of the interrupt time differ by a clock tick at most.
		{"built before the start", start.Add(-time.Minute), 0, true},
		{"built after the start", start.Add(time.Minute), 0, false},
		{"built after the start, in this run", start.Add(time.Minute), up, false},
		{"restarted, and the clock set back two hours", start.Add(2 * time.Hour), up + time.Hour, true},
		{"restarted, and this run is the longer", start.Add(-time.Minute), up - time.Millisecond, true},
	} {
		if got, err := coldBootSince(c.since, c.up); err != nil || got != c.want {
			t.Errorf("%s: coldBootSince = %v, %v, want %v", c.name, got, err, c.want)
		}
	}
}
