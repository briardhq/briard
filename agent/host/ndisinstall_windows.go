package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"

	"briard.io/agent/nic"
	"briard.io/agent/platform"
)

// What a machine with no bridge of briard's is given, and what its uninstall takes back: WinpkFilter's
// driver (Windows Packet Filter, by NT Kernel), by its own installer, and briard-ndis beside the agent,
// which carries the guest's frames over it. The driver is its author's signed package, byte for byte, a
// file of the verified release like the rest; the license it comes under is laid down beside it.

const (
	ndisExe       = "briard-ndis.exe"
	driverMSI     = "winpkfilter.msi"
	driverLicense = "WinpkFilter-EULA.txt"
	driverProduct = "Windows Packet Filter x64" // the package's name in Installed apps
)

// driverMarker is the record that briard brought the driver: an uninstall takes the driver away on
// this alone, so one that another program installed is never touched.
const driverMarker = "winpkfilter-installed"

// driverBound bounds one run of the driver's installer, either way: seconds, as measured, and the
// first on a machine 20.
const driverBound = 5 * time.Minute

var ndisConfig = mgr.Config{
	StartType:   mgr.StartAutomatic,
	DisplayName: "Briard network",
	Description: "Connects Briard's virtual machine to this computer's network",
}

// connectGuest is the install's network half on a machine with no bridge of briard's: the driver,
// then the program that uses it, and last whether the guest can run before Windows restarts.
func (r installRoots) connectGuest(ctx context.Context, hostSrc string, say func(string, ...any)) error {
	sel := nic.Select(os.Getenv("BRIARD_NIC"), "")
	if sel.Dev == "" {
		return fmt.Errorf("no network adapter to connect Briard to: %s", sel.Fix())
	}
	agentDir := filepath.Join(r.prefix, "agent")
	for _, f := range []string{ndisExe, driverLicense} {
		if err := installFile(filepath.Join(hostSrc, f), filepath.Join(agentDir, f), 0o755); err != nil {
			return fmt.Errorf("staging dir %s has no usable %s: %w", hostSrc, f, err)
		}
	}
	if err := r.installDriver(ctx, filepath.Join(hostSrc, driverMSI), sel.Dev, say); err != nil {
		return err
	}
	if err := registerService(nic.NdisName, filepath.Join(agentDir, ndisExe), r.prefix, ndisConfig, 0, "", say); err != nil {
		return err
	}
	return r.tryVM(ctx, say)
}

// installDriver installs WinpkFilter's driver unless the machine has it, whoever brought it: one that
// is there is used as it is, and the report card refused a machine where a program has it on this card.
//
// The record is written before the installer runs, by the branch that found no driver: a run cut in
// the middle may have installed it, and it is briard's all the same. An installer that fails takes
// its own work back, and the record goes with it.
func (r installRoots) installDriver(ctx context.Context, msi, dev string, say func(string, ...any)) error {
	there, err := nic.NdisDriverInstalled()
	if err != nil {
		return err
	}
	if there {
		say("the WinpkFilter network driver is installed")
		return nil
	}
	marker := filepath.Join(r.state, driverMarker)
	if err := os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)), 0o600); err != nil {
		return err
	}
	say("installing the WinpkFilter network driver (the network drops for a moment)")
	if err := msiexec(ctx, "/i", msi); err != nil {
		return errors.Join(fmt.Errorf("installing the WinpkFilter driver: %w", err), os.Remove(marker))
	}
	if there, err := nic.NdisDriverInstalled(); err != nil || !there {
		return fmt.Errorf("the WinpkFilter driver's installer finished, and the driver is not there (%v)", err)
	}
	// Every connection of this PC was cut. What follows, and who runs it, finds the network back.
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(500 * time.Millisecond) {
		if fp := nic.Read(ctx, dev); fp.HostCIDR != "" && fp.GatewayMAC != "" {
			break
		}
	}
	return nil
}

// msiexec runs Windows Installer on a package, showing nothing, and never lets it restart Windows.
func msiexec(ctx context.Context, verb, pkg string) error {
	ctx, cancel := context.WithTimeout(ctx, driverBound)
	defer cancel()
	c := exec.CommandContext(ctx, filepath.Join(os.Getenv("SystemRoot"), `System32\msiexec.exe`))
	// Written by hand: msiexec reads its own command line, and a path quoted as a whole argument is not
	// what it expects.
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: fmt.Sprintf(`msiexec.exe %s "%s" /qn /norestart`, verb, pkg)}
	err := c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		switch code := windows.Errno(ee.ExitCode()); code {
		case windows.ERROR_SUCCESS_REBOOT_REQUIRED:
			log.Printf("install: Windows Installer asks for a restart after %s %s", verb, pkg)
			return nil
		default:
			return fmt.Errorf("Windows Installer ended with %d (%v)", ee.ExitCode(), code)
		}
	}
	return err
}

// tryVM asks whether this machine can run the guest before Windows restarts, by running a scratch
// machine with Windows' hypervisor and nothing to fall back on. It can where the hypervisor runs
// already, for Windows' own protection (memory integrity, on by default on most new machines); where it
// does not, the restart that starts it is owed, and recorded (restart.go).
func (r installRoots) tryVM(ctx context.Context, say func(string, ...any)) error {
	say("trying the virtual machine")
	cfg := ConfigFromEnv()
	err := platform.SmokeTest(ctx, filepath.Join(r.prefix, "agent", "qemu"), "whpx", cfg.CPUModel, func(f string, a ...any) { log.Printf("install: "+f, a...) })
	path := filepath.Join(r.state, bridgeRecord)
	if err == nil {
		say("the virtual machine runs; no restart is needed")
		return noRestartOwed(path)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	log.Printf("install: the virtual machine does not run yet: %v", err)
	if on, _, _ := procIsProcessorFeaturePresent.Call(pfVirtFirmwareEnabled); on == 0 {
		say("note: this computer's virtualization (VT-x / AMD-V) is off in its firmware settings, and a restart alone does not turn it on")
	}
	up, _ := kernelUp()
	return keepBuiltBridge(path, nic.Offload{}, time.Now(), up, false)
}

// pfVirtFirmwareEnabled asks Windows whether the firmware leaves virtualization on. It reads so only
// while no hypervisor runs, which is the one case it is asked in.
const pfVirtFirmwareEnabled = 21

var procIsProcessorFeaturePresent = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessorFeaturePresent")

// stopNdis stops briard-ndis and sees its process gone, which is what lets go of the driver. No such
// service is nothing to do.
func stopNdis(ctx context.Context, logf func(string, ...any)) error {
	pid, err := platform.ServicePID(nic.NdisName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil
	}
	if err != nil {
		return err
	}
	var process windows.Handle
	if pid != 0 {
		if process, err = windows.OpenProcess(windows.SYNCHRONIZE, false, pid); err == nil {
			defer windows.CloseHandle(process)
		}
	}
	if err := platform.StopService(ctx, nic.NdisName, 0, logf); err != nil {
		return err
	}
	if process == 0 {
		return nil
	}
	if s, err := windows.WaitForSingleObject(process, 30_000); err != nil || s != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("%s stopped, and its process %d is still there", nic.NdisName, pid)
	}
	return nil
}

// removeDriver takes WinpkFilter's driver off the machine, on briard's own record that it brought it.
// briard-ndis is gone by now (stopNdis): with a program still holding it the driver stays half
// stopped, while its installer says that it succeeded, and the next install of it fails.
func (cfg Config) removeDriver(ctx context.Context, logf func(string, ...any)) error {
	marker := filepath.Join(cfg.stateDir(), driverMarker)
	if _, err := os.Stat(marker); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("reading %s: %w -- the WinpkFilter driver was kept", marker, err)
	}
	product, err := installedProduct(driverProduct)
	if err != nil {
		return err
	}
	if product != "" {
		if err := msiexec(ctx, "/x", product); err != nil {
			return fmt.Errorf("removing the WinpkFilter driver: %w", err)
		}
		if there, err := nic.NdisDriverInstalled(); err != nil || there {
			return fmt.Errorf("the WinpkFilter driver was removed, and Windows still has it (%v): restart Windows before installing Briard again", err)
		}
		// Its installer leaves the package in Windows' driver store. Found by the INF's name, never by its maker,
		// who may have made another driver on this PC.
		if err := deletePackages(ctx, `(Split-Path $_.OriginalFileName -Leaf) -eq 'ndisrd_lwf.inf'`); err != nil {
			return err
		}
		// And its file. Nothing uses it with the driver gone, so one that will not go fails no uninstall.
		file := filepath.Join(os.Getenv("SystemRoot"), "System32", "drivers", "ndisrd.sys")
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logf("left the driver's file behind: %v", err)
		}
		logf("removed the WinpkFilter driver briard installed")
	}
	return os.Remove(marker)
}

// installedProduct is the code of the package Installed apps lists under name; "" when it lists none.
func installedProduct(name string) (string, error) {
	const list = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, list, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return "", fmt.Errorf("the list of installed apps: %w", err)
	}
	defer k.Close()
	keys, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return "", fmt.Errorf("the list of installed apps: %w", err)
	}
	for _, code := range keys {
		if !strings.HasPrefix(code, "{") {
			continue
		}
		p, err := registry.OpenKey(registry.LOCAL_MACHINE, list+`\`+code, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		have, _, _ := p.GetStringValue("DisplayName")
		p.Close()
		if have == name {
			return code, nil
		}
	}
	return "", nil
}
