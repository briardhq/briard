package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"briard.io/agent/nic"
)

// relay is the running program: the driver, the guest's two cards, and what the agent asked for.
type relay struct {
	prefix string // Briard's directory

	dev    atomic.Pointer[driver]
	pcOn   atomic.Uint64 // the driver's handle for the card, once this PC was seen to be on it (look)
	said   string        // the last thing look said, so that it says a thing once
	unsaid int           // at how many more looks the guest is announced

	mu    sync.Mutex // the shape, and what the driver was told of it
	shape *shape
	rules int  // how many lines the driver was last given
	taken int  // how often another program had taken the driver, since count last said
	deaf  bool // the card does not say what its packet filter is: it was set once

	spec  nic.NdisSpec
	links [linkCount]link
	n     counts

	looking, reading pulse // with each link's sending, what stuck watches
}

// link is one of the guest's cards: qemu's connection to it, each frame with its size before it in
// 4 bytes, and what waits to be written there.
type link struct {
	sock    string
	conn    atomic.Pointer[conn]
	sending pulse
}

type conn struct {
	net.Conn
	out chan []byte
}

// counts is what was moved since the start.
type counts struct {
	handed, toGuest, dropped, toWire, toPC, failed, badSize atomic.Int64
}

const (
	lookEvery  = 2 * time.Second // the card, the driver, the agent's file and Windows' crash dumps
	countEvery = time.Hour
	// announceLooks is at how many looks in a row the guest is announced: a radio has its MAC before
	// it is on the network.
	announceLooks = 5
)

func newRelay(prefix string) *relay {
	r := &relay{prefix: prefix}
	r.links[systemLink].sock = filepath.Join(prefix, nic.NdisSystemNIC)
	r.links[serviceLink].sock = filepath.Join(prefix, nic.NdisServiceNIC)
	r.looking.name, r.reading.name = "looking at the card", "taking frames from the driver"
	for i := range r.links {
		r.links[i].sending.name = "giving frames to the driver"
	}
	return r
}

// stuck watches everything that waits on the driver.
func (r *relay) stuck() *stuckness {
	s := &stuckness{pulses: []*pulse{&r.looking, &r.reading}}
	for i := range r.links {
		s.pulses = append(s.pulses, &r.links[i].sending)
	}
	return s
}

// listen makes one of the sockets under Briard's directory.
func listen(sock string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		return nil, err
	}
	os.Remove(sock)
	return net.Listen("unix", sock)
}

// answer says to whoever asks that this program is there. A process that cannot end, its work held in
// the driver, still has its sockets, and is silent on them.
func answer(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatalf("%s: %v", ln.Addr(), err) // the service manager starts it again
		}
		io.WriteString(c, nic.NdisIsAlive) // in the socket's buffer, whether it is read or not
		c.Close()
	}
}

// run serves until it fails, or until there is a reason to let go of the driver, which only the end
// of the process does (driver): the service manager then starts it again, to wait.
func (r *relay) run() error {
	crashes := &crashLog{path: filepath.Join(r.prefix, nic.NdisCrashFile), dir: dumpDir(), version: driverVersion}
	for i := range r.links {
		ln, err := listen(r.links[i].sock)
		if err != nil {
			return err
		}
		go r.accept(i, ln)
	}
	ln, err := listen(filepath.Join(r.prefix, nic.NdisAlive))
	if err != nil {
		return err
	}
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	counted, unread := time.Now(), ""
	var looked sync.Once
	rest := func() {
		r.looking.end()
		looked.Do(func() { go answer(ln) }) // one that never gets this far is of no use, however often it is started
		<-tick.C
		r.looking.begin()
	}
	r.looking.begin()
	for ; ; rest() {
		// Before the driver is touched: this start may be the one after a crash. And at every look,
		// because Windows writes a crash's dump some seconds after this program has started.
		if err := crashes.look(time.Now()); err != nil {
			if s := err.Error(); s != unread { // not say's: another condition may last beside it
				unread = s
				log.Printf("reading Windows' crash dumps: %s", s)
			}
		}
		if time.Since(counted) >= countEvery {
			counted = time.Now()
			r.count()
		}
		wanted := r.readSpec()
		if wanted && crashes.StoodDown(r.spec.Retry) {
			r.say("Windows has crashed " + driverFile + " too often; leaving it alone until somebody asks for it again")
			wanted = false
		}
		if !wanted {
			if r.dev.Load() != nil {
				return errors.New("ending, to let go of the driver")
			}
			continue
		}
		if err := r.look(); err != nil {
			return err
		}
		if r.unsaid > 0 {
			r.unsaid--
			r.announce()
		}
	}
}

// say logs a condition that lasts, once.
func (r *relay) say(s string) {
	if s != r.said {
		r.said = s
		log.Print(s)
	}
}

func (r *relay) count() {
	r.mu.Lock()
	defer r.mu.Unlock()
	log.Printf("handed %d: to guest %d (dropped %d), to wire %d, to PC %d, failed %d, of a wrong size %d; taken back from another program %d times",
		r.n.handed.Load(), r.n.toGuest.Load(), r.n.dropped.Load(), r.n.toWire.Load(), r.n.toPC.Load(),
		r.n.failed.Load(), r.n.badSize.Load(), r.taken)
	r.taken = 0
}

// readSpec takes up what the agent's file asks for, and says whether that is anything. A file that
// does not read or does not make sense changes nothing: the guest keeps the network it has.
func (r *relay) readSpec() bool {
	var spec nic.NdisSpec
	b, err := os.ReadFile(filepath.Join(r.prefix, nic.NdisSpecFile))
	if err == nil {
		err = json.Unmarshal(b, &spec)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		r.say("what the agent asks for: " + err.Error())
		return r.spec.Card != ""
	}
	if spec.Card == "" {
		r.spec = spec
		return false
	}
	sh, err := newShape(spec)
	if err != nil {
		r.say("what the agent asks for: " + err.Error())
		return r.spec.Card != ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shape == nil || !sameSpec(r.spec, spec) {
		log.Printf("asked to serve over %s, shared MAC %v; the guest is %s %v and %s %v", spec.Card, spec.SharedMAC,
			spec.SystemLink.MAC, spec.SystemLink.Addrs, spec.ServiceLink.MAC, spec.ServiceLink.Addrs)
		if r.shape != nil {
			sh.pc, sh.own, sh.learned, sh.clock = r.shape.pc, r.shape.own, r.shape.learned, r.shape.clock
		}
		r.shape = sh
		r.deaf = false // the packet filter may be another
		r.instruct()
	}
	r.spec = spec
	return true
}

func sameSpec(a, b nic.NdisSpec) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// ownAddrs is what this PC holds on any of its cards.
func ownAddrs() map[netip.Addr]bool {
	own := map[netip.Addr]bool{}
	as, _ := net.InterfaceAddrs()
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			own[p.Addr()] = true
		}
	}
	return own
}

// look holds the program on its card: a card that went and came back, or that was reset, is a new
// one to the driver, and has forgotten what to pass up.
func (r *relay) look() error {
	d := r.dev.Load()
	if d == nil {
		var err error
		if d, err = openDriver(); err != nil {
			r.say("WinpkFilter's driver: " + err.Error())
			return nil
		}
		r.dev.Store(d)
		go r.fromCard(d)
	}
	id, m, err := d.card(r.spec.Card)
	if err != nil {
		return err // the driver is not the one this handle is on
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if own := ownAddrs(); !maps.Equal(own, r.shape.own) {
		r.shape.own = own
		r.instruct()
	}
	if id == 0 {
		d.id.Store(0)
		r.say("the card " + r.spec.Card + " is not there")
		return nil
	}
	if m != r.shape.pc {
		r.unsaid = announceLooks
		log.Printf("the card's MAC is %s", net.HardwareAddr(m[:]))
		r.shape.pc = m
		r.instruct()
	}
	fresh := id != d.id.Load()
	var taken string
	if !fresh {
		taken = d.taken(r.rules)
	}
	if fresh || taken != "" {
		r.pcOn.Store(0) // the driver gives a new card an old one's handle at times
		if err := d.attach(id); err != nil {
			r.say("listening on the card: " + err.Error())
			return nil
		}
		r.said = ""
		if fresh {
			r.unsaid = announceLooks
			log.Printf("listening on the card (%#x)", id)
		} else if r.taken++; r.taken == 1 { // two programs at it would go on all day
			log.Printf("another program took the driver (%s); taking it back, now and whenever it does", taken)
		}
		r.instruct()
		r.deaf = false
	}
	// A frame for this PC goes up only from a card the PC itself is on. From a member of a bridge it
	// would go through the bridge and then the driver's instance over it, which frees every frame the
	// driver made, whichever instance sent it up: the bridge waits for that frame for ever, and hangs
	// Windows' networking when it is removed. A card that joins a bridge loses its IP first and gets a
	// new handle after, so a handle that was good stays good, and a new one is not until it is asked.
	if nic.HasIP(r.spec.Card) {
		r.pcOn.Store(id)
	} else {
		r.pcOn.Store(0)
	}
	if r.deaf {
		return nil
	}
	want := uint32(filterOwn)
	if r.shape.shared {
		want = filterShared
	}
	if was, err := d.hear(want); err != nil {
		log.Printf("%v; it was set to %#x, and is not looked at again", err, want)
		r.deaf = true
	} else if was&want != want {
		log.Printf("packet filter was %#x, now %#x", was, was|want)
	}
	return nil
}

// announce has the network learn where the guest is now. On another card, or behind another MAC of the
// PC's, the guest is as it was and says nothing, and its neighbours would go on sending to where it was
// until what they know expires.
func (r *relay) announce() {
	q, n := newFrames(), 0
	r.mu.Lock()
	for _, f := range r.shape.announcement() {
		q.put(n, f, sendToCard)
		n++
	}
	r.mu.Unlock()
	r.send(sendToCard, q, n, &r.n.toWire)
}

// instruct gives the driver the rules for the guest as it is known now. The caller holds mu.
func (r *relay) instruct() {
	d := r.dev.Load()
	if d == nil || d.id.Load() == 0 {
		return
	}
	rs := r.shape.rules()
	if err := d.table(rs); err != nil {
		log.Print(err)
		return
	}
	r.rules = len(rs)
}

// fromCard carries what the card received, and what this PC sent, to the guest.
func (r *relay) fromCard(d *driver) {
	in := newFrames()
	for {
		windows.WaitForSingleObject(d.event, 100)
		for {
			r.reading.begin()
			n := d.read(in)
			if n == 0 {
				r.reading.end()
				break
			}
			r.n.handed.Add(int64(n))
			var out [linkCount][]byte
			var k [linkCount]int64
			r.mu.Lock()
			for i := range n {
				b := in.slot(i)
				size := int(le.Uint32(b[20:]))
				if size < 14 || size > maxFrame {
					r.n.badSize.Add(1)
					continue
				}
				f := b[headSize:][:size]
				to := r.shape.toGuest(f, le.Uint32(b[16:])&flagSent != 0)
				for l := range out {
					if to&(1<<l) != 0 {
						out[l] = append(binary.BigEndian.AppendUint32(out[l], uint32(size)), f...)
						k[l]++
					}
				}
			}
			r.mu.Unlock()
			for l := range out {
				r.give(l, out[l], k[l])
			}
			r.reading.end()
		}
	}
}

// give queues k frames for one of the guest's cards. A guest that is not reading loses them, as a
// card with a full queue drops.
func (r *relay) give(link int, b []byte, k int64) {
	if k == 0 {
		return
	}
	if c := r.links[link].conn.Load(); c != nil {
		select {
		case c.out <- b:
			r.n.toGuest.Add(k)
			return
		default:
		}
	}
	r.n.dropped.Add(k)
}

// accept gives a card of the guest's to each new connection of qemu's; the one before it ends.
func (r *relay) accept(link int, ln net.Listener) {
	for {
		nc, err := ln.Accept()
		if err != nil {
			log.Fatalf("%s: %v", ln.Addr(), err) // the service manager starts it again
		}
		c := &conn{nc, make(chan []byte, 64)}
		if was := r.links[link].conn.Swap(c); was != nil {
			was.Close()
		}
		log.Printf("qemu connected to %s", filepath.Base(ln.Addr().String()))
		done := make(chan struct{})
		go func() {
			for {
				select {
				case b := <-c.out:
					if _, err := c.Write(b); err != nil {
						c.Close()
						return
					}
				case <-done:
					return
				}
			}
		}()
		go func() {
			err := r.fromGuest(link, c)
			close(done)
			r.links[link].conn.CompareAndSwap(c, nil)
			c.Close()
			log.Printf("qemu gone from %s: %v", filepath.Base(ln.Addr().String()), err)
		}()
	}
}

// fromGuest carries what one of the guest's cards sends out of the PC's card, up to this PC and to
// the guest's other card, all that is waiting in one call.
func (r *relay) fromGuest(link int, c io.Reader) error {
	in := bufio.NewReaderSize(c, batch*(4+maxFrame))
	wire, host := newFrames(), newFrames()
	f := make([]byte, maxFrame)
	for {
		w, h := 0, 0
		// In the for line, so that a frame that is skipped cannot leave the ones before it waiting.
		for more := true; more; more = w < batch && h < batch && in.Buffered() >= 4 {
			head, err := in.Peek(4)
			if err != nil {
				return err
			}
			size := int(binary.BigEndian.Uint32(head))
			in.Discard(4)
			if size < 14 || size > maxFrame {
				if size > 1<<20 {
					return errors.New("the stream is not frames")
				}
				r.n.badSize.Add(1)
				in.Discard(size)
				continue
			}
			if _, err := io.ReadFull(in, f[:size]); err != nil {
				return err
			}
			r.mu.Lock()
			if r.shape == nil {
				r.mu.Unlock()
				continue // the agent has not said who the guest is
			}
			links, toWire, toPC := r.shape.fromGuest(link, f[:size])
			if toWire {
				if r.shape.learn(link, f[:size]) && r.shape.shared {
					r.instruct()
				}
				r.shape.dress(wire.put(w, f[:size], sendToCard))
				w++
			}
			r.mu.Unlock()
			if toPC {
				host.put(h, f[:size], sendToPC)
				h++
			}
			for l := range linkCount {
				if links&(1<<l) != 0 {
					r.give(l, append(binary.BigEndian.AppendUint32(nil, uint32(size)), f[:size]...), 1)
				}
			}
		}
		r.links[link].sending.begin()
		r.send(sendToCard, wire, w, &r.n.toWire)
		r.send(sendToPC, host, h, &r.n.toPC)
		r.links[link].sending.end()
	}
}

func (r *relay) send(code uint32, q *frames, n int, count *atomic.Int64) {
	if n == 0 {
		return
	}
	d := r.dev.Load()
	if d == nil {
		r.n.failed.Add(int64(n))
		return
	}
	id := d.id.Load()
	if id == 0 || code == sendToPC && id != r.pcOn.Load() || d.send(id, code, q, n) != nil {
		r.n.failed.Add(int64(n))
		return
	}
	count.Add(int64(n))
}
