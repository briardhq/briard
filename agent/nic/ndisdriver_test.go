package nic

import (
	"encoding/binary"
	"testing"
)

func TestTheDriversListIsReadByGUID(t *testing.T) {
	list := make([]byte, NdisListSize)
	binary.LittleEndian.PutUint32(list, 2)
	for i, c := range []struct {
		name   string
		handle uint64
		mac    byte
	}{{`\DEVICE\{AAAA}`, 0x1111, 1}, {`\DEVICE\{BBBB}`, 0x2222, 2}} {
		copy(list[4+256*i:], c.name)
		binary.LittleEndian.PutUint64(list[4+32*256+8*i:], c.handle)
		list[4+32*(256+8+4)+6*i] = c.mac
	}
	if h, m := NdisCardIn(list, "{bbbb}"); h != 0x2222 || m[0] != 2 {
		t.Errorf("{bbbb} = %#x %v", h, m)
	}
	if h, _ := NdisCardIn(list, "{CCCC}"); h != 0 {
		t.Errorf("a card that is not there = %#x", h)
	}
	binary.LittleEndian.PutUint32(list, 1)
	if h, _ := NdisCardIn(list, "{BBBB}"); h != 0 {
		t.Errorf("a card past the count = %#x", h)
	}
}
