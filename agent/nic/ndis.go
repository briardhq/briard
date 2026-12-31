package nic

import "time"

// What the agent and briard-ndis (agent/cmd/briard-ndis) agree on, on a Windows machine where the
// guest reaches the household's network through WinpkFilter's driver and not a bridge. briard-ndis is
// a Windows service of its own, which outlives the agent's restarts. The two share files and sockets
// under Briard's directory, and nothing else: either may restart alone, and they may be of different
// releases, so a field is added here and never given another meaning.
const (
	NdisName       = "briard-ndis"             // its name in the service manager
	NdisSpecFile   = `state\ndis.json`         // the agent writes it, briard-ndis reads it again every 2 s
	NdisCrashFile  = `state\ndis-crashes.json` // briard-ndis writes it, the agent reads it
	NdisSystemNIC  = `run\ndis-eth1.sock`      // qemu connects the guest's eth1 here
	NdisServiceNIC = `run\ndis-eth2.sock`      // and its eth2 here
	NdisAlive      = `run\ndis-alive.sock`     // the agent asks here whether it is stuck, and is told NdisIsAlive
	NdisLog        = `log\briard-ndis.log`
)

// NdisIsAlive is the whole of briard-ndis' answer on NdisAlive.
const NdisIsAlive = "ok"

// NdisSpec is what briard-ndis is to do. No file, or no card, is nothing.
type NdisSpec struct {
	Card string `json:"card,omitempty"` // the adapter's {GUID}
	// SharedMAC says the guest's frames leave with this machine's own MAC, and what comes back is
	// told apart by address: on a radio, where the access point carries one MAC for each station,
	// and on the adapter of a bridge or a virtual switch, which knows the MACs behind it.
	SharedMAC   bool     `json:"shared_mac,omitempty"`
	SystemLink  NdisLink `json:"system_link"`
	ServiceLink NdisLink `json:"service_link"`
	// Retry is when somebody last asked for the driver to be used again: only its crashes since then
	// count towards NdisCrashLimit.
	Retry time.Time `json:"retry,omitzero"`
}

// NdisLink is one of the guest's two network cards.
type NdisLink struct {
	MAC string `json:"mac"`
	// Addrs are the IPv4 addresses the guest holds there. Its IPv6 addresses are its own doing, and
	// are learnt from what it sends.
	Addrs []string `json:"addrs,omitempty"`
}

// NdisCrashLimit is how many crashes of Windows blamed on the driver make briard-ndis leave the
// driver alone. One can be bad luck; a machine that crashes at every start must not go on doing so.
const NdisCrashLimit = 2

// NdisCrashes is every crash of Windows blamed on the driver since Since, when briard-ndis first ran.
type NdisCrashes struct {
	Since   time.Time   `json:"since"`
	Crashes []NdisCrash `json:"crashes,omitempty"`
}

// NdisCrash is one of them: what the driver's author needs beside the dump itself.
type NdisCrash struct {
	At     time.Time `json:"at"`   // when Windows wrote the dump, just after the restart
	Dump   string    `json:"dump"` // the dump's path
	Code   uint32    `json:"code"` // the stop code
	Offset uint64    `json:"offset"`
	Driver string    `json:"driver"` // the driver file's version
}

// StoodDown reports whether the driver has crashed Windows too often since the last Retry.
func (c NdisCrashes) StoodDown(retry time.Time) bool {
	n := 0
	for _, x := range c.Crashes {
		if x.At.After(retry) {
			n++
		}
	}
	return n >= NdisCrashLimit
}

// Ndis reports whether this machine's guest is served by briard-ndis: Windows, with briard-ndis
// installed and no bridge of briard's.
func Ndis() bool { return ndisHost() }

// NdisCard is what briard-ndis has to be told of dev: its GUID, and whether the guest shares this
// PC's MAC there (NdisSpec.SharedMAC). ok is false when this machine has no such device.
func NdisCard(dev string) (guid string, shared, ok bool) { return ndisCard(dev) }

// HasIP reports whether IP is bound to the adapter with this GUID. A bridge or a virtual switch takes
// it off its members. An adapter that is not there, or not readable, has none.
func HasIP(guid string) bool { return hasIP(guid) }

// Swallowed reports whether dev is there and up, but no longer the one this PC is on the network
// with: somebody made it a member of a bridge or gave it to a virtual switch, which holds the
// address in its place. Asked under briard-ndis only.
func Swallowed(dev string) bool { return swallowed(dev) }
