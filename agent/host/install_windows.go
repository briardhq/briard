package host

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"

	"briard.io/agent/nic"
	"briard.io/agent/platform"
	"briard.io/agent/selfupdate"
)

// ServiceName is the agent's name in the service manager: what the install registers and what the
// service handler runs under.
const ServiceName = "briard-agent"

// The file names the Windows arm ships under.
const (
	agentExe      = "briard-agent.exe"
	trayExe       = "briard-tray.exe"
	qemuBundleTar = "qemu-bundle-windows.tar"
)

// layDownOS is the Windows tail of the layout, most of it what a systemd unit file or the Linux
// installer does there: config.env, the tree's ACL, the agent's and the warden's services and
// their recovery, the update task, the tray and its Start menu entry, the one firewall hole,
// `briard` on PATH, the Installed apps entry -- and last the guest's way to the network
// (ndisinstall_windows.go). A node that stands on briard's bridge stays on it: only an install may
// build that (nic/bridge_windows.go says why), and it carries the guest only after a restart.
func (r installRoots) layDownOS(ctx context.Context, hostSrc string, say func(string, ...any)) error {
	agentDir := filepath.Join(r.prefix, "agent")
	exe := filepath.Join(agentDir, agentExe)
	if err := r.writeConfig(ctx, r.bundleLines(""), say); err != nil {
		return err
	}
	// The tree is SYSTEM's and the Administrators'. %ProgramData% lets Users create and read
	// beneath it, and run\ holds the admin and monitor sockets -- unrestricted control of the agent
	// and the VM. Linux says this with 0700/0600 modes; on Windows only an ACL can: the root alone
	// stops inheriting and grants the two by SID (names are localized), and everything beneath is
	// reset to inherit that. Never `/inheritance:r /T`: on a file it strips the inherited entries and
	// the (OI)(CI) grants cannot attach to a file, leaving every file with an empty ACL -- an agent
	// even SYSTEM cannot start. Root first, and the reset never names the root: a reset of the root
	// re-inherits %ProgramData%'s Users entries, and a reset that fails partway (a reinstall's walk
	// meeting an entry it cannot open) would leave the whole tree readable by Users. In this order a
	// failure leaves the tree restricted, only some files not yet inheriting.
	say("restricting %s to SYSTEM and Administrators", r.prefix)
	if err := run(ctx, "icacls", r.prefix, "/inheritance:r", "/grant:r", "*S-1-5-18:(OI)(CI)F", "*S-1-5-32-544:(OI)(CI)F", "/Q"); err != nil {
		return err
	}
	if err := run(ctx, "icacls", filepath.Join(r.prefix, "*"), "/reset", "/T", "/Q"); err != nil {
		return err
	}
	// The program is everyone's to run; the node is not. agent\ holds only release files, the bytes
	// anyone can download, and bin\ the `briard` link to the agent. Windows reads a program as its
	// caller before it starts or elevates it, so without this an unelevated `briard` gets Windows'
	// "Access is denied" rather than the agent saying what it needs, and the Installed-apps entry
	// cannot ask UAC to elevate the agent. Read and run only, inherited, so a file a release lays
	// down later is covered too. After the restriction: a failure here leaves the tree closed.
	bin := filepath.Join(r.prefix, "bin")
	say("letting Users run %s", agentExe)
	for _, d := range []string{agentDir, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
		if err := run(ctx, "icacls", d, "/grant", "*S-1-5-32-545:(OI)(CI)RX", "/Q"); err != nil {
			return err
		}
	}
	// The service before the network, knowingly: a failed bridge or driver leaves an auto-start service
	// behind, so the agent runs degraded at the next boot and says so -- a better leftover than the
	// other order's driver nobody uses -- and every step here is idempotent, so the re-run the
	// failure asks for finds its own work done.
	if err := registerService(ServiceName, exe, "run", agentConfig, preshutdownBudget, installUser(), say); err != nil {
		return err
	}
	// The warden, the agent's outside watcher (warden_windows.go): a copy of this agent in a
	// directory of its own, which an update replaces only once the agent it watches is up
	// (StartWarden). Registered after the agent, so a failure here leaves an agent that runs,
	// unwatched.
	wexe := filepath.Join(r.prefix, "warden", wardenExe)
	say("laying the warden at %s", wexe)
	if err := copyFile(exe, wexe); err != nil {
		return fmt.Errorf("laying the warden: %w", err)
	}
	if err := registerService(WardenName, wexe, "-warden", wardenConfig, 0, installUser(), say); err != nil {
		return err
	}
	// The update launcher, copied out of the verified set, and the task that runs it: the Windows
	// twin of briard-update and its timer. Frozen by necessity, as that script is -- it launches
	// the replacement of the binary, so no release can be what fixes it -- and shipped, so it is a
	// signed artifact covered by the same manifest as the binary it fetches.
	say("installing the agent's update script and its task")
	if !exists(filepath.Join(hostSrc, updateScript)) {
		return errors.New(updateScript + " is absent from staging; this release cannot be installed")
	}
	script := filepath.Join(agentDir, updateScript)
	if err := installFile(filepath.Join(hostSrc, updateScript), script, 0o644); err != nil {
		return err
	}
	if err := r.registerUpdateTask(ctx, script); err != nil {
		return fmt.Errorf("registering the update task: %w", err)
	}
	// The tray, started at the logon of the account that passed UAC by that account's own Run key,
	// which Settings > Apps > Startup lists and switches off. It starts at the next logon, never
	// from here: a program this elevated process started would run elevated, and so would the
	// browser it opens. A SYSTEM install has no such account, and no tray. The hand-over is the
	// same tray, once, from a task (OpenTask): that logon also runs it with --logon, which shows a
	// window while Briard starts and opens the dashboard in the person's browser once it serves --
	// the install's closing, with no console window.
	say("installing the notification-area icon")
	tray := filepath.Join(agentDir, trayExe)
	if err := installFile(filepath.Join(hostSrc, trayExe), tray, 0o755); err != nil {
		return fmt.Errorf("staging dir %s has no usable %s: %w", hostSrc, trayExe, err)
	}
	if err := runAtLogon(installUser(), tray); err != nil {
		return fmt.Errorf("starting the icon at logon: %w", err)
	}
	if err := r.openAtLogon(ctx, installUser(), tray); err != nil {
		return fmt.Errorf("opening Briard at the next logon: %w", err)
	}
	// The Start menu entry, every account's: "Briard" runs the tray with --open, which starts
	// briard if it is stopped and opens the dashboard once it serves (or says why not). The
	// tray is the program a person runs; the service never is.
	say("adding Briard to the Start menu")
	if err := startMenuEntry(tray); err != nil {
		return fmt.Errorf("adding Briard to the Start menu: %w", err)
	}
	// The one inbound hole, on the bridge: the guest dials the host's backup store. Scoped to this
	// program and port rather than to a network profile, so the household's network category stays
	// theirs. Without the bridge the guest comes over Windows' loopback, which no rule stands in.
	bridged := nic.IsBridge(nic.BridgeName)
	_ = run(ctx, "netsh", "advfirewall", "firewall", "delete", "rule", "name="+firewallRule)
	if bridged {
		say("allowing the VM to reach the backup store (TCP %s, %s only)", backupStorePort, agentExe)
		if err := run(ctx, "netsh", "advfirewall", "firewall", "add", "rule", "name="+firewallRule, "dir=in",
			"action=allow", "program="+exe, "protocol=TCP", "localport="+backupStorePort, "profile=any"); err != nil {
			return err
		}
	}
	if err := r.onPath(exe, say); err != nil {
		say("note: could not put briard on PATH (%v); run %s directly", err, exe)
	}
	if err := registerUninstall(exe, r.prefix); err != nil {
		return fmt.Errorf("listing briard in Installed apps: %w", err)
	}
	if !bridged {
		return r.connectGuest(ctx, hostSrc, say)
	}
	return r.buildBridge(ctx, say)
}

// uninstallKey is briard's entry in Windows' list of installed programs (Settings > Apps >
// Installed apps, and Programs and Features), which runs UninstallString when the user picks
// Uninstall there.
const uninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\Briard`

// registerUninstall lists briard in Installed apps. The command is `briard uninstall` itself, by
// the agent's own path rather than the PATH link onPath may fail to make. Both of Windows' lists
// start it elevated -- Settings asks UAC for the command itself, so the prompt names the agent and
// its signature; Programs and Features asks for its own helper first -- and the agent runs in a
// console of its own, where it confirms and reports in windows (runUninstall). A wrapper that
// asked for elevation itself would be what UAC names instead. The quiet form is what a package
// manager runs, elevated already. The version listed is the running agent's, rewritten at every
// start (listEntry): the agent updates itself, so one written only here would go stale. So is the
// size. The date is the install's, which is what Windows means by it. The help link is where a
// user asks for help.
func registerUninstall(exe, prefix string) error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, uninstallKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	for _, v := range [][2]string{
		{"DisplayName", "Briard"},
		{"Publisher", "Briard"},
		{"DisplayVersion", buildVersion},
		{"DisplayIcon", exe},
		{"InstallLocation", prefix},
		{"UninstallString", windows.EscapeArg(exe) + " uninstall"},
		{"QuietUninstallString", windows.EscapeArg(exe) + " uninstall -yes"},
		{"InstallDate", time.Now().Format("20060102")},
		{"HelpLink", "https://github.com/briardhq/briard/discussions"},
		{"URLInfoAbout", "https://briard.io"},
	} {
		if err := k.SetStringValue(v[0], v[1]); err != nil {
			return err
		}
	}
	for _, name := range []string{"NoModify", "NoRepair"} {
		if err := k.SetDWordValue(name, 1); err != nil {
			return err
		}
	}
	return nil
}

// The two services' registrations.
var (
	agentConfig = mgr.Config{
		StartType:   mgr.StartAutomatic,
		DisplayName: "Briard agent",
		Description: "Runs this machine's Briard virtual machine and keeps its network",
	}
	wardenConfig = mgr.Config{
		StartType:   mgr.StartAutomatic,
		DisplayName: "Briard warden",
		Description: "Restarts the Briard agent if it stops responding",
	}
)

// registerService registers a service with the service manager, or brings an existing
// registration to this shape: automatic start, recovery that never gives up, the install user's
// account allowed to start and stop it, and -- for the agent, a non-zero preshutdown -- long
// enough at shutdown to power the guest off cleanly.
func registerService(name, exe, arg string, c mgr.Config, preshutdown time.Duration, user string, say func(string, ...any)) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("the service manager: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err == nil {
		say("updating the %s service", name)
		cur, cerr := s.Config()
		if cerr == nil {
			cur.StartType, cur.DisplayName, cur.Description = c.StartType, c.DisplayName, c.Description
			cur.BinaryPathName = windows.EscapeArg(exe) + " " + arg
			err = s.UpdateConfig(cur)
		} else {
			err = cerr
		}
	} else {
		say("registering the %s service", name)
		s, err = m.CreateService(name, exe, c, arg)
	}
	if err != nil {
		return fmt.Errorf("registering %s: %w", name, err)
	}
	defer s.Close()
	// Recovery, which never latches dead: the last action repeats for every failure after the
	// third, so "restart" three times is restart forever -- systemd's StartLimitIntervalSec=0.
	restart := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: 5 * time.Second}
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{restart, restart, restart}, 0); err != nil {
		return fmt.Errorf("recovery actions: %w", err)
	}
	// And a failure is any non-zero exit, not only a crash: without this flag an agent that reports
	// STOPPED with an error is, to the service manager, a service that stopped as asked.
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("recovery on failure exits: %w", err)
	}
	// Who may start and stop it: what Windows gives a new service (serviceSDDL), plus START, STOP and
	// QUERY_STATUS for the install user's account, so `briard start` works unelevated from the tray
	// and that account's terminal. Set whole on every install, so a reinstall by another account,
	// or by SYSTEM, leaves no earlier account's grant behind.
	sddl := serviceSDDL
	if user != "" {
		sid, err := windows.StringToSid(user)
		if err != nil {
			return fmt.Errorf("the install user %q: %w", user, err)
		}
		sddl += "(A;;LCRPWP;;;" + sid.String() + ")"
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(s.Handle, windows.SE_SERVICE, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("who may start %s: %w", name, err)
	}
	// The preshutdown budget: the guest's clean powerdown runs inside it, and the default is too
	// short to be sure of one.
	if preshutdown == 0 {
		return nil
	}
	info := struct{ Timeout uint32 }{uint32(preshutdown / time.Millisecond)}
	if err := windows.ChangeServiceConfig2(s.Handle, windows.SERVICE_CONFIG_PRESHUTDOWN_INFO, (*byte)(unsafe.Pointer(&info))); err != nil {
		return fmt.Errorf("preshutdown timeout: %w", err)
	}
	return nil
}

// serviceSDDL is the DACL Windows gives a service it creates (read off one with `sc sdshow`): SYSTEM
// may run it, Administrators everything, and an interactive or service logon may ask its state.
const serviceSDDL = "D:(A;;CCLCSWRPWPDTLOCRRC;;;SY)(A;;CCDCLCSWRPWPDTLOCRSDRCWDWO;;;BA)(A;;CCLCSWLOCRRC;;;IU)(A;;CCLCSWLOCRRC;;;SU)"

// preshutdownBudget is how long Windows waits for the agent at shutdown: the guest's own powerdown
// grace, its handover margin, and the agent's own stop, with room to spare.
const preshutdownBudget = 2 * time.Minute

// onPath puts `briard` on the machine's PATH: <prefix>\bin\briard.exe, a link to the agent (a link
// rather than a copy, so a self-update never leaves a stale CLI), and <prefix>\bin on the system
// Path. New shells see it; open ones keep the PATH they started with.
func (r installRoots) onPath(exe string, say func(string, ...any)) error {
	bin := filepath.Join(r.prefix, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	if err := relink(exe, filepath.Join(bin, "briard.exe")); err != nil {
		return err
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`,
		registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	path, _, err := k.GetStringValue("Path")
	if err != nil {
		return err
	}
	for _, p := range strings.Split(path, ";") {
		if strings.EqualFold(strings.TrimRight(p, `\`), bin) {
			return nil
		}
	}
	say("adding %s to the system PATH", bin)
	return k.SetExpandStringValue("Path", strings.TrimRight(path, ";")+";"+bin)
}

// buildBridge builds this machine's bridge over the household NIC -- the one holding the default
// route, or BRIARD_NIC's -- and keeps what the build changed on it, in the record that counts the
// restart it owes (restart.go). On a reinstall the bridge is already ours and the NIC is its
// member, and nothing changes.
func (r installRoots) buildBridge(ctx context.Context, say func(string, ...any)) error {
	sel := nic.Select(os.Getenv("BRIARD_NIC"), "")
	member := sel.Dev
	if member == nic.BridgeName {
		member, _, _ = nic.Member(nic.BridgeName)
	}
	if member == "" {
		return fmt.Errorf("no network adapter to bridge: %s", sel.Fix())
	}
	say("building the network bridge over %s (the network drops for a moment)", member)
	built, stood := time.Now(), nic.BridgeWhole()
	up, _ := kernelUp() // zero when it does not read: the restart is then told by the clock alone
	rec, err := nic.BuildBridge(ctx, member)
	// Kept even when the build failed part-way: the offload may already have been changed, and
	// the bridge object may already exist.
	if merr := keepBuiltBridge(filepath.Join(r.state, bridgeRecord), rec, built, up, stood); merr != nil {
		say("WARNING: could not keep the bridge's record (%v); %s's checksum offload was %q", merr, member, rec.Value)
	}
	if err != nil {
		return fmt.Errorf("building the bridge over %s: %w", member, err)
	}
	// Spanning tree off. The bridge runs 802.1D: on every member carrier-up -- a cable in, a Wi-Fi
	// association -- it holds the port dark ~11 s in listening/learning, host and guest both, and
	// sends BPDUs onto the household LAN every 2 s; with one physical member beside the TAP there
	// is no loop to break. The value lives on the service key itself (its Parameters subkey is
	// ignored), the machine has one bridge and it is ours, and the restart below applies it.
	if err := disableBridgeSTA(); err != nil {
		return fmt.Errorf("turning the bridge's spanning tree off: %w", err)
	}
	say("the bridge is built; Windows must restart before briard can use it")
	return nil
}

func disableBridgeSTA() error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\MsBridge`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetDWordValue("DisableSTA", 1)
}

// swapMember moves briard's bridge onto the standalone adapter to (nic.SwapMember) and keeps the
// arriving member's offload record where buildBridge keeps the first one, so the record always
// describes the member the bridge stands on, and the leaving member gets its own value back.
//
// It then waits for the bridge's lease: the bridge re-leases under the arriving member's MAC, and
// until it has, everything read off it -- the LAN fingerprint the bring-up compares and records, the
// address the guest is reached by -- is a reading of an adapter mid-DHCP. Both callers boot the
// guest right after (the cold start's swap, the live re-parent's), so both wait here. Bounded by
// the caller's budget; a lease that never comes is the guest's to wait out, as at any boot. Asked
// of the fingerprint, not the route table: Windows keeps the bridge's default route through the
// re-lease, while its address is the link-local placeholder and its gateway does not answer.
func (cfg Config) swapMember(ctx context.Context, bridge, to string, logf func(string, ...any)) error {
	if err := cfg.swapMemberRecorded(ctx, bridge, to, logf); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if fp := nic.Read(ctx, bridge); fp.HostCIDR != "" && fp.GatewayMAC != "" {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return nil
}

func (cfg Config) swapMemberRecorded(ctx context.Context, bridge, to string, logf func(string, ...any)) error {
	path := filepath.Join(filepath.Dir(cfg.AssignmentCache), bridgeRecord)
	have, _, _ := readBridgeRecord(path)
	rec, err := nic.SwapMember(ctx, bridge, to, have.Offload)
	if rec != (nic.Offload{}) {
		// The restart count is the bridge's, not the member's, and stays as it was. A swap that failed
		// was undone, and the record there is stays true.
		have.Offload = rec
		if merr := writeBridgeRecord(path, have); merr != nil {
			logf("network: could not keep the record of %s's checksum offload (%v); it was %s", to, merr, rec.Value)
		}
	}
	return err
}

// copyTree copies a staged tree's contents into dst. The bundles hold plain files and directories.
func copyTree(_ context.Context, src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file", p)
		}
		return copyFile(p, to)
	})
}

// copyFile copies one file to dst, making dst's directory. flushInstall makes it durable.
func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// makeWritable has nothing to do: a tree extracted on Windows is writable by its owner already.
func makeWritable(context.Context, string) error { return nil }

// flushInstall is Linux's `sync`, spelled file by file: Windows has no call that flushes a
// whole volume from user space, so every regular file under the prefix is opened for writing
// and flushed. The restart the install ends in would write them out too, but the person is
// asked before it and may decline, and the rule (a verified name must never sit over truncated
// bytes) does not get to depend on their answer.
// Skipped: the running executable (the installer's bootstrap, written before it ran rather than by
// the install, and Windows refuses a running image to a writer), and any other file Windows
// refuses for a sharing violation -- a binary running from the tree, the tray in the user's session
// at a first start's finish. Nothing writes a running image, and every file the install copies was
// flushed by installFile before its rename.
func flushInstall(_ context.Context, say func(string, ...any)) error {
	say("flushing the installed files to disk")
	self, _ := os.Executable()
	return filepath.WalkDir(prefixDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || strings.EqualFold(p, self) {
			return err
		}
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil
		}
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Sync()
	})
}

// backupFolder makes the household's backup folder: `Briard Backup` in the Documents of the account
// that passed UAC -- the installer runs elevated as that account, so the known folder is theirs.
// Resolved through the shell, never composed: with OneDrive's folder backup on (Windows 11's default
// with a Microsoft account) Documents is OneDrive's, and the off-site copy comes with it. Written as
// %DOCUMENTS%\Briard Backup, not as the path: OneDrive's folder backup turned on later moves
// Documents and the folder with it, and the agent follows wherever Documents is (backup.go's
// resolveBackupDir). No owner step: the profile's inherited ACL gives its owner every file under
// it, whoever wrote it. SYSTEM (a remote or scripted install) has no household Documents: "", and
// the agent's own folder under the state dir is used. An operator who named one
// (BRIARD_BACKUP_DIR, "" for off) is copied like any other setting instead.
func backupFolder(context.Context) string {
	if _, set := os.LookupEnv("BRIARD_BACKUP_DIR"); set || installUser() == "" {
		return ""
	}
	docs, err := windows.KnownFolderPath(windows.FOLDERID_Documents, windows.KF_FLAG_DEFAULT)
	if err != nil {
		return ""
	}
	if os.MkdirAll(filepath.Join(docs, "Briard Backup"), 0o755) != nil {
		return ""
	}
	return documentsPlaceholder + `\Briard Backup`
}

// installUser is the SID of the account that passed UAC: the installer runs elevated as that
// account, so its token's user is the household's administrator, and the one account the admin door
// and the services admit unelevated (restrictDoor, registerService) -- the tray, and `briard` in
// that account's own terminal. SYSTEM (a remote or scripted install) is nobody: "", and both stay
// SYSTEM's and the Administrators'. A token it cannot read counts as SYSTEM: nothing is granted, and
// the backup lands in the agent's own folder (backupFolder), rather than a guess.
func installUser() string {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return ""
	}
	return u.User.Sid.String()
}

// openForUser does nothing on Windows: the installer runs elevated, and a browser started from it
// would be too. The link is printed, and the tray opens it as the person.
func openForUser(string, func(string, ...any)) {}

// The agent's log, as the closing reads it: the agent's own file, from a byte offset.
type logMark int64

func agentLogMark() logMark {
	if fi, err := os.Stat(AgentLog()); err == nil {
		return logMark(fi.Size())
	}
	return 0
}

func agentLogReadable() bool { return true }

// agentLogSince reads the log from the mark -- or whole, when it is shorter than the mark (it rolled).
func agentLogSince(_ context.Context, m logMark) []byte {
	f, err := os.Open(AgentLog())
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() >= int64(m) {
		if _, err := f.Seek(int64(m), io.SeekStart); err != nil {
			return nil
		}
	}
	b, err := io.ReadAll(f)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	return b
}

// bundleLines is config.env's bundle block on Windows: the qemu through agent\qemu. There is no
// launch wrapper: the guest's one tap is opened by name.
func (r installRoots) bundleLines(string) string {
	q := filepath.Join(r.prefix, "agent", "qemu")
	return fmt.Sprintf("QEMU=%s\nQEMU_DATADIR=%s\n", filepath.Join(q, "qemu-system-x86_64.exe"), filepath.Join(q, "share", "qemu"))
}

// osRoots has nothing to add: the service is registered, not a unit file, and `briard` goes on
// PATH under the prefix (onPath).
func (r installRoots) osRoots() installRoots { return r }

// stopRunning stops a node already installed here before the lay-down replaces its files: Windows
// refuses to replace an executable or a library that is running (the agent's own .exe, a DLL of
// the qemu still running from the same release's tree). The guest is powered off cleanly, never
// killed. The restart the installer ends in starts it all again.
func stopRunning(ctx context.Context, say func(string, ...any)) error {
	endTrays()
	if err := stopNode(ctx, ConfigFromEnv().QMPSock, say); err != nil {
		return err
	}
	return stopNdis(ctx, say)
}

// runKey is where an account's programs to start at its logon are named, under its own hive;
// runOnceKey names the ones to start at its next logon only, each value deleted by Windows before
// it runs -- where a release before OpenTask put the hand-over, which the uninstall still deletes.
const (
	runKey     = `Software\Microsoft\Windows\CurrentVersion\Run`
	runOnceKey = `Software\Microsoft\Windows\CurrentVersion\RunOnce`
)

// trayValue is the tray's name there, which Settings > Apps > Startup shows.
const trayValue = "Briard"

// runAtLogon names the tray in the install user's Run key, through HKEY_USERS by SID: the key the
// uninstall deletes from, whoever runs it. The hive is loaded, its owner being the one installing.
// No install user: nothing.
//
// The tray and the hand-over (openAtLogon) both start at the next logon, and the tray's
// one-per-session rule makes them one: the second to start hands its --logon to the first, or
// leaves the --logon one in charge.
func runAtLogon(sid, exe string) error {
	if sid == "" {
		return nil
	}
	k, _, err := registry.CreateKey(registry.USERS, sid+`\`+runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(trayValue, windows.EscapeArg(exe))
}

// OpenTask is the install's hand-over at the next logon of the account that installed: a task that
// runs the tray with --logon, which shows a window while Briard starts and opens the dashboard once
// it serves. A task, not the RunOnce key: Explorer runs that key's programs only after every one in
// the Run key, one at a time and each waited on -- on a desktop whose browser starts its helpers at
// logon, about a minute after it -- while Task Scheduler starts a logon task at the logon itself.
// Once, as RunOnce is: the tray deletes the task as it starts, which the task's security
// descriptor lets that account do (by default only an administrator could).
const OpenTask = "briard-open"

// openTaskXML is OpenTask for an account (%[1]s, its SID) and the tray (%[2]s): at that account's
// logon, as that account and unelevated, in its session; on battery too; never stopped by Task
// Scheduler, since the tray it starts may be the session's tray from then on; at the normal
// priority a program the person started has, where a task's default is below it.
const openTaskXML = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>Opens Briard at the first logon after its install</Description>
    <SecurityDescriptor>D:(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;%[1]s)</SecurityDescriptor>
  </RegistrationInfo>
  <Triggers><LogonTrigger><UserId>%[1]s</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>%[1]s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>4</Priority>
  </Settings>
  <Actions Context="Author">
    <Exec><Command>%[2]s</Command><Arguments>--logon</Arguments></Exec>
  </Actions>
</Task>
`

// openAtLogon registers OpenTask for the install user, replacing any earlier one. No install
// user: nothing.
func (r installRoots) openAtLogon(ctx context.Context, sid, tray string) error {
	if sid == "" {
		return nil
	}
	return r.registerTask(ctx, OpenTask, fmt.Sprintf(openTaskXML, sid, tray))
}

// endTrays ends every running tray, in every session, and waits for each to exit: a reinstall
// lays its program down and an uninstall deletes it, and Windows refuses both while it runs.
// Each starts again at its owner's next logon.
func endTrays() {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err := windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if !strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), trayExe) {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, e.ProcessID)
		if err != nil {
			continue
		}
		if windows.TerminateProcess(h, 0) == nil {
			_, _ = windows.WaitForSingleObject(h, 10_000)
		}
		windows.CloseHandle(h)
	}
}

// updateScript is the frozen launcher the update task runs (scripts/agent/briard-update.ps1).
const updateScript = "briard-update.ps1"

// updateTaskXML is the update task, the Windows form of briard-update.timer + .service: daily at
// 03:00 plus up to 3 h at random, and 5 minutes after every boot, so a run cut mid-swap -- by a
// power cut or Windows Update's restart -- is put right the same morning; a missed run as soon as
// the machine can (StartWhenAvailable, Persistent= there); as SYSTEM; one at a time (IgnoreNew --
// a start while one runs is dropped, and whoever started it waits on that run's verdict); on
// battery too; and stopped at the hour, as TimeoutStartSec=3600 stops the oneshot.
const updateTaskXML = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Keeps Briard up to date from its release channel</Description></RegistrationInfo>
  <Triggers>
    <CalendarTrigger>
      <StartBoundary>2026-01-01T03:00:00</StartBoundary>
      <RandomDelay>PT3H</RandomDelay>
      <ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay>
    </CalendarTrigger>
    <BootTrigger><Delay>PT5M</Delay></BootTrigger>
  </Triggers>
  <Principals><Principal id="System"><UserId>S-1-5-18</UserId><RunLevel>HighestAvailable</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <ExecutionTimeLimit>PT1H</ExecutionTimeLimit>
    <Priority>5</Priority>
  </Settings>
  <Actions Context="System">
    <Exec>
      <Command>powershell.exe</Command>
      <Arguments>-NoProfile -NonInteractive -ExecutionPolicy Bypass -File "%s"</Arguments>
    </Exec>
  </Actions>
</Task>
`

// registerUpdateTask registers the update task to run script, replacing any earlier registration.
func (r installRoots) registerUpdateTask(ctx context.Context, script string) error {
	return r.registerTask(ctx, selfupdate.DefaultUpdateUnit, fmt.Sprintf(updateTaskXML, script))
}

// registerTask registers the task name as def says, replacing any earlier registration. schtasks
// reads a task's full definition only as an XML file, UTF-16 as it declares.
func (r installRoots) registerTask(ctx context.Context, name, def string) error {
	u := utf16.Encode([]rune(def))
	b := make([]byte, 2, 2+2*len(u))
	binary.LittleEndian.PutUint16(b, 0xfeff)
	for _, c := range u {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	path := filepath.Join(r.run, name+"-task.xml")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	defer os.Remove(path)
	return run(ctx, "schtasks", "/create", "/tn", name, "/xml", path, "/f")
}

// StartAgent starts the agent's service to RUNNING, then the warden, brought to the agent in place
// once the agent runs (StartWarden): `briard start`, and the self-update's start of its candidate.
// A warden that does not start is logged, never the start's failure.
func StartAgent(ctx context.Context, logf func(string, ...any)) error {
	err := platform.StartService(ctx, ServiceName)
	if werr := StartWarden(ctx, err == nil, logf); werr != nil {
		logf("the warden: %v", werr)
	}
	return err
}

// listEntry keeps Installed apps' version the running agent's and its size the tree's: the entry
// is the install's, an update that replaced the agent left the old number in it, and the size
// grows with the apps and the data the household keeps. The size is the whole tree, state\
// included, since that is the disk Briard takes, and the number someone looking for what fills
// their disk needs. Only an entry that exists is written -- an agent run outside an install
// lists nothing.
func listEntry(version string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, uninstallKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer k.Close()
	if have, _, err := k.GetStringValue("DisplayVersion"); err != nil || have != version {
		if err := k.SetStringValue("DisplayVersion", version); err != nil {
			return err
		}
	}
	var size int64
	if err := filepath.WalkDir(prefixDir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // what cannot be read is not counted: a size, not a gate
		}
		if info, err := d.Info(); err == nil {
			size += info.Size()
		}
		return nil
	}); err != nil {
		return err
	}
	// EstimatedSize is in KiB, a DWORD.
	return k.SetDWordValue("EstimatedSize", uint32(min(size/1024, math.MaxUint32)))
}

// startMenuPath is the all-users Start menu's entry for briard.
func startMenuPath() (string, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_CommonPrograms, 0)
	if err != nil {
		return "", fmt.Errorf("the all-users Start menu: %w", err)
	}
	return filepath.Join(dir, "Briard.lnk"), nil
}

// startMenuEntry lays the shortcut to the tray (writeShortcut), drawn with the tray's own icon.
func startMenuEntry(tray string) error {
	lnk, err := startMenuPath()
	if err != nil {
		return err
	}
	return writeShortcut(lnk, tray, "--open", filepath.Dir(tray), tray, "Start Briard and open its page", AppID)
}

// restrictDiskFolder makes a folder `briard storage move` puts disks in as the install tree's
// own: SYSTEM and Administrators alone, inherited by every file made in it. The state disk is not
// encrypted, so a folder a household made, on a drive Users can read, is closed before anything
// is written into it. The folder is one the move made, or an empty one (storagemove.go).
func restrictDiskFolder(ctx context.Context, dir string) error {
	return run(ctx, "icacls", dir, "/inheritance:r", "/grant:r", "*S-1-5-18:(OI)(CI)F", "*S-1-5-32-544:(OI)(CI)F", "/Q")
}
