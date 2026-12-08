package platform

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"briard.io/internal/testsock"
)

// fakeQMP serves one connection the way QEMU does -- greeting first, then a reply per
// command -- and records the commands it was asked to run. replies are sent verbatim in
// order, so a test can interleave events with the reply it is waiting for.
func fakeQMP(t *testing.T, replies map[string][]string) (path string, got *[]string) {
	t.Helper()
	dir := testsock.Dir(t)
	path = filepath.Join(dir, "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	commands := []string{}
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte(`{"QMP":{"version":{"qemu":{"major":10}},"capabilities":[]}}` + "\n"))
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			var req struct {
				Execute string `json:"execute"`
			}
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				return
			}
			commands = append(commands, req.Execute)
			lines, ok := replies[req.Execute]
			if !ok {
				lines = []string{`{"return":{}}`}
			}
			for _, line := range lines {
				_, _ = c.Write([]byte(line + "\n"))
			}
		}
	}()
	return path, &commands
}

// The handshake is not optional politeness: QMP opens in capabilities-negotiation mode and
// refuses every other command until qmp_capabilities has run. So a command sent through this
// package must always be preceded by it, on every fresh connection.
func TestQMPNegotiatesBeforeCommanding(t *testing.T) {
	path, got := fakeQMP(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := qmpExecute(ctx, path, "system_powerdown", nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"qmp_capabilities", "system_powerdown"}
	if len(*got) != 2 || (*got)[0] != want[0] || (*got)[1] != want[1] {
		t.Errorf("commands = %v, want %v", *got, want)
	}
}

// QEMU's monitor keeps one output buffer across its connections, so an event emitted as one
// connection closed (a block job completing right after block-job-complete) reaches the next
// ahead of its greeting. That is the last connection's, and the handshake goes on past it: read
// as "not a greeting", it made a disk's switch look unconfirmed and the VM was restarted.
func TestQMPSkipsAnEventAheadOfTheGreeting(t *testing.T) {
	path := filepath.Join(testsock.Dir(t), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte(`{"event":"BLOCK_JOB_COMPLETED","data":{"device":"briard-move-briard-data"}}` + "\n"))
		_, _ = c.Write([]byte(`{"QMP":{"version":{"qemu":{"major":10}},"capabilities":[]}}` + "\n"))
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			_, _ = c.Write([]byte(`{"return":{}}` + "\n"))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := qmpExecute(ctx, path, "query-block", nil); err != nil {
		t.Fatalf("a QMP connection with an event ahead of its greeting: %v", err)
	}
}

// Events arrive asynchronously and can land between a command and its reply. Mistaking one
// for the reply would return success from a command that had not answered yet -- and the
// commands on this channel are the ones whose completion the caller acts on.
func TestQMPSkipsAsyncEvents(t *testing.T) {
	path, _ := fakeQMP(t, map[string][]string{
		"system_powerdown": {
			`{"event":"POWERDOWN","timestamp":{"seconds":1,"microseconds":0}}`,
			`{"event":"SHUTDOWN","data":{"guest":true},"timestamp":{"seconds":2,"microseconds":0}}`,
			`{"return":{}}`,
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := qmpExecute(ctx, path, "system_powerdown", nil); err != nil {
		t.Fatalf("events should be skipped, not read as the reply: %v", err)
	}
}

// A QMP error is a structured object, not a transport failure -- so it must surface as an
// error rather than being read as an empty success.
func TestQMPSurfacesCommandError(t *testing.T) {
	path, _ := fakeQMP(t, map[string][]string{
		"system_reset": {`{"error":{"class":"GenericError","desc":"nope"}}`},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := qmpExecute(ctx, path, "system_reset", nil)
	if err == nil {
		t.Fatal("a QMP error reply must fail the call")
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Errorf("error should carry QEMU's description: %v", err)
	}
}

// A guest launched without a monitor must say so, not silently do nothing. The caller's
// fallback is Stop -- a power cut -- and that has to be a decision, never a default reached
// by a no-op returning nil.
func TestShutdownWithoutMonitorFails(t *testing.T) {
	g := &Guest{unit: "briard-guest.service"}
	if err := g.Shutdown(context.Background(), time.Second); err == nil {
		t.Fatal("Shutdown without a QMP socket must fail")
	}
}

// QMP is unrestricted control of the VM and QEMU creates the socket 0755, so the directory
// is the containment. Launch applies it before starting qemu; here we assert the primitive,
// including that it tightens an existing loose directory rather than trusting it.
func TestSecureQMPDirIsOwnerOnly(t *testing.T) {
	dir := filepath.Join(testsock.Dir(t), "run")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := secureQMPDir(filepath.Join(dir, "qmp.sock")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 { // no Unix modes on Windows: the prefix's ACL contains it there
		t.Errorf("QMP dir mode = %o, want 700 (anyone who can connect owns the VM)", fi.Mode().Perm())
	}
	// No socket configured is not an error -- most launches want no monitor at all.
	if err := secureQMPDir(""); err != nil {
		t.Errorf("empty QMP socket should be a no-op: %v", err)
	}
}

// fakeVM serves QMP the way QEMU does but over many connections, because ShutdownVM dials
// repeatedly (a reachability probe, the command, then one probe per poll). It also models the
// part that matters: when told to power down, the VM eventually goes away -- listener closed and
// socket unlinked, exactly as QEMU does at exit. dies=false leaves it running forever, which is
// the guest that ignores the ACPI button.
func fakeVM(t *testing.T, dies bool, linger time.Duration) (path string, powered func() bool) {
	t.Helper()
	path = filepath.Join(testsock.Dir(t), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	asked := false
	closeOnce := sync.OnceFunc(func() { l.Close(); os.Remove(path) })
	t.Cleanup(closeOnce)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = c.Write([]byte(`{"QMP":{"version":{"qemu":{"major":10}},"capabilities":[]}}` + "\n"))
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					var req struct {
						Execute string `json:"execute"`
					}
					if json.Unmarshal(sc.Bytes(), &req) != nil {
						return
					}
					_, _ = c.Write([]byte(`{"return":{}}` + "\n"))
					if req.Execute != "system_powerdown" {
						continue
					}
					mu.Lock()
					asked = true
					mu.Unlock()
					if dies {
						time.AfterFunc(linger, closeOnce) // the guest takes a moment to flush
					}
				}
			}()
		}
	}()
	return path, func() bool { mu.Lock(); defer mu.Unlock(); return asked }
}

// The happy path, and the one that would be vacuous if it judged the VM by its systemd unit:
// ShutdownVM must press the power button and wait for QEMU to actually be gone. The linger is
// what makes the wait non-trivial -- a version that returned as soon as the command was accepted
// would pass an "asked?" check while the guest was still writing.
func TestShutdownVMWaitsForTheVMToGo(t *testing.T) {
	path, powered := fakeVM(t, true, 250*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	if err := ShutdownVM(ctx, path, 5*time.Second); err != nil {
		t.Fatalf("ShutdownVM: %v", err)
	}
	if !powered() {
		t.Error("returned success without ever sending system_powerdown")
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Errorf("returned after %s, before the VM was gone (it lingered 250ms)", elapsed)
	}
	if qmpReachable(ctx, path) {
		t.Error("ShutdownVM returned nil while the monitor was still reachable")
	}
}

// A guest that ignores the power button is a real outcome and must be reported, not waited out
// silently -- the caller (systemd's ExecStop) has a harder measure to fall back on.
func TestShutdownVMReportsAGuestThatIgnoresIt(t *testing.T) {
	path, powered := fakeVM(t, false, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := ShutdownVM(ctx, path, 300*time.Millisecond)
	if err == nil {
		t.Fatal("ShutdownVM returned nil for a VM that never went away")
	}
	if !powered() {
		t.Error("gave up without ever sending system_powerdown")
	}
	if !strings.Contains(err.Error(), "still running") {
		t.Errorf("error = %q, want it to name the VM as still running", err)
	}
}

// Nothing there to power down is the request satisfied, not a failure. This is the commonest
// ExecStop by far: Stop() SIGKILLs QEMU first, so the stop that follows finds an empty socket --
// and an error there would make systemd report the guest unit as failed on every self-fence.
func TestShutdownVMOnAnAbsentVMIsSuccess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ShutdownVM(ctx, filepath.Join(testsock.Dir(t), "gone.sock"), time.Second); err != nil {
		t.Errorf("absent VM: %v, want nil", err)
	}
}

// A QEMU that accepts the connection and then says nothing must not hold the caller for its whole
// budget. This is the frozen-QEMU case (SIGSTOP: the socket is still in the listen backlog, so the
// connect succeeds and the greeting never comes), which both recovery paths meet: the recovery
// ladder's ACPI attempt and the rollback leg's each budget minutes for stop-plus-relaunch and
// would otherwise spend all of it inside the greeting Decode before falling back to a forced stop.
// The fixture is a listener that accepts and holds the connection without a greeting. The
// assertion is the elapsed time, not the error: the call fails either way, but without the
// setup/command deadline split it would fail after the context's minutes, not after qmpTimeout.
func TestDialQMPDoesNotWaitOutALongCallerDeadlineForTheGreeting(t *testing.T) {
	// testsock.Dir, not t.TempDir: this test's name is long enough that a CI runner's TMPDIR
	// plus the test-name-derived directory clears sun_path's 108 bytes, and the kernel reports
	// the overflow as a bare "bind: invalid argument": green locally, red on CI.
	path := filepath.Join(testsock.Dir(t), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		accepted <- c // hold it open, silent -- never write the greeting
	}()

	// A budget far longer than qmpTimeout, like the recovery ladder's and the rollback leg's.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	done := make(chan error, 1)
	start := time.Now()
	go func() { _, e := dialQMP(ctx, path); done <- e }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("dialQMP succeeded against a listener that never sent a greeting")
		}
		if elapsed := time.Since(start); elapsed > 3*qmpTimeout {
			t.Errorf("dialQMP took %v to give up; want ~%v -- the caller's deadline is being "+
				"used for the handshake again, which is the frozen-QEMU hang", elapsed, qmpTimeout)
		}
	case <-time.After(3 * qmpTimeout):
		t.Fatalf("dialQMP still blocked after %v on a silent QEMU: it is waiting out the "+
			"caller's 30m deadline, so a wedged guest hangs the recovery ladder", 3*qmpTimeout)
	}
	if c := <-accepted; c != nil {
		c.Close()
	}
}

// The console socket lives beside the monitor, derived from it and never configured on its own.
// Launch makes the QMP directory 0700 root, so a socket there inherits that containment; the same
// socket somewhere world-reachable would be an open door onto an autologin root shell. This
// asserts exactly one input and that nothing can pull the two apart, the property `briard debug
// shell` keeps by taking no -qmp flag.
func TestDebugConsolePathIsBesideTheMonitor(t *testing.T) {
	for _, tc := range []struct{ qmp, want string }{
		{"/run/briard/qmp/guest.sock", "/run/briard/qmp/" + DebugConsoleName},
		{"/run/elsewhere/qmp/guest.sock", "/run/elsewhere/qmp/" + DebugConsoleName},
		{"/tmp/t/mon.sock", "/tmp/t/" + DebugConsoleName},
	} {
		if got := DebugConsolePath(tc.qmp); got != filepath.FromSlash(tc.want) {
			t.Errorf("DebugConsolePath(%q) = %q, want %q", tc.qmp, got, tc.want)
		}
	}
	// The directory is the monitor's, always -- stated as its own claim because that, not the
	// filename, is what the 0700 mode is attached to.
	const qmp = "/run/briard/qmp/guest.sock"
	if got, want := filepath.Dir(DebugConsolePath(qmp)), filepath.Dir(qmp); got != want {
		t.Errorf("console directory = %q, want the monitor's %q", got, want)
	}
}

// Growth is two commands on one connection, in order: the backend, then the DIMM that plugs it
// in -- after asking QEMU which ids it already holds.
func TestAddMemoryPlugsABackendThenADimm(t *testing.T) {
	path, got := fakeQMP(t, map[string][]string{
		"query-memdev": {`{"return":[{"id":"pc.ram","size":1073741824}]}`},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := (&Guest{QMPSock: path}).AddMemory(ctx, false); err != nil {
		t.Fatal(err)
	}
	want := "qmp_capabilities query-memdev object-add device_add"
	if s := strings.Join(*got, " "); s != want {
		t.Errorf("commands = %q, want %q", s, want)
	}
}

// A DIMM QEMU refuses (no slots left, a launch without room to grow) must not strand its backend:
// the backend is deleted, and the refusal is returned rather than swallowed.
func TestAddMemoryRollsBackTheBackendWhenTheDimmIsRefused(t *testing.T) {
	path, got := fakeQMP(t, map[string][]string{
		"query-memdev": {`{"return":[]}`},
		"device_add":   {`{"error":{"class":"GenericError","desc":"no slot found"}}`},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := (&Guest{QMPSock: path}).AddMemory(ctx, false)
	if err == nil || !strings.Contains(err.Error(), "no slot found") {
		t.Fatalf("err = %v, want QEMU's refusal", err)
	}
	want := "qmp_capabilities query-memdev object-add device_add object-del"
	if s := strings.Join(*got, " "); s != want {
		t.Errorf("commands = %q, want %q", s, want)
	}
}

// The id is the smallest one QEMU does not already hold -- including a backend left behind by a
// failed rollback -- and never collides with QEMU's own boot RAM.
func TestNextMemoryIDSkipsWhatTheVMAlreadyHolds(t *testing.T) {
	for _, c := range []struct {
		reply string
		want  int
	}{
		{`[]`, 0},
		{`[{"id":"pc.ram"}]`, 0},
		{`[{"id":"pc.ram"},{"id":"briard-mem0"},{"id":"briard-mem1"}]`, 2},
		{`[{"id":"briard-mem1"}]`, 0}, // a hole is reused
	} {
		n, err := nextMemoryID(json.RawMessage(c.reply))
		if err != nil || n != c.want {
			t.Errorf("nextMemoryID(%s) = %d, %v; want %d", c.reply, n, err, c.want)
		}
	}
	if _, err := nextMemoryID(json.RawMessage(`{"not":"a list"}`)); err == nil {
		t.Error("a reply that is not a list must be an error, not id 0")
	}
}

// The size is the boot memory plus what was plugged since, in MB; a reply without a boot size is
// an error, never a size of zero.
func TestMemoryMBSumsBootAndPlugged(t *testing.T) {
	path, _ := fakeQMP(t, map[string][]string{
		"query-memory-size-summary": {`{"return":{"base-memory":1073741824,"plugged-memory":536870912}}`},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got, err := (&Guest{QMPSock: path}).MemoryMB(ctx); err != nil || got != 1536 {
		t.Errorf("MemoryMB = %d, %v; want 1536", got, err)
	}
	path, _ = fakeQMP(t, map[string][]string{"query-memory-size-summary": {`{"return":{}}`}})
	if _, err := (&Guest{QMPSock: path}).MemoryMB(ctx); err == nil {
		t.Error("a reply with no boot memory must be an error")
	}
}

// set_link must name the netdev, not the NIC: only a set on the backend reaches the tap-win32
// link hook, while a set on the NIC changes the guest's view alone. And the netdev it names is
// the one the launch gives the system tap.
func TestSetSystemLinkSetsTheSystemNetdev(t *testing.T) {
	args := qemuArgs(QEMUSpec{SystemTap: "tap0"})
	if !strings.Contains(strings.Join(args, " "), "-netdev tap,id="+systemNetdev+",") {
		t.Fatalf("the launch does not give the system tap the netdev id %q: %v", systemNetdev, args)
	}
	for _, up := range []bool{false, true} {
		path := filepath.Join(testsock.Dir(t), "qmp.sock")
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		type setLink struct {
			Execute   string `json:"execute"`
			Arguments struct {
				Name string `json:"name"`
				Up   *bool  `json:"up"`
			} `json:"arguments"`
		}
		got := make(chan setLink, 1)
		go func() {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = c.Write([]byte(`{"QMP":{"version":{"qemu":{"major":11}},"capabilities":[]}}` + "\n"))
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				var req setLink
				_ = json.Unmarshal(sc.Bytes(), &req)
				if req.Execute == "set_link" {
					got <- req
				}
				_, _ = c.Write([]byte(`{"return":{}}` + "\n"))
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = (&Guest{QMPSock: path}).SetSystemLink(ctx, up)
		cancel()
		l.Close()
		if err != nil {
			t.Fatalf("SetSystemLink(%v): %v", up, err)
		}
		select {
		case req := <-got:
			if req.Arguments.Name != systemNetdev || req.Arguments.Up == nil || *req.Arguments.Up != up {
				t.Errorf("SetSystemLink(%v) sent %+v, want name=%q up=%v", up, req.Arguments, systemNetdev, up)
			}
		default:
			t.Errorf("SetSystemLink(%v) sent no set_link", up)
		}
	}
	if err := (&Guest{}).SetSystemLink(context.Background(), true); err == nil {
		t.Error("a guest launched without a monitor must be an error, not a silent no-op")
	}
}

// announce-self requires its four timings -- qemu refuses the command without them -- so the call
// must state every one; and a guest without a monitor is an error, as for set_link.
func TestAnnounceSelfStatesItsTimings(t *testing.T) {
	path := filepath.Join(testsock.Dir(t), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	type announce struct {
		Execute   string         `json:"execute"`
		Arguments map[string]any `json:"arguments"`
	}
	got := make(chan announce, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte(`{"QMP":{"version":{"qemu":{"major":11}},"capabilities":[]}}` + "\n"))
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			var req announce
			_ = json.Unmarshal(sc.Bytes(), &req)
			if req.Execute == "announce-self" {
				got <- req
			}
			_, _ = c.Write([]byte(`{"return":{}}` + "\n"))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := (&Guest{QMPSock: path}).AnnounceSelf(ctx); err != nil {
		t.Fatalf("AnnounceSelf: %v", err)
	}
	select {
	case req := <-got:
		for _, k := range []string{"initial", "max", "rounds", "step"} {
			if v, ok := req.Arguments[k].(float64); !ok || v <= 0 {
				t.Errorf("announce-self sent %s=%v, want a positive number: %+v", k, req.Arguments[k], req.Arguments)
			}
		}
	default:
		t.Error("AnnounceSelf sent no announce-self")
	}
	if err := (&Guest{}).AnnounceSelf(context.Background()); err == nil {
		t.Error("a guest launched without a monitor must be an error, not a silent no-op")
	}
}

// The replies below are QEMU 10.2's own, for a VM that booted with 1 GB and holds three DIMMs.
const (
	memSummary = `{"base-memory":1073741824,"plugged-memory":1610612736}`
	memDevices = `[
		{"type":"dimm","data":{"memdev":"/objects/briard-mem2","hotplugged":true,"addr":5368709120,"hotpluggable":true,"size":536870912,"slot":2,"node":0,"id":"briard-movable-dimm2"}},
		{"type":"dimm","data":{"memdev":"/objects/briard-mem0","hotplugged":true,"addr":4294967296,"hotpluggable":true,"size":536870912,"slot":0,"node":0,"id":"briard-dimm0"}},
		{"type":"dimm","data":{"memdev":"/objects/briard-mem1","hotplugged":true,"addr":4831838208,"hotpluggable":true,"size":536870912,"slot":1,"node":0,"id":"briard-movable-dimm1"}}]`
	memOSPM = `[
		{"device":"briard-dimm0","source":3,"status":130,"slot":"0","slot-type":"DIMM"},
		{"device":"briard-movable-dimm1","source":1,"status":0,"slot":"1","slot-type":"DIMM"},
		{"device":"briard-movable-dimm2","source":3,"status":132,"slot":"2","slot-type":"DIMM"},
		{"source":3,"status":0,"slot":"3","slot-type":"DIMM"}]`
	memBackends = `[
		{"id":"briard-mem0","size":536870912},{"id":"pc.ram","size":1073741824},{"id":"briard-mem1","size":536870912},
		{"id":"briard-mem2","size":536870912},{"id":"briard-mem3","size":536870912}]`
)

// The VM's own account of its memory: the DIMMs oldest first whatever order QEMU lists them in,
// the zone each was plugged for read off its id, what the guest last said to a removal, and the
// one backend no DIMM uses -- never the boot RAM, which is a backend too.
func TestParseMemoryReadsZonesAnswersAndSpareBackends(t *testing.T) {
	m, spare, err := parseMemory(json.RawMessage(memSummary), json.RawMessage(memDevices), json.RawMessage(memOSPM), json.RawMessage(memBackends))
	if err != nil {
		t.Fatal(err)
	}
	want := []DIMM{
		{ID: "briard-dimm0", MB: 512, Refused: true},
		{ID: "briard-movable-dimm1", MB: 512, Movable: true},
		{ID: "briard-movable-dimm2", MB: 512, Movable: true, Leaving: true},
	}
	if m.BaseMB != 1024 || m.MB() != 2560 || len(m.DIMMs) != len(want) {
		t.Fatalf("memory = %+v, want 1024 MB and three DIMMs", m)
	}
	for i, d := range m.DIMMs {
		if d != want[i] {
			t.Errorf("DIMM %d = %+v, want %+v", i, d, want[i])
		}
	}
	if len(spare) != 1 || spare["briard-mem3"] != 512 {
		t.Errorf("spare = %v, want briard-mem3 alone", spare)
	}
	// What AddMemory names movable is what this reads back as movable.
	for _, movable := range []bool{false, true} {
		devs := `[{"type":"dimm","data":{"memdev":"/objects/briard-mem7","addr":1,"size":536870912,"id":"` + dimmID(7, movable) + `"}}]`
		m, _, err := parseMemory(json.RawMessage(memSummary), json.RawMessage(devs), json.RawMessage(`[]`), json.RawMessage(`[]`))
		if err != nil || len(m.DIMMs) != 1 || m.DIMMs[0].Movable != movable {
			t.Errorf("a DIMM plugged movable=%v reads back as %+v, %v", movable, m.DIMMs, err)
		}
	}
	if _, _, err := parseMemory(json.RawMessage(`{}`), json.RawMessage(`[]`), json.RawMessage(`[]`), json.RawMessage(`[]`)); err == nil {
		t.Error("a reply with no boot memory must be an error")
	}
}

// Reading the memory deletes the backend of a DIMM that has left, on the same connection, and
// says how much the host got back; with nothing spare it deletes nothing.
func TestMemoryFreesTheBackendOfADimmThatLeft(t *testing.T) {
	replies := map[string][]string{
		"query-memory-size-summary": {`{"return":` + memSummary + `}`},
		"query-memory-devices":      {`{"return":` + memDevices + `}`},
		"query-acpi-ospm-status":    {`{"return":` + memOSPM + `}`},
		"query-memdev":              {`{"return":` + memBackends + `}`},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path, got := fakeQMP(t, replies)
	m, err := (&Guest{QMPSock: path}).Memory(ctx)
	if err != nil || m.FreedMB != 512 {
		t.Fatalf("Memory = %+v, %v; want 512 MB freed", m, err)
	}
	want := "qmp_capabilities query-memory-size-summary query-memory-devices query-acpi-ospm-status query-memdev object-del"
	if s := strings.Join(*got, " "); s != want {
		t.Errorf("commands = %q, want %q", s, want)
	}
	replies["query-memdev"] = []string{`{"return":[{"id":"briard-mem0","size":1},{"id":"briard-mem1","size":1},{"id":"briard-mem2","size":1}]}`}
	path, got = fakeQMP(t, replies)
	if m, err := (&Guest{QMPSock: path}).Memory(ctx); err != nil || m.FreedMB != 0 || strings.Contains(strings.Join(*got, " "), "object-del") {
		t.Errorf("with every backend in use: %+v, %v, commands %v; want nothing deleted", m, err, *got)
	}
}

// A removal is one command, and QEMU's refusal of it (no such DIMM) is returned.
func TestRemoveMemoryAsksAndReturns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path, got := fakeQMP(t, nil)
	if err := (&Guest{QMPSock: path}).RemoveMemory(ctx, "briard-movable-dimm1"); err != nil {
		t.Fatal(err)
	}
	if s := strings.Join(*got, " "); s != "qmp_capabilities device_del" {
		t.Errorf("commands = %q, want the handshake and device_del", s)
	}
	path, _ = fakeQMP(t, map[string][]string{"device_del": {`{"error":{"class":"DeviceNotFound","desc":"Device 'x' not found"}}`}})
	if err := (&Guest{QMPSock: path}).RemoveMemory(ctx, "x"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want QEMU's refusal", err)
	}
}
