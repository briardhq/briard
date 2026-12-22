package platform

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// The property the Windows backend exists for, against the real kernel: a unit started by one
// process is still found by name once that process holds no handle to it -- the agent restart.
// Without the unit's own process holding a handle, the job's name dies with the launcher's
// handle while the job and its process live on: the regression this catches.
// Runs on a Windows host: the cross-compiled test binary, as an administrator.
func TestUnitIsFoundByNameAfterTheLauncherLetsGo(t *testing.T) {
	ctx := context.Background()
	unit := "briard-test-" + strconv.Itoa(os.Getpid()) + ".service"
	log := filepath.Join(t.TempDir(), "unit.log")
	ping := filepath.Join(os.Getenv("SystemRoot"), "System32", "PING.EXE")
	args := []string{"--unit=" + unit, "-p", "StandardOutput=append:" + log, "--", ping, "-n", "60", "127.0.0.1"}
	if _, err := startTransient(ctx, args); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unitKill(unit) })

	if !unitIsActive(ctx, unit) {
		t.Fatal("the unit is not found by name after its launcher closed every handle it held")
	}
	if s, err := unitShow(unit, "LoadState"); err != nil || s != "loaded" {
		t.Errorf("LoadState = %q, %v; want loaded", s, err)
	}
	if _, err := startTransient(ctx, args); err == nil {
		t.Error("a second start of a running unit was accepted")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(log)
		if strings.Contains(string(b), "127.0.0.1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the unit's output never reached its log; log holds %q", b)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Who may end it, read off the kernel's object: the installer kills as an administrator what the
	// agent started as SYSTEM, and what SYSTEM makes an administrator may only look at, unless both
	// its rights and its label say otherwise. Read, not tried: this test's account made the job, so
	// its own kill passes either way.
	h, err := openJob(unit, windows.READ_CONTROL)
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	windows.CloseHandle(h)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sd.String(), "D:P(A;;0x1f003f;;;SY)(A;;0x1f003f;;;BA)S:AI(ML;;NW;;;HI)"; got != want {
		t.Errorf("the job's security = %s, want %s (all access to SYSTEM and an elevated administrator)", got, want)
	}
	if _, err := unitStop(unit); err != nil {
		t.Fatal(err)
	}
	if unitIsActive(ctx, unit) {
		t.Error("the unit is still active after unitStop")
	}
	// The name goes with the last handle, i.e. once the dead process's handle table is torn down --
	// a moment after its process count reads 0. waitUnitFree polls for exactly this.
	deadline = time.Now().Add(5 * time.Second)
	for {
		s, err := unitShow(unit, "LoadState")
		if err == nil && s == "not-found" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("5s after the stop LoadState = %q, %v; want not-found (the name goes with the unit)", s, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Down and staying down is Stopped by a clean exit. A non-zero exit -- the agent's own error, a
// process ended outright -- is a failure the recovery restarts 5 s later, and a service on its way
// up or down is neither. A service never started since its install is down too: nothing restarts it.
func TestOnlyACleanlyStoppedServiceIsStopped(t *testing.T) {
	for _, c := range []struct {
		st   svc.Status
		want bool
	}{
		{svc.Status{State: svc.Stopped}, true},
		{svc.Status{State: svc.Stopped, Win32ExitCode: 1077}, true}, // ERROR_SERVICE_NEVER_STARTED: installed, not yet run
		{svc.Status{State: svc.Stopped, Win32ExitCode: 1}, false},
		{svc.Status{State: svc.Stopped, Win32ExitCode: 1067}, false}, // ERROR_PROCESS_ABORTED
		{svc.Status{State: svc.Stopped, Win32ExitCode: 1066, ServiceSpecificExitCode: 3}, false},
		{svc.Status{State: svc.StopPending}, false},
		{svc.Status{State: svc.Running}, false},
		{svc.Status{State: svc.StartPending}, false},
	} {
		if got := stoppedStatus(c.st); got != c.want {
			t.Errorf("stoppedStatus(%+v) = %v, want %v", c.st, got, c.want)
		}
	}
}
