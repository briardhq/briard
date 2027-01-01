package nic

import (
	"bytes"
	"encoding/binary"
	"strings"
)

// WinpkFilter's list of cards, as its driver fills it in: a count, then an array of each field, for
// up to NdisMaxCards cards (its MIT-licensed library, https://github.com/wiresock/ndisapi, common.h).
// Read by briard-ndis, which serves the guest over one of them, and by an install, which asks whether
// another program has it.
const (
	NdisMaxCards = 32
	NdisListSize = 4 + NdisMaxCards*(ndisNameSize+8+4+6+2)
	ndisNameSize = 256
)

// NdisCardIn finds the card with this {GUID} in the driver's list: the driver's handle for it, 0 when
// it has none, and the MAC the card has now.
func NdisCardIn(list []byte, guid string) (handle uint64, mac [6]byte) {
	n := min(int(binary.LittleEndian.Uint32(list)), NdisMaxCards)
	for i := range n {
		name, _, _ := bytes.Cut(list[4+ndisNameSize*i:][:ndisNameSize], []byte{0})
		if strings.HasSuffix(strings.ToUpper(string(name)), strings.ToUpper(guid)) {
			copy(mac[:], list[4+NdisMaxCards*(ndisNameSize+8+4)+6*i:])
			return binary.LittleEndian.Uint64(list[4+NdisMaxCards*ndisNameSize+8*i:]), mac
		}
	}
	return 0, mac
}

// The driver's calls that both make.
const (
	NdisListCards = 1
	NdisGetMode   = 13
)

// NdisCall is the code Windows carries the driver's call i under.
func NdisCall(i uint32) uint32 { return 0x8300<<16 | (0x830+i)<<2 }
