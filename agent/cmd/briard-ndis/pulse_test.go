package main

import (
	"strings"
	"testing"
)

// Only the same piece of work, found at it look after look, is stuck: one at rest is not, however
// long, nor one that is busy with another piece each time.
func TestStuckness(t *testing.T) {
	rest, busy, stuck := &pulse{name: "resting"}, &pulse{name: "being busy"}, &pulse{name: "being stuck"}
	s := &stuckness{pulses: []*pulse{rest, busy, stuck}}
	busy.begin()
	for range 5 * stuckLooks {
		if err := s.look(); err != nil {
			t.Fatal(err)
		}
		busy.end()
		busy.begin()
	}
	stuck.begin()
	for i := range stuckLooks {
		if err := s.look(); err != nil {
			t.Fatalf("after %d looks: %v", i, err)
		}
		busy.end()
		busy.begin()
	}
	if err := s.look(); err == nil || !strings.Contains(err.Error(), "being stuck") {
		t.Errorf("after %d looks at one piece of work: %v", stuckLooks+1, err)
	}
	stuck.end()
	if err := s.look(); err != nil {
		t.Errorf("done with it: %v", err)
	}
}
