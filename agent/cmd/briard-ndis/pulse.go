package main

import (
	"fmt"
	"sync/atomic"
)

// pulse is one piece of work that is short each time it is done. One that lasts is stuck, in the
// driver or on a lock, and nothing but the end of the process frees it.
type pulse struct {
	name string
	n    atomic.Uint64 // odd while at it
}

func (p *pulse) begin() { p.n.Add(1) }
func (p *pulse) end()   { p.n.Add(1) }

// stuckLooks is how many looks in a row may find a pulse at the same piece of work. Looks and not
// time, which goes on while the machine sleeps.
const stuckLooks = 6

// stuckness looks at the pulses, each time it is asked.
type stuckness struct {
	pulses []*pulse
	was    []uint64
	same   []int
}

// look is an error once one of them is stuck.
func (s *stuckness) look() error {
	if s.was == nil {
		s.was, s.same = make([]uint64, len(s.pulses)), make([]int, len(s.pulses))
	}
	for i, p := range s.pulses {
		n := p.n.Load()
		if n%2 == 0 || n != s.was[i] {
			s.was[i], s.same[i] = n, 0
			continue
		}
		if s.same[i]++; s.same[i] >= stuckLooks {
			return fmt.Errorf("stuck %s", p.name)
		}
	}
	return nil
}
