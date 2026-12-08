package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// QMP, QEMU's machine protocol, is the host's control channel to the VM itself, as distinct from
// the virtio-serial channel, which reaches the guest OS inside it: everything this file does must
// keep working when the guest OS is wedged, mid-reboot, or not yet booted.
//
// It is line-oriented JSON over a unix socket QEMU serves (the shape the agent already speaks to
// the guest agent), so it needs no new process, no daemon, and no coordination. A connection is
// dialled per call rather than held open: these are rare, deliberate operations, and a long-lived
// handle to total control of the VM is a liability with no benefit.
//
// Security: QMP is unrestricted control of the VM (reset, stop, dump guest RAM to a file), with no
// capability subsetting to hide behind, so the containment is the filesystem: the socket lives in
// a directory the agent creates 0700 root (see Launch). Connecting to a unix socket requires write
// permission on it and QEMU creates it 0755, so the directory is the second lock rather than the
// only one; it is deliberate either way.

// qmpTimeout bounds a single request/response exchange. QMP replies are effectively immediate
// (QEMU answers from its main loop); this makes a wedged QEMU an error instead of a hang, since
// this channel exists to act when things are already going wrong.
const qmpTimeout = 10 * time.Second

// qmpConn is one dialled, capability-negotiated QMP session.
type qmpConn struct {
	c   net.Conn
	dec *json.Decoder
}

// qmpMessage is the union QEMU sends: a greeting, a command reply, an error, or an
// asynchronous event. Exactly one field is populated per message.
type qmpMessage struct {
	QMP    json.RawMessage `json:"QMP"`
	Return json.RawMessage `json:"return"`
	Error  *struct {
		Class string `json:"class"`
		Desc  string `json:"desc"`
	} `json:"error"`
	Event string `json:"event"`
}

// dialQMP connects and completes the capabilities handshake, after which QEMU accepts
// commands. QMP opens in "capabilities negotiation mode" and rejects everything else until
// qmp_capabilities has been executed, so this is not optional politeness.
func dialQMP(ctx context.Context, path string) (*qmpConn, error) {
	if path == "" {
		return nil, fmt.Errorf("platform: no QMP socket configured for this guest")
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("platform: dial QMP %s: %w", path, err)
	}
	q := &qmpConn{c: c, dec: json.NewDecoder(c)}
	// The handshake is bounded by qmpTimeout, the command by the caller's context, and the two
	// must not share a deadline. A frozen QEMU never sends the greeting, so a caller's long budget
	// handed to the handshake is a hang for the whole of it: the recovery ladder (host.rebootGuest)
	// and the rollback leg (osUpgrade.restoreImage) budget ~6.5 minutes for stop + relaunch, and
	// their ACPI attempt would sit in this Decode for all of it before falling back to the forced
	// stop. nixosTest/agent-recover SIGSTOPs QEMU to prove it does not.
	//
	// Each gets its honest bound: connection setup on a local unix socket is sub-second on any QEMU
	// alive at all, so silence means the process is gone or stopped, which more waiting cannot
	// change, while a command keeps the budget its caller chose. The deadline is tightened for the
	// handshake and handed back to the caller's context before the command runs.
	setupDeadline := time.Now().Add(qmpTimeout)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(setupDeadline) {
		setupDeadline = deadline // a caller in more of a hurry than we are still wins
	}
	_ = c.SetDeadline(setupDeadline)
	// The greeting arrives unprompted; read it before speaking, or the handshake races it. An
	// event may come ahead of it: QEMU's monitor keeps one output buffer across its connections,
	// and an event emitted as the last one closed (a block job's completion, right after the
	// command that completed it) is sent to the next. It was that connection's, and is skipped.
	var greeting qmpMessage
	for {
		greeting = qmpMessage{}
		if err := q.dec.Decode(&greeting); err != nil {
			q.close()
			return nil, fmt.Errorf("platform: QMP greeting: %w", err)
		}
		if greeting.Event == "" {
			break
		}
	}
	if greeting.QMP == nil {
		q.close()
		return nil, fmt.Errorf("platform: QMP: first message was not a greeting")
	}
	if _, err := q.execute("qmp_capabilities", nil); err != nil {
		q.close()
		return nil, err
	}
	// Handshake done: the command gets the caller's deadline, or qmpTimeout when it set none.
	cmdDeadline := time.Now().Add(qmpTimeout)
	if deadline, ok := ctx.Deadline(); ok {
		cmdDeadline = deadline
	}
	_ = c.SetDeadline(cmdDeadline)
	return q, nil
}

// execute sends one command and returns its result. Asynchronous events (SHUTDOWN,
// POWERDOWN, RESET, …) can arrive at any time, including between the command and its reply,
// so they are skipped rather than mistaken for one -- the single subtlety of the protocol.
func (q *qmpConn) execute(cmd string, args any) (json.RawMessage, error) {
	req := map[string]any{"execute": cmd}
	if args != nil {
		req["arguments"] = args
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := q.c.Write(append(body, '\n')); err != nil {
		return nil, fmt.Errorf("platform: QMP %s: write: %w", cmd, err)
	}
	for {
		var msg qmpMessage
		if err := q.dec.Decode(&msg); err != nil {
			return nil, fmt.Errorf("platform: QMP %s: read: %w", cmd, err)
		}
		switch {
		case msg.Event != "":
			continue // asynchronous, not our reply
		case msg.Error != nil:
			return nil, fmt.Errorf("platform: QMP %s: %s: %s", cmd, msg.Error.Class, msg.Error.Desc)
		case msg.Return != nil:
			return msg.Return, nil
		default:
			return nil, fmt.Errorf("platform: QMP %s: unrecognised reply", cmd)
		}
	}
}

func (q *qmpConn) close() error { return q.c.Close() }

// qmpExecute dials, runs one command, and hangs up.
func qmpExecute(ctx context.Context, path, cmd string, args any) (json.RawMessage, error) {
	q, err := dialQMP(ctx, path)
	if err != nil {
		return nil, err
	}
	defer q.close()
	return q.execute(cmd, args)
}

// Shutdown asks the guest OS to power off cleanly (an ACPI power-button event) and waits until the
// VM is actually gone: the counterpart to Stop, which kills QEMU (a power cut, from the guest's
// point of view).
//
// It does not escalate on its own. A guest that ignores ACPI is a decision, not a detail (the
// caller may force it with Stop, or abandon what it was doing and leave the guest serving), so
// this reports the failure and leaves the choice upstream.
func (g *Guest) Shutdown(ctx context.Context, grace time.Duration) error {
	if g == nil || g.unit == "" {
		return nil
	}
	if _, err := qmpExecute(ctx, g.QMPSock, "system_powerdown", nil); err != nil {
		return err
	}
	return g.WaitStopped(ctx, grace)
}

// GuestShutdownGrace bounds the clean powerdown ShutdownVM waits for. A NixOS guest's own
// shutdown was measured at ~25s, so this is generous rather than tight; the unit's
// TimeoutStopSec (guestStopTimeout) is set above it so systemd's SIGKILL arrives after we have
// given up, never through the middle of a shutdown that was working.
const GuestShutdownGrace = 60 * time.Second

// ShutdownVM is Guest.Shutdown for a caller that has a socket path and nothing else: the guest
// unit's own ExecStop, which runs as a separate process with no Guest handle to hold.
//
// It cannot reuse Guest.Shutdown, whose WaitStopped judges the unit by its ActiveState: inside its
// own unit's ExecStop the unit reads "deactivating" for as long as this function runs. Reading
// that as stopped (`is-active`) would report a clean shutdown while the guest is still flushing,
// and systemd would kill QEMU underneath it; reading it as still-running, as WaitStopped does,
// waits on a state only this function's own return can clear (self-deadlock). So this judges the
// VM by the monitor socket, which belongs to QEMU rather than to systemd's opinion of it: a failed
// dial means the process is gone (QEMU unlinks the socket at exit, and a leftover file refuses the
// connection, so neither needs special-casing). A socket already unreachable on entry is success,
// not failure: the commonest caller is a stop after something else already killed QEMU (Stop's
// SIGKILL, a crash), and "there is no VM to power down" is that request satisfied.
func ShutdownVM(ctx context.Context, qmpSock string, grace time.Duration) error {
	if !qmpReachable(ctx, qmpSock) {
		return nil // nothing there to power down
	}
	if _, err := qmpExecute(ctx, qmpSock, "system_powerdown", nil); err != nil {
		if !qmpReachable(ctx, qmpSock) {
			return nil // it went away while we were asking -- the request is moot, not failed
		}
		return err
	}
	deadline := time.Now().Add(grace)
	for {
		if !qmpReachable(ctx, qmpSock) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("platform: guest at %s still running %s after the power button", qmpSock, grace)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// qmpReachable reports whether anything is still listening on the monitor socket -- the probe
// ShutdownVM uses for "is QEMU gone". It dials and hangs up without speaking QMP: the handshake
// would tell us nothing more and costs a round trip on a process that is busy dying.
func qmpReachable(ctx context.Context, path string) bool {
	if path == "" {
		return false
	}
	dial, cancel := context.WithTimeout(ctx, qmpTimeout)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(dial, "unix", path)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// Accelerator reports which accelerator the running VM actually got, by name ("kvm", "whpx",
// "tcg", ...): QEMU's own answer (`query-accelerators`), not an inference from the argv or from
// /dev/kvm. It has to be asked because QEMUSpec.Accel is a fallback list ("kvm:tcg"): the command
// line says what the host requested, only the VM knows what it got. The fallback is deliberate
// and supported (the no-virt host) but silent, and costs roughly an order of magnitude of guest
// speed, so the one place it must not stay silent is the log a future performance question
// starts from (host.bringUp logs it).
//
// ⚠️ It asks for a name, not a yes/no about KVM, and the difference is not cosmetic: `query-kvm`
// answers `{"enabled": false, "present": false}` on a perfectly accelerated WHPX guest (measured
// on Windows), because it asks whether the accelerator is KVM specifically, and its `present` is
// QEMU's `accel_find("kvm")`, i.e. is KVM compiled into this binary, true on every Linux build no
// matter what the host can do.
//
// `query-accelerators` needs QEMU 10.2+, which nixosTest/qemu-bundle.nix ships; an older qemu
// errors here and the caller logs that it could not ask. There is deliberately no `query-kvm`
// fallback: a second code path maintained forever for a qemu we do not ship is the wrong trade.
func (g *Guest) Accelerator(ctx context.Context) (string, error) {
	if g == nil {
		return "", fmt.Errorf("platform: no guest to ask about acceleration")
	}
	raw, err := qmpExecute(ctx, g.QMPSock, "query-accelerators", nil)
	if err != nil {
		return "", err
	}
	var out struct {
		Enabled string `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("platform: query-accelerators: %w", err)
	}
	if out.Enabled == "" {
		return "", fmt.Errorf("platform: query-accelerators named no accelerator")
	}
	return out.Enabled, nil
}

// AccelTCG is the one accelerator name that means the guest is being emulated rather than
// accelerated. Every other name QEMU can return is some hypervisor doing the work, so callers test
// for this one rather than enumerating the rest: the list grows with QEMU, the emulator does not.
const AccelTCG = "tcg"

// WaitStopped blocks until the VM is actually gone, the only honest confirmation that a shutdown
// happened: every way of asking for one (the guest agent's os.poweroff, the ACPI button) returns
// as soon as the request is accepted, and the caller's next act is usually to touch the disk QEMU
// still has open. "Gone" means the unit is at rest, not merely non-"active" (see unitAtRest).
func (g *Guest) WaitStopped(ctx context.Context, grace time.Duration) error {
	if g == nil || g.unit == "" {
		return nil
	}
	deadline := time.Now().Add(grace)
	for {
		if unitStopped(g.unit) {
			return nil
		}
		if time.Now().After(deadline) {
			// Report what the unit still looks like: "the guest ignored us" and "it powered
			// off but the unit lingered" are different faults with the same symptom.
			state, _ := unitState(g.unit)
			return fmt.Errorf("platform: guest %s still running %s after being asked to stop (unit is %q)",
				g.unit, grace, state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Reset forces an immediate VM reset -- the hard reboot for a guest that is wedged past
// talking to (its agent unreachable, ACPI ignored). It is not the reboot mechanism: a planned
// reboot shuts down cleanly and relaunches.
func (g *Guest) Reset(ctx context.Context) error {
	if g == nil || g.unit == "" {
		return nil
	}
	_, err := qmpExecute(ctx, g.QMPSock, "system_reset", nil)
	return err
}

// systemNetdev is the id of the guest's system NIC backend, the tap on the household's LAN.
const systemNetdev = "net1"

// SetSystemLink sets the link of the guest's system NIC, the tap on the household's LAN, up or
// down: QMP set_link on its netdev. The guest's NIC sees the edge either way. On Windows the
// bundled qemu also sets the TAP adapter's media status from it, so a bridge of the TAP and the
// household's NIC reads disconnected to Windows when that NIC has lost its carrier, instead of
// being held up by the TAP.
func (g *Guest) SetSystemLink(ctx context.Context, up bool) error {
	if g == nil || g.QMPSock == "" {
		return fmt.Errorf("platform: no guest monitor to set the link on")
	}
	_, err := qmpExecute(ctx, g.QMPSock, "set_link", map[string]any{"name": systemNetdev, "up": up})
	return err
}

// AnnounceSelf has qemu announce the guest's NICs on their networks: RARP frames from each NIC's
// MAC, and -- virtio-net's guest-announce -- a request the guest kernel answers with a gratuitous
// ARP for every address on the NIC, the VIP included. It is for a link that came back with the
// guest's addresses unchanged: a bridge in front of the guest may have forgotten where they live,
// and the guest itself has no reason to say. The timing is qemu's own documented default, five
// rounds 50 ms apart growing to 550; announce-self requires it stated.
func (g *Guest) AnnounceSelf(ctx context.Context) error {
	if g == nil || g.QMPSock == "" {
		return fmt.Errorf("platform: no guest monitor to announce through")
	}
	_, err := qmpExecute(ctx, g.QMPSock, "announce-self", map[string]any{"initial": 50, "max": 550, "rounds": 5, "step": 100})
	return err
}

// serviceNetdev is the id of the guest's service NIC backend, where the VIP lives on a substrate
// with two taps (an ipvtap station's second child).
const serviceNetdev = "net2"

// SetServiceLink sets the link of the guest's service NIC up or down, as SetSystemLink does the
// system NIC's: the lease's probe silences the VIP with it on Linux, where qemu's tap backend
// changes nothing on the host, so only the guest sees the edge.
func (g *Guest) SetServiceLink(ctx context.Context, up bool) error {
	if g == nil || g.QMPSock == "" {
		return fmt.Errorf("platform: no guest monitor to set the link on")
	}
	_, err := qmpExecute(ctx, g.QMPSock, "set_link", map[string]any{"name": serviceNetdev, "up": up})
	return err
}

// AddMemory grows the running VM by one DIMM of MemoryStepMB: a RAM backend, then the DIMM that
// plugs it in. The guest's kernel sees an ACPI memory-hotplug event and onlines the memory itself,
// in the zone its onlining switch names at that moment, which the caller sets first. It is the one
// way the VM grows, on every accelerator: QEMU's virtio-mem is built for Linux hosts only, and DIMM
// hotplug was measured working under both KVM and WHPX.
//
// movable says which zone the caller had the guest online it in, and the DIMM's id carries it
// (movableDIMMPrefix), so the VM itself answers which of its DIMMs the guest can give back: an
// agent restarted while the guest keeps running has no record to answer from. The id says what
// the DIMM was plugged as. A guest that rebooted inside the same VM onlines it afresh for its
// kernel, and then refuses a removal, which RemoveMemory's caller reads as any other refusal.
//
// The next free id is read off the backends QEMU already holds, never a counter, for the same
// reason: a counter would restart at zero and collide with a DIMM the previous agent added. A
// backend whose DIMM failed to plug is deleted before returning; if even that fails, Memory deletes
// it. It needs a launch with room to grow (QEMUSpec.MaxMemoryMB); on one without, QEMU refuses the
// DIMM and this returns that refusal.
func (g *Guest) AddMemory(ctx context.Context, movable bool) error {
	if g == nil {
		return fmt.Errorf("platform: no guest to add memory to")
	}
	q, err := dialQMP(ctx, g.QMPSock)
	if err != nil {
		return err
	}
	defer q.close()
	raw, err := q.execute("query-memdev", nil)
	if err != nil {
		return err
	}
	n, err := nextMemoryID(raw)
	if err != nil {
		return err
	}
	mem, dimm := fmt.Sprintf("%s%d", memBackendPrefix, n), dimmID(n, movable)
	if _, err := q.execute("object-add", map[string]any{
		"qom-type": "memory-backend-ram", "id": mem, "size": int64(MemoryStepMB) << 20,
	}); err != nil {
		return fmt.Errorf("platform: add memory: %w", err)
	}
	if _, err := q.execute("device_add", map[string]any{"driver": "pc-dimm", "id": dimm, "memdev": mem}); err != nil {
		_, _ = q.execute("object-del", map[string]any{"id": mem})
		return fmt.Errorf("platform: add memory: %w", err)
	}
	return nil
}

// DIMM is one DIMM of the running VM, as QEMU holds it.
type DIMM struct {
	ID string
	MB int
	// Movable: plugged for the guest's movable zone (AddMemory), where the guest's kernel keeps
	// nothing of its own, so the guest can give it back.
	Movable bool
	// Leaving: RemoveMemory asked for it and the guest is still emptying it.
	Leaving bool
	// Refused: RemoveMemory asked for it and the guest refused; it stays until the next launch.
	Refused bool
}

// Memory is the running VM's memory as QEMU holds it: the memory it booted with and every DIMM
// plugged since, oldest first.
type Memory struct {
	BaseMB int
	DIMMs  []DIMM
	// FreedMB is what this read handed back to the host: see Guest.Memory.
	FreedMB int
}

// MB is the VM's whole size.
func (m Memory) MB() int {
	n := m.BaseMB
	for _, d := range m.DIMMs {
		n += d.MB
	}
	return n
}

// The guest's answers to a removal, as ACPI's _OST carries them and QEMU keeps them per slot: the
// source of an eject request, and the two statuses that are not a refusal (done, which leaves no
// DIMM to read it on, and still working).
const (
	ostEjectRequest    = 3
	ostSuccess         = 0
	ostEjectInProgress = 0x84
)

// Memory reads the VM's memory, and finishes what a removal started: a DIMM the guest has let go
// of leaves its RAM backend behind, which holds the host's memory until it is deleted, and QEMU
// allows that only once the DIMM is gone. So every backend of ours with no DIMM is deleted here,
// by the one reader that sees both lists, and FreedMB says how much that was. It is also what
// clears a backend AddMemory could not roll back.
func (g *Guest) Memory(ctx context.Context) (Memory, error) {
	if g == nil {
		return Memory{}, fmt.Errorf("platform: no guest to size")
	}
	q, err := dialQMP(ctx, g.QMPSock)
	if err != nil {
		return Memory{}, err
	}
	defer q.close()
	var raw [4]json.RawMessage
	for i, cmd := range []string{"query-memory-size-summary", "query-memory-devices", "query-acpi-ospm-status", "query-memdev"} {
		if raw[i], err = q.execute(cmd, nil); err != nil {
			return Memory{}, err
		}
	}
	m, spare, err := parseMemory(raw[0], raw[1], raw[2], raw[3])
	if err != nil {
		return Memory{}, err
	}
	for id, mb := range spare {
		if _, err := q.execute("object-del", map[string]any{"id": id}); err != nil {
			return m, fmt.Errorf("platform: free the memory behind %s: %w", id, err)
		}
		m.FreedMB += mb
	}
	return m, nil
}

// parseMemory reads the four replies Memory asks for: the boot size, the DIMMs, what the guest
// said about each slot, and the RAM backends. spare is every backend of ours no DIMM uses, with
// its size in MB.
func parseMemory(summary, devices, ospm, memdevs json.RawMessage) (m Memory, spare map[string]int, err error) {
	var s struct {
		Base int64 `json:"base-memory"`
	}
	if err := json.Unmarshal(summary, &s); err != nil || s.Base == 0 {
		return Memory{}, nil, fmt.Errorf("platform: query-memory-size-summary: %q", summary)
	}
	m.BaseMB = int(s.Base >> 20)
	var devs []struct {
		Type string `json:"type"`
		Data struct {
			ID     string `json:"id"`
			Memdev string `json:"memdev"`
			Addr   int64  `json:"addr"`
			Size   int64  `json:"size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(devices, &devs); err != nil {
		return Memory{}, nil, fmt.Errorf("platform: query-memory-devices: %w", err)
	}
	var slots []struct {
		Device string `json:"device"`
		Source int    `json:"source"`
		Status int    `json:"status"`
	}
	if err := json.Unmarshal(ospm, &slots); err != nil {
		return Memory{}, nil, fmt.Errorf("platform: query-acpi-ospm-status: %w", err)
	}
	var backends []struct {
		ID   string `json:"id"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(memdevs, &backends); err != nil {
		return Memory{}, nil, fmt.Errorf("platform: query-memdev: %w", err)
	}
	// Oldest first: QEMU places each DIMM at the lowest free address, so the address is the order
	// they were plugged in for as long as the newest is the one removed.
	sort.Slice(devs, func(i, j int) bool { return devs[i].Data.Addr < devs[j].Data.Addr })
	used := map[string]bool{}
	for _, d := range devs {
		if d.Type != "dimm" {
			continue
		}
		used[strings.TrimPrefix(d.Data.Memdev, "/objects/")] = true
		dimm := DIMM{ID: d.Data.ID, MB: int(d.Data.Size >> 20), Movable: strings.HasPrefix(d.Data.ID, movableDIMMPrefix)}
		for _, slot := range slots {
			if slot.Device == d.Data.ID && slot.Source == ostEjectRequest {
				dimm.Leaving = slot.Status == ostEjectInProgress
				dimm.Refused = slot.Status != ostEjectInProgress && slot.Status != ostSuccess
			}
		}
		m.DIMMs = append(m.DIMMs, dimm)
	}
	spare = map[string]int{}
	for _, b := range backends {
		if strings.HasPrefix(b.ID, memBackendPrefix) && !used[b.ID] {
			spare[b.ID] = int(b.Size >> 20)
		}
	}
	return m, spare, nil
}

// RemoveMemory asks the guest to give one DIMM back, and returns once it is asked. The guest's
// kernel then empties the DIMM and lets go of it, or refuses, in its own time: Memory reads which
// (DIMM.Leaving, DIMM.Refused, or the DIMM gone) and frees the RAM behind one that left.
//
// It is not an attempt. Once asked, the guest's kernel empties the DIMM by whatever that takes,
// swap and then the OOM killer, so the whole safety of a removal is the caller's decision to ask.
func (g *Guest) RemoveMemory(ctx context.Context, id string) error {
	if g == nil {
		return fmt.Errorf("platform: no guest to take memory from")
	}
	if _, err := qmpExecute(ctx, g.QMPSock, "device_del", map[string]any{"id": id}); err != nil {
		return fmt.Errorf("platform: remove memory %s: %w", id, err)
	}
	return nil
}

// MemoryMB is the running VM's memory as QEMU holds it: the boot memory plus every DIMM plugged
// since. It is the VM's answer, not a record, so it is right after an agent restart and resets
// with each launch exactly as the VM does.
func (g *Guest) MemoryMB(ctx context.Context) (int, error) {
	if g == nil {
		return 0, fmt.Errorf("platform: no guest to size")
	}
	raw, err := qmpExecute(ctx, g.QMPSock, "query-memory-size-summary", nil)
	if err != nil {
		return 0, err
	}
	var s struct {
		Base    int64 `json:"base-memory"`
		Plugged int64 `json:"plugged-memory"`
	}
	if err := json.Unmarshal(raw, &s); err != nil || s.Base == 0 {
		return 0, fmt.Errorf("platform: query-memory-size-summary: %q", raw)
	}
	return int((s.Base + s.Plugged) >> 20), nil
}

// ResizeStateDisk tells the running VM its state disk is now size bytes. The file must already be
// that large (ExtendThick, before this): QEMU only changes the size the guest is shown, and the
// guest's kernel picks it up as a capacity change on the virtio disk. Like a DIMM, it lasts as
// long as the file does -- the next launch opens the grown file -- so nothing has to remember it.
func (g *Guest) ResizeStateDisk(ctx context.Context, size int64) error {
	if g == nil {
		return fmt.Errorf("platform: no guest to resize a disk on")
	}
	if _, err := qmpExecute(ctx, g.QMPSock, "block_resize", map[string]any{"device": StateDriveID, "size": size}); err != nil {
		return fmt.Errorf("platform: resize the state disk to %d bytes: %w", size, err)
	}
	return nil
}

// ResizeDataDisk tells the running VM its data disk is now size bytes, the file already that
// large, as ResizeStateDisk does for the state disk.
func (g *Guest) ResizeDataDisk(ctx context.Context, size int64) error {
	if g == nil {
		return fmt.Errorf("platform: no guest to resize a disk on")
	}
	if _, err := qmpExecute(ctx, g.QMPSock, "block_resize", map[string]any{"device": DataDriveID, "size": size}); err != nil {
		return fmt.Errorf("platform: resize the data disk to %d bytes: %w", size, err)
	}
	return nil
}

// memBackendPrefix names the RAM backends AddMemory creates, so its ids never meet QEMU's own
// (the boot RAM is a backend too, named by the machine).
const memBackendPrefix = "briard-mem"

// dimmPrefix and movableDIMMPrefix name the DIMMs AddMemory plugs, by the zone the guest onlined
// them in: for its kernel, or movable.
const (
	dimmPrefix        = "briard-dimm"
	movableDIMMPrefix = "briard-movable-dimm"
)

// dimmID is the id of the DIMM over backend n, which says the zone it was plugged for.
func dimmID(n int, movable bool) string {
	if movable {
		return fmt.Sprintf("%s%d", movableDIMMPrefix, n)
	}
	return fmt.Sprintf("%s%d", dimmPrefix, n)
}

// nextMemoryID reads query-memdev's reply and returns the smallest n for which
// briard-mem<n> does not exist yet.
func nextMemoryID(raw json.RawMessage) (int, error) {
	var devs []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &devs); err != nil {
		return 0, fmt.Errorf("platform: query-memdev: %w", err)
	}
	taken := map[string]bool{}
	for _, d := range devs {
		taken[d.ID] = true
	}
	n := 0
	for taken[fmt.Sprintf("%s%d", memBackendPrefix, n)] {
		n++
	}
	return n, nil
}

// DebugConsoleName is the debug console's socket; DebugConsolePath puts it beside the monitor that
// arms it, rather than anywhere a second setting could name. That derivation is the containment:
// Launch makes the QMP directory 0700 root (secureQMPDir), so a socket placed there inherits it,
// while the same socket in, say, /tmp would be a world-reachable door onto an autologin root shell.
// So there is exactly one input, the monitor's own path, and no configuration that can pull the
// two apart.
const DebugConsoleName = "console.sock"

func DebugConsolePath(qmpSock string) string {
	return filepath.Join(filepath.Dir(qmpSock), DebugConsoleName)
}

// DebugArm points the guest's debug console (ttyS1) at a unix socket, on a guest that is already
// running; QEMU listens on consoleSock. The backend moves, not the port: QEMU cannot
// hot-add a serial port at all (`device_add isa-serial` is refused outright with "Bus 'isa.0' does
// not support hotplugging", measured on the machine type qemuArgs asks for), but it will change a
// chardev under a live frontend, which is why serialArgs gives every guest the port up front with
// nothing behind it. So arming costs no relaunch: the guest's getty has sat on that port since
// boot, reading a device that never had anything to say.
//
// QEMU creates the socket in the QMP directory, which Launch has already made 0700 root
// (secureQMPDir): the monitor's own containment, and the honest one, since a caller who can reach
// QMP can already dump this guest's RAM, so a shell inside it is not a new power.
func DebugArm(ctx context.Context, qmpSock, consoleSock string) error {
	_, err := qmpExecute(ctx, qmpSock, "chardev-change", map[string]any{
		"id": DebugChardevID,
		"backend": map[string]any{
			"type": "socket",
			"data": map[string]any{
				"addr":   map[string]any{"type": "unix", "data": map[string]any{"path": consoleSock}},
				"server": true,
				"wait":   false, // never block the VM on someone connecting
			},
		},
	})
	if err != nil {
		return fmt.Errorf("platform: arm debug console: %w", err)
	}
	return nil
}

// DebugDisarm puts the debug console back on a null backend. QEMU unlinks the socket when it does,
// the property worth having: "is this node open?" is then a question the filesystem answers, not a
// claim some state file makes, and nothing can be left behind saying yes when the answer is no. A
// relaunch disarms just as thoroughly, since every launch starts the port null-backed. Safe to
// call when the console was never armed: changing a null backend to a null backend is what QEMU
// does either way, and the caller is usually a deferred cleanup that cannot know.
func DebugDisarm(ctx context.Context, qmpSock string) error {
	_, err := qmpExecute(ctx, qmpSock, "chardev-change", map[string]any{
		"id":      DebugChardevID,
		"backend": map[string]any{"type": "null", "data": map[string]any{}},
	})
	if err != nil {
		return fmt.Errorf("platform: disarm debug console: %w", err)
	}
	return nil
}

// A disk's move to another file, while the VM runs: QEMU's own mirror copies the disk the guest
// is attached to into the new file and, asked to complete, switches the guest's drive onto it
// without the guest seeing anything change. Each step below is one QMP command; the caller
// (the host's storage move) decides the order and holds the record a restart reads.

// DiskMirror is a disk's copy in flight, as QEMU reports it (query-block-jobs).
type DiskMirror struct {
	Status string // the job's state: "running", "ready", "concluded", ...; "" when there is none
	Ready  bool   // the copy has caught up with the disk once
	// Synced is every write now reaching both files before the guest is told it is done
	// (actively-synced, write-blocking mode): from here the two files differ only by what is
	// in flight, and a paused VM has nothing in flight.
	Synced      bool
	Done, Total int64  // bytes copied, of the bytes to copy
	Err         string // why a job failed, once it has concluded
}

// mirrorJob is the job a disk's mirror runs as, named by the drive so a restart can find it.
func mirrorJob(drive string) string { return "briard-move-" + drive }

// MirrorDisk starts copying the drive (DataDriveID, StateDriveID) into target, an existing file
// of the disk's size reserved by the caller (AllocateForCopy). The copy is write-blocking: once
// it has caught up, every guest write lands in both files before it is acknowledged, so the copy
// stays caught up under any load and a pause can switch at once. target-is-zero is what
// AllocateForCopy made (copyTargetIsZero): on Linux the file reads as zeros, so nothing is
// written to make it so; on Windows it holds whatever the drive held, so every byte is written.
// The new node keeps QEMU's default
// discard=ignore, so no write of zeros ever punches a hole in the thick file, and the drive's
// own cache mode (diskCache).
func (g *Guest) MirrorDisk(ctx context.Context, drive, target string) error {
	if g == nil {
		return fmt.Errorf("platform: no guest to move a disk of")
	}
	// A node name is at most 31 characters; a time makes it new for every move of this VM's life,
	// since the node a finished move switched to stays in the VM under its name.
	node := fmt.Sprintf("briard-mv-%x", time.Now().UnixNano())
	cache := map[string]any{"direct": diskCache == "none", "no-flush": false}
	add := map[string]any{
		"driver": "raw", "node-name": node, "cache": cache,
		"file": map[string]any{"driver": "file", "filename": target, "cache": cache},
	}
	if _, err := qmpExecute(ctx, g.QMPSock, "blockdev-add", add); err != nil {
		return fmt.Errorf("platform: opening %s for the copy: %w", target, err)
	}
	if _, err := qmpExecute(ctx, g.QMPSock, "blockdev-mirror", map[string]any{
		"job-id": mirrorJob(drive), "device": drive, "target": node, "sync": "full",
		"copy-mode": "write-blocking", "target-is-zero": copyTargetIsZero, "auto-dismiss": false,
	}); err != nil {
		_, _ = qmpExecute(ctx, g.QMPSock, "blockdev-del", map[string]any{"node-name": node})
		return fmt.Errorf("platform: starting the copy of %s into %s: %w", drive, target, err)
	}
	return nil
}

// Mirror is the drive's copy as QEMU has it now; Status "" when no copy of it exists.
func (g *Guest) Mirror(ctx context.Context, drive string) (DiskMirror, error) {
	if g == nil {
		return DiskMirror{}, fmt.Errorf("platform: no guest")
	}
	raw, err := qmpExecute(ctx, g.QMPSock, "query-block-jobs", nil)
	if err != nil {
		return DiskMirror{}, err
	}
	return parseMirror(raw, mirrorJob(drive))
}

func parseMirror(raw json.RawMessage, job string) (DiskMirror, error) {
	var jobs []struct {
		Device         string `json:"device"`
		Status         string `json:"status"`
		Ready          bool   `json:"ready"`
		ActivelySynced bool   `json:"actively-synced"`
		Offset         int64  `json:"offset"`
		Len            int64  `json:"len"`
		Error          string `json:"error"`
	}
	if err := json.Unmarshal(raw, &jobs); err != nil {
		return DiskMirror{}, fmt.Errorf("platform: query-block-jobs: %q", raw)
	}
	for _, j := range jobs {
		if j.Device == job {
			return DiskMirror{Status: j.Status, Ready: j.Ready, Synced: j.ActivelySynced,
				Done: j.Offset, Total: j.Len, Err: j.Error}, nil
		}
	}
	return DiskMirror{}, nil
}

// CompleteMirror switches the drive onto its copy and waits for QEMU to say how that ended: nil
// once the job concluded without an error, which the caller still reads back (DiskFile) before it
// trusts it. QEMU drains the disk and flushes the copy before it switches.
func (g *Guest) CompleteMirror(ctx context.Context, drive string) error {
	if g == nil {
		return fmt.Errorf("platform: no guest")
	}
	job := mirrorJob(drive)
	if _, err := qmpExecute(ctx, g.QMPSock, "block-job-complete", map[string]any{"device": job}); err != nil {
		return err
	}
	return g.endMirror(ctx, drive)
}

// CancelMirror ends the drive's copy without switching to it, if there is one, and lets the
// file go: the caller deletes it. A copy that is already gone is nothing to cancel.
func (g *Guest) CancelMirror(ctx context.Context, drive string) error {
	if g == nil {
		return fmt.Errorf("platform: no guest")
	}
	m, err := g.Mirror(ctx, drive)
	if err != nil || m.Status == "" {
		return err
	}
	if m.Status != "concluded" {
		if _, err := qmpExecute(ctx, g.QMPSock, "block-job-cancel", map[string]any{"device": mirrorJob(drive), "force": true}); err != nil {
			return err
		}
	}
	err = g.endMirror(ctx, drive)
	if err != nil && strings.Contains(err.Error(), "cancel") {
		err = nil // a cancelled job concludes with "operation canceled": the end asked for
	}
	if err == nil {
		g.dropMirrorNodes(ctx)
	}
	return err
}

// endMirror waits until the drive's job has concluded, dismisses it, and reports its error.
func (g *Guest) endMirror(ctx context.Context, drive string) error {
	job := mirrorJob(drive)
	for {
		m, err := g.Mirror(ctx, drive)
		if err != nil {
			return err
		}
		if m.Status == "" {
			return fmt.Errorf("platform: the copy of %s is gone", drive)
		}
		if m.Status == "concluded" {
			if _, err := qmpExecute(ctx, g.QMPSock, "job-dismiss", map[string]any{"id": job}); err != nil {
				return err
			}
			if m.Err != "" {
				return fmt.Errorf("platform: the copy of %s: %s", drive, m.Err)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// dropMirrorNodes closes every copy's file that no drive uses: the node a cancelled copy wrote
// into. One a finished move switched to is the drive's own, and QEMU refuses to close it.
func (g *Guest) dropMirrorNodes(ctx context.Context) {
	raw, err := qmpExecute(ctx, g.QMPSock, "query-named-block-nodes", map[string]any{"flat": true})
	if err != nil {
		return
	}
	var nodes []struct {
		NodeName string `json:"node-name"`
	}
	if json.Unmarshal(raw, &nodes) != nil {
		return
	}
	for _, n := range nodes {
		if strings.HasPrefix(n.NodeName, "briard-mv-") {
			_, _ = qmpExecute(ctx, g.QMPSock, "blockdev-del", map[string]any{"node-name": n.NodeName})
		}
	}
}

// DiskFile is the file the drive reads and writes now: what a switch is read back by.
func (g *Guest) DiskFile(ctx context.Context, drive string) (string, error) {
	if g == nil {
		return "", fmt.Errorf("platform: no guest")
	}
	raw, err := qmpExecute(ctx, g.QMPSock, "query-block", nil)
	if err != nil {
		return "", err
	}
	var blocks []struct {
		Device   string `json:"device"`
		Inserted *struct {
			File string `json:"file"`
		} `json:"inserted"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", fmt.Errorf("platform: query-block: %q", raw)
	}
	for _, b := range blocks {
		if b.Device == drive && b.Inserted != nil {
			return b.Inserted.File, nil
		}
	}
	return "", fmt.Errorf("platform: no drive %s in the VM", drive)
}

// Pause stops the VM's CPUs where they are, its disks drained and flushed, every file the VM
// has open included; Resume runs them on. The guest sees time pass and nothing else.
func (g *Guest) Pause(ctx context.Context) error {
	if g == nil {
		return fmt.Errorf("platform: no guest")
	}
	_, err := qmpExecute(ctx, g.QMPSock, "stop", nil)
	return err
}

// Resume runs a paused VM on.
func (g *Guest) Resume(ctx context.Context) error {
	if g == nil {
		return fmt.Errorf("platform: no guest")
	}
	_, err := qmpExecute(ctx, g.QMPSock, "cont", nil)
	return err
}

// Running reports whether the VM's CPUs run: false for a VM paused or not yet started, an error
// for one QMP does not answer for.
func (g *Guest) Running(ctx context.Context) (bool, error) {
	if g == nil {
		return false, fmt.Errorf("platform: no guest")
	}
	raw, err := qmpExecute(ctx, g.QMPSock, "query-status", nil)
	if err != nil {
		return false, err
	}
	var s struct {
		Running bool `json:"running"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return false, fmt.Errorf("platform: query-status: %q", raw)
	}
	return s.Running, nil
}

// Quit ends QEMU at once, as a power cut ends a machine: the guest is not asked. The host's
// supervision launches it again, from the files config.env names.
func (g *Guest) Quit(ctx context.Context) error {
	if g == nil {
		return fmt.Errorf("platform: no guest")
	}
	_, err := qmpExecute(ctx, g.QMPSock, "quit", nil)
	return err
}
