package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"

	"briard.io/agent/nic"
)

// logMax is the size past which a start rolls the log to `.1`. What is written between two starts is
// events and an hourly count, so nothing rolls it in between.
const logMax = 4 << 20

// stuckEvery is how often it is looked at whether the program is stuck (stuckness): 30 s of it ends it.
const stuckEvery = 5 * time.Second

// main takes Briard's directory and nothing else: what to do is in the agent's file (nic.NdisSpec).
// Started from a console it runs there, for a developer.
func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: briard-ndis <Briard's directory>")
		os.Exit(2)
	}
	r := newRelay(os.Args[1])
	if in, err := svc.IsWindowsService(); err != nil || !in {
		log.Fatal(r.run())
	}
	path := filepath.Join(os.Args[1], nic.NdisLog)
	if fi, err := os.Stat(path); err == nil && fi.Size() > logMax {
		_ = os.Rename(path, path+".1")
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		log.SetOutput(f)
	}
	if err := svc.Run(nic.NdisName, service{r}); err != nil {
		log.Fatalf("service: %v", err)
	}
}

type service struct{ r *relay }

// Execute is RUNNING at once: what is slow or missing, the driver and the agent's file included, is
// waited for while running. A stop just ends the process, which is how the driver is let go of. A run
// that returns failed, and says so to the recovery, which starts it again; so has one that is stuck.
func (s service) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	failed := make(chan error, 1)
	go func() { failed <- s.r.run() }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	stuck, tick := s.r.stuck(), time.NewTicker(stuckEvery)
	for {
		select {
		case <-tick.C:
			if err := stuck.look(); err != nil {
				log.Printf("%v; ending, to be started again", err)
				return false, 1
			}
		case err := <-failed:
			log.Print(err)
			return false, 1
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				s.r.count()
				log.Print("stopping")
				return false, 0
			}
		}
	}
}

// dumpDir is where Windows keeps its small dumps.
func dumpDir() string {
	dir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		dir = `C:\Windows`
	}
	return filepath.Join(dir, "Minidump")
}

// driverVersion is the version of the driver's file, "" when it cannot be read.
func driverVersion() string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return ""
	}
	path := filepath.Join(dir, "drivers", driverFile)
	n, err := windows.GetFileVersionInfoSize(path, nil)
	if err != nil || n == 0 {
		return ""
	}
	b := make([]byte, n)
	if windows.GetFileVersionInfo(path, 0, n, unsafe.Pointer(&b[0])) != nil {
		return ""
	}
	var v *windows.VS_FIXEDFILEINFO
	if windows.VerQueryValue(unsafe.Pointer(&b[0]), `\`, unsafe.Pointer(&v), &n) != nil {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d.%d", v.FileVersionMS>>16, v.FileVersionMS&0xffff, v.FileVersionLS>>16, v.FileVersionLS&0xffff)
}
