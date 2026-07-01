// Package drbd generates the drbd-reactor config and ordered units and
// reads their status into NodeStatus. It never drives the failover lifecycle —
// drbd-reactor inside the VM does. See docs/PROTOTYPE.md §7, docs/DESIGN.md §2.
package drbd
