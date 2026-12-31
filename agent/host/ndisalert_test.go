package host

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/agent/nic"
	"briard.io/agent/reportcard"
	"briard.io/shared/api"
	"briard.io/shared/notify"
)

// Each crash is told once, whatever the agent does in between; the second says the driver is off;
// turning it on ends that, and it takes two more to turn it off again.
func TestCrashesAreToldOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alerts.json")
	at := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	now := at
	var c nic.NdisCrashes
	var retry time.Time
	look := func() []notify.Record {
		s := newAlertStore(path, nil, quiet) // an agent that has just started
		s.now = func() time.Time { return now }
		for range 2 {
			tellCrashes(context.Background(), s, "n1", c, c.StoodDown(retry), quiet)
		}
		recs, _ := s.snapshot()
		return recs
	}
	crash := func(dump string) {
		c.Crashes = append(c.Crashes, nic.NdisCrash{At: now, Dump: dump, Code: 0xd1, Offset: 0x1234, Driver: "3.6.2.1"})
		now = now.Add(time.Minute)
	}
	check := func(when string, recs []notify.Record, n int, kind notify.Kind, says ...string) {
		t.Helper()
		if len(recs) != n {
			t.Fatalf("%s: %d records, want %d: %+v", when, len(recs), n, recs)
		}
		if n == 0 {
			return
		}
		a := recs[n-1].Alert
		if a.Kind != kind {
			t.Errorf("%s: %+v", when, a)
		}
		for _, w := range says {
			if !strings.Contains(a.Title+" "+a.Body, w) {
				t.Errorf("%s: %q is not in %q", when, w, a.Body)
			}
		}
	}
	check("no crash", look(), 0, "")
	crash("1.dmp")
	check("the first", look(), 1, notify.Event, "1.dmp", "0xd1 at +0x1234", "WinpkFilter 3.6.2.1", "turns it off")
	now = now.Add(time.Hour)
	crash("2.dmp")
	recs := look()
	check("the second", recs, 2, notify.Open, "2.dmp", "the network driver is turned off", "icon beside the clock")
	if !reportable(recs[0].Alert) || !reportable(recs[1].Alert) {
		t.Error("a crash cannot be reported")
	}
	now = now.Add(time.Hour)
	retry = now
	check("turned on", look(), 3, notify.Resolved)
	now = now.Add(time.Hour)
	crash("3.dmp")
	check("the third", look(), 4, notify.Event, "3.dmp")
	now = now.Add(time.Hour)
	// Two before the agent looks: both are told, and that the driver is off is the last word.
	crash("4.dmp")
	crash("5.dmp")
	recs = look()
	check("the fifth", recs, 6, notify.Open, "5.dmp")
	if recs[4].Kind != notify.Event || !strings.Contains(recs[4].Body, "4.dmp") {
		t.Errorf("the fourth: %+v", recs[4])
	}
}

// A press writes Retry and nothing else, and the driver is then on.
func TestRetryDriver(t *testing.T) {
	dir := t.TempDir()
	spec := filepath.Join(dir, nic.NdisSpecFile)
	put := func(name string, v any) {
		b, _ := json.Marshal(v)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	off := func() bool {
		t.Helper()
		_, off, err := driverState(dir)
		if err != nil {
			t.Fatal(err)
		}
		return off
	}
	if off() {
		t.Error("off, with nothing written")
	}
	at := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	put(nic.NdisSpecFile, nic.NdisSpec{Card: "{c}", SharedMAC: true, SystemLink: nic.NdisLink{MAC: "02:00:00:00:00:01"}})
	put(nic.NdisCrashFile, nic.NdisCrashes{Crashes: []nic.NdisCrash{{At: at}, {At: at.Add(time.Hour)}}})
	if !off() {
		t.Fatal("two crashes leave the driver on")
	}
	if err := retryDriver(spec, at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if off() {
		t.Error("still off after the press")
	}
	var s nic.NdisSpec
	b, _ := os.ReadFile(spec)
	if err := json.Unmarshal(b, &s); err != nil || s.Card != "{c}" || !s.SharedMAC || s.SystemLink.MAC != "02:00:00:00:00:01" {
		t.Errorf("the press changed more: %s (%v)", b, err)
	}
	put(nic.NdisCrashFile, "damaged")
	if _, _, err := driverState(dir); err == nil {
		t.Error("a damaged file reads as no crash")
	}
}

// Turning the driver on is for the person at the machine: not the cloud's, nor the guest's to ask,
// and refused where nothing is off.
func TestDriverRetryIsAPress(t *testing.T) {
	d := api.Directive{ID: "x", Kind: api.DirectiveDriverRetry}
	if guestMayAsk(d) {
		t.Error("the guest may turn the driver on")
	}
	ask := func(o origin) api.DirectiveOutcome {
		return Config{}.dispatch(context.Background(), d, o, nil, nil, nil, nil, nil, nil, quiet)
	}
	if o := ask(originCloud); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "local admin socket") {
		t.Errorf("the cloud: %+v", o)
	}
	if o := ask(originLocal); o.State != api.OutcomeFailed || !strings.Contains(o.Detail, "not turned off") {
		t.Errorf("nothing is off: %+v", o)
	}
}

// Only its own word is an answer: nobody there, somebody who says nothing, and something else are not.
func TestAskNdis(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s")
	if askNdis(context.Background(), sock) == nil {
		t.Error("nobody there is an answer")
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	says := make(chan string)
	go func() {
		for s := range says {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte(s))
			c.Close()
		}
	}()
	defer close(says)
	for s, ok := range map[string]bool{nic.NdisIsAlive: true, "": false, "okay": false} {
		says <- s
		if err := askNdis(context.Background(), sock); (err == nil) != ok {
			t.Errorf("%q: %v", s, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if askNdis(ctx, sock) == nil { // connected, and never accepted
		t.Error("silence is an answer")
	}
}

// Under briard-ndis the guest's own health is fine while nothing can reach it, so doctor asks.
func TestDoctorUnderNdis(t *testing.T) {
	f := servingLone()
	f.Ndis = true
	if c := checkNamed(t, judgeDoctor(f), "network"); c.Status != reportcard.Pass {
		t.Errorf("fine: %+v", c)
	}
	f.DriverOff = true
	if c := checkNamed(t, judgeDoctor(f), "network"); c.Status != reportcard.Refuse || !strings.Contains(c.Fix, "driver-retry") {
		t.Errorf("off: %+v", c)
	}
	f.NdisErr = net.ErrClosed
	if c := checkNamed(t, judgeDoctor(f), "network"); c.Status != reportcard.Refuse || !strings.Contains(c.Detail, "does not answer") {
		t.Errorf("silent: %+v", c)
	}
}
