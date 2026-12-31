package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// driver is WinpkFilter's device, spoken to directly: the layouts and codes of its MIT-licensed
// library (https://github.com/wiresock/ndisapi, common.h).
//
// It is never closed. A handle left open keeps the driver from being removed, and the only release
// that is certain is the end of the process, so that is the one way this program lets go of it: the
// driver then forgets the card's mode and the table, and the PC's network does not notice.
type driver struct {
	h     windows.Handle
	event windows.Handle
	id    atomic.Uint64 // the driver's handle for the card in use, 0 for none
}

const (
	maxAdapters = 32
	listSize    = 4 + maxAdapters*(256+8+4+6+2)
	headSize    = 52 // before each frame: its flags at 16, its size at 20
	maxFrame    = 1514
	slotSize    = headSize + maxFrame
	batch       = 256

	listAdapters = 1
	setMode      = 5
	setEvent     = 7
	setOID       = 8
	getOID       = 9
	getMode      = 13
	setFilters   = 14
	tableSize    = 16
	sendToCard   = 20
	sendToPC     = 21
	readFrames   = 22

	listenBoth   = 0x4 | 0x8 // a copy of what the PC sends and receives; its own traffic never waits
	packetFilter = 0x0001010E
	flagSent     = 1    // in a frame's flags: this PC sent it
	filterOwn    = 0x2B // for MACs the card does not know: directed, multicast, broadcast, promiscuous
	filterShared = 0x0F // for the card's own MAC: directed, multicast, all multicast, broadcast

	filterSize = 184 // STATIC_FILTER, packed
	atLink     = 56  // its data link, network and transport parts
	atNetwork  = 80
)

func openDriver() (*driver, error) {
	name, _ := windows.UTF16PtrFromString(`\\.\NDISRD`)
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, err
	}
	e, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return &driver{h: h, event: e}, nil
}

func (d *driver) ioctl(i uint32, in, out []byte) error {
	var got uint32
	var o *byte
	if len(out) > 0 {
		o = &out[0]
	}
	return windows.DeviceIoControl(d.h, 0x8300<<16|(0x830+i)<<2, &in[0], uint32(len(in)), o, uint32(len(out)), &got, nil)
}

// card finds the driver's handle for a card, named by its {GUID}, and the MAC it has now; 0 when it
// has none. A radio can be given another MAC for each network it joins.
func (d *driver) card(name string) (uint64, mac, error) {
	list := make([]byte, listSize)
	if err := d.ioctl(listAdapters, list, list); err != nil {
		return 0, mac{}, fmt.Errorf("list the cards: %w", err)
	}
	for i := 0; i < int(le.Uint32(list)) && i < maxAdapters; i++ {
		id, _, _ := bytes.Cut(list[4+256*i:][:256], []byte{0})
		m := mac(list[4+maxAdapters*(256+8+4)+6*i:][:6])
		if strings.HasSuffix(strings.ToUpper(string(id)), strings.ToUpper(name)) {
			return le.Uint64(list[4+maxAdapters*256+8*i:]), m, nil
		}
	}
	return 0, mac{}, nil
}

// attach starts listening on a card, and stops on the one before it.
func (d *driver) attach(id uint64) error {
	if was := d.id.Swap(0); was != 0 && was != id {
		_ = d.mode(was, 0) // a card that is gone has no mode to set
	}
	ev := make([]byte, 16)
	le.PutUint64(ev, id)
	le.PutUint64(ev[8:], uint64(d.event))
	if err := d.ioctl(setEvent, ev, nil); err != nil {
		return fmt.Errorf("event: %w", err)
	}
	if err := d.mode(id, listenBoth); err != nil {
		return fmt.Errorf("mode: %w", err)
	}
	d.id.Store(id)
	return nil
}

func (d *driver) mode(id uint64, m uint32) error {
	b := make([]byte, 12)
	le.PutUint64(b, id)
	le.PutUint32(b[8:], m)
	return d.ioctl(setMode, b, nil)
}

// hear makes the card pass up the frames the guest needs. It asks first: a card that was reset
// forgets, and one that was not is left alone.
func (d *driver) hear(want uint32) (was uint32, err error) {
	oid := make([]byte, 20)
	le.PutUint64(oid, d.id.Load())
	le.PutUint32(oid[8:], packetFilter)
	le.PutUint32(oid[12:], 4)
	if err := d.ioctl(getOID, oid, oid); err != nil {
		le.PutUint32(oid[16:], want)
		return 0, errors.Join(fmt.Errorf("read the packet filter: %w", err), d.ioctl(setOID, oid, oid))
	}
	if was = le.Uint32(oid[16:]); was&want == want {
		return was, nil
	}
	le.PutUint32(oid[16:], was|want)
	if err := d.ioctl(setOID, oid, oid); err != nil {
		return was, fmt.Errorf("packet filter: %w", err)
	}
	return was, nil
}

// frames is one request's worth of the driver's buffers.
type frames struct{ req, buf []byte }

func newFrames() *frames {
	q := &frames{make([]byte, 16+8*batch), make([]byte, slotSize*batch)}
	for i := range batch {
		le.PutUint64(q.req[16+8*i:], uint64(uintptr(unsafe.Pointer(&q.buf[i*slotSize]))))
	}
	return q
}

func (q *frames) slot(i int) []byte { return q.buf[i*slotSize:][:slotSize] }

func (d *driver) read(q *frames) int {
	le.PutUint64(q.req, d.id.Load())
	le.PutUint32(q.req[8:], batch)
	le.PutUint32(q.req[12:], 0)
	if d.ioctl(readFrames, q.req, q.req) != nil {
		return 0 // nothing queued
	}
	return int(le.Uint32(q.req[12:]))
}

// put copies a frame into slot i, addressed the way code sends it.
func (q *frames) put(i int, f []byte, code uint32) []byte {
	b := q.slot(i)
	clear(b[:headSize])
	flag := uint32(1)
	if code == sendToPC {
		flag = 2
	}
	le.PutUint32(b[16:], flag)
	le.PutUint32(b[20:], uint32(len(f)))
	return b[headSize:][:copy(b[headSize:], f)]
}

func (d *driver) send(id uint64, code uint32, q *frames, n int) error {
	le.PutUint64(q.req, id)
	le.PutUint32(q.req[8:], uint32(n))
	return d.ioctl(code, q.req[:16+8*n], nil)
}

// table gives the driver its rules. The table is the driver's, not this handle's: another program
// over the same driver would replace it, and the card's mode then hands over everything again.
func (d *driver) table(rs []rule) error {
	b := make([]byte, 8+filterSize*len(rs))
	le.PutUint32(b, uint32(len(rs)))
	for i, r := range rs {
		f := b[8+filterSize*i:][:filterSize]
		le.PutUint64(f, d.id.Load())
		var way, valid uint32
		if r.sent {
			way |= 1
		}
		if r.received {
			way |= 2
		}
		le.PutUint32(f[8:], way)
		switch {
		case r.pass:
			le.PutUint32(f[12:], 1)
		default:
			le.PutUint32(f[12:], 4) // a copy; this mode takes nothing, whatever the rule says
		}
		link := f[atLink:]
		if r.dst != (mac{}) {
			valid |= 1
			le.PutUint32(link[4:], le.Uint32(link[4:])|2)
			copy(link[14:], r.dst[:])
		}
		if r.kind != 0 {
			valid |= 1
			le.PutUint32(link[4:], le.Uint32(link[4:])|4)
			le.PutUint16(link[20:], r.kind)
		}
		if valid&1 != 0 {
			le.PutUint32(link, 1)
		}
		if a := r.to.Addr(); a.IsValid() {
			valid |= 2
			network, size := f[atNetwork:], a.BitLen()/8
			family := uint32(1)
			if size == 16 {
				family = 2
			}
			le.PutUint32(network, family)
			le.PutUint32(network[4:], 2) // match the destination
			dst := network[8+4+2*size:]  // past the source: a type, an address, a mask
			le.PutUint32(dst, 1)         // an address and a mask
			copy(dst[4:], a.AsSlice())
			copy(dst[4+size:], net.CIDRMask(r.to.Bits(), a.BitLen()))
		}
		le.PutUint32(f[16:], valid)
	}
	if err := d.ioctl(setFilters, b, nil); err != nil {
		return fmt.Errorf("filter table: %w", err)
	}
	return nil
}

// taken says what of the card's mode and the driver's table is not as this program set it, "" for
// nothing. Another program over the same driver takes both, and leaves neither when it ends.
func (d *driver) taken(rules int) string {
	mode, size := make([]byte, 12), make([]byte, 4)
	le.PutUint64(mode, d.id.Load())
	if d.ioctl(getMode, mode, mode) != nil || d.ioctl(tableSize, size, size) != nil {
		return "" // no answer is no reason to start over
	}
	if m, n := le.Uint32(mode[8:]), int(le.Uint32(size)); m != listenBoth || n != rules {
		return fmt.Sprintf("mode %#x, %d rules of %d", m, n, rules)
	}
	return ""
}
