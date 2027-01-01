# briard one-command install, Windows.
#
#   irm https://get.briard.io/install.ps1 | iex
#
# Brings a Windows Home desktop to green: a guest VM on our bundled qemu holding the VIP, on the
# network through the machine's own NIC, a data volume the guest lays out, and Briard answering at the
# VIP on the LAN. No cloud, no name, and a restart only where Windows' hypervisor is not running yet.
#
# Outside the versioning system, like its twin install.sh: fetched from the channel root and run
# once, so no later release can reach anything it does. It does only what must happen before an
# agent can run here: be an administrator, get an agent onto the box, turn on the Windows feature the
# VM runs on, call the agent, and start Briard or ask for the restart.
#
# Everything else is the agent's -- `briard-agent install` (agent/host/install.go,
# install_windows.go): the machine report card, the signed fetch, the %ProgramData%\briard
# layout, config.env, the tree's ACL, the service and its recovery, `briard` on PATH, the network driver
# and the program that uses it, and the notification-area icon, which opens the dashboard once the
# node serves. Adding something back here means showing it must happen before an agent can run.
#
# BRIARD_ARTIFACTS=<dir> installs from a local, already-verified staging dir (the rig, and the
# Store's exe, which carries the windows-amd64 arm); unset, the signed network fetch over the
# channel.
#
# -NoRestart is the exe's ending: no prompt, no restart, and the exit code says whether the
# restart is owed -- 3010, Windows' "reboot required", which the Store turns into its own restart
# message -- or not (0, and briard is started at once).
#
# Windows PowerShell 5.1, what every Windows Home ships, so nothing newer is used.
param([switch]$NoRestart)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest's progress bar slows a download tenfold
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

# ---- what this script needs to know -------------------------------------------------
# The knobs are deliberately not here, and adding one back is the mistake. Every `BRIARD_*` in the
# environment reaches the agent, which copies it into config.env with the prefix stripped (all but
# the few that configure the install itself: ARTIFACTS, RELEASE, UNIT_DIR, CONFIG), so this script
# carries no list, defaults or documentation of them (as install.sh says too). Below is the short
# list this script reads, because it acts on it before any agent runs.
#
# Settings reach the agent from an administrator prompt: an elevation relaunch (below) starts from
# a fresh environment, so a one-liner run from an ordinary prompt installs with the defaults.
$Prefix = 'C:\ProgramData\briard'
# A constant: the agent's own roots derive from it, and the service is registered on a path under it.

# The signed release channel root, and which release off it -- read here only to fetch the
# bootstrap agent from the target's own path. The agent reads the same two to fetch the rest.
$Channel = if ($env:BRIARD_CHANNEL_URL) { $env:BRIARD_CHANNEL_URL } else { 'https://get.briard.io' }
$Release = if ($env:BRIARD_RELEASE) { $env:BRIARD_RELEASE } else { 'stable' }
# The release public key: the verify root, before anything is on disk to trust.
$Keyring = if ($env:BRIARD_UPDATE_KEYRING) { $env:BRIARD_UPDATE_KEYRING } else { "$Prefix\keyring.pem" }

# The release signing public key(s), embedded at release time: this script is fetched over TLS from
# the channel, so the key travels with it (the installer-carries-the-pubkey pattern). A placeholder
# in the source tree that the release pipeline fills.
$RELEASE_KEYRING_PEM = '__BRIARD_RELEASE_KEYRING_PEM__'

function Say($m) { Write-Host "briard: $m" }
function Die($m) { Unlock; throw "briard: ERROR: $m" }
# The install lock (step 0), given back the moment this run stops: the one-liner's window stays
# open after it, and a lock held by an open window would refuse the retry it asks for.
function Unlock { if ($script:InstallLock) { try { $script:InstallLock.ReleaseMutex() } catch {}; $script:InstallLock = $null } }
# Run a program of ours, its output shown as it comes, and return its exit code. Its stderr is
# merged back into text: with this script's stderr redirected (a log, an ssh session) PowerShell 5
# wraps a program's stderr lines as error records, and under 'Stop' the first would end the script
# before the exit code was read.
function Run($exe, [string[]]$a) {
	$ErrorActionPreference = 'Continue'
	& $exe @a 2>&1 | ForEach-Object { "$_" } | Write-Host
	return $LASTEXITCODE
}
function IsAdmin {
	([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole(
		[Security.Principal.WindowsBuiltInRole]::Administrator)
}

# ---- 0. an administrator ------------------------------------------------------------
# Not elevated: relaunch elevated, in a window that stays, and let that run be the install. The
# `irm | iex` form has no file to re-run, so it re-fetches this script from the channel root; a
# saved copy re-runs the copy.
if (-not (IsAdmin)) {
	$cmd = if ($PSCommandPath) { "& '$PSCommandPath'" + $(if ($NoRestart) { ' -NoRestart' }) } else { "irm $Channel/install.ps1 | iex" }
	Say 'asking for administrator rights (the install registers a service and adds a network driver)'
	Start-Process powershell.exe -Verb RunAs -ArgumentList '-NoExit', '-NoProfile', '-ExecutionPolicy', 'Bypass', '-Command', $cmd
	return
}
# One install at a time, machine-wide: two would lay the same files over each other and run the
# driver's installer twice. A second install stops here, before touching anything; from the exe with Windows
# installers' code for "another installation is in progress", which the Store maps to its own
# message. A lock left by a run that died is taken over.
$script:InstallLock = New-Object System.Threading.Mutex($false, 'Global\briard-install')
$held = $false
try { $held = $script:InstallLock.WaitOne(0) }
catch {
	# PowerShell 5 wraps a .NET method's exception; the abandoned lock is the inner one.
	if ($_.Exception.InnerException -is [System.Threading.AbandonedMutexException]) { $held = $true } else { throw }
}
if (-not $held) {
	$script:InstallLock = $null
	$m = 'another Briard install is already running on this computer: let it finish, and run this again only if it fails'
	if ($NoRestart) { Say $m; exit 1618 }
	Die $m
}

# What the person is installing, in the words of the setup window (briard-setup), which asked already.
if (-not $NoRestart) {
	Say 'Briard is open source, under the Apache 2.0 license: https://github.com/briardhq/briard/blob/main/LICENSE'
	Say 'It uses WinpkFilter, a network driver by NT Kernel. By installing, you accept its license:'
	Say '  https://github.com/briardhq/briard/blob/main/third-party/WinpkFilter-EULA.txt'
	Say 'Your network connection will drop for a few seconds during the install.'
}

# ---- 1. the agent that installs ----------------------------------------------------
# The only artifact this script fetches: everything heavy (the qemu bundle, the guest image) is the
# agent's to fetch, only after its report card has admitted the machine, so a refusal can say
# "nothing was installed" truthfully.
$Boot = ''
# The release keyring, on both paths: the network fetch verifies against it here, and on either
# path the installed agent's own fetches do -- its self-updates, and the guest image its first
# start fetches when the install laid none.
New-Item -ItemType Directory -Force $Prefix | Out-Null
# The embedded keyring wins over one on disk, unless the operator named a file: a node that missed a
# key rotation is one that must reinstall, and its keyring is the reason.
if ($RELEASE_KEYRING_PEM -like '*BEGIN PUBLIC KEY*') {
	if (-not $env:BRIARD_UPDATE_KEYRING -or -not (Test-Path $Keyring)) {
		Set-Content -Path $Keyring -Value $RELEASE_KEYRING_PEM -Encoding ascii
	}
} elseif (-not (Test-Path $Keyring)) {
	Die "no release keyring at $Keyring (the embedded key is a build placeholder; set BRIARD_UPDATE_KEYRING)"
}
if ($env:BRIARD_ARTIFACTS) {
	# Offline / rig path: the staging dir's own agent installs from it.
	$Agent = "$env:BRIARD_ARTIFACTS\briard-agent.exe"
	if (-not (Test-Path $Agent)) { Die "staging dir $env:BRIARD_ARTIFACTS has no briard-agent.exe" }
} else {
	# Signed network fetch: a bootstrap briard-agent over TLS -- the TLS integrity of the channel
	# anchors this first binary -- fetches and verifies the whole set against the bundled release
	# keyring. It only runs the verified fetch; what lands under the prefix is the Ed25519-verified
	# set, so a compromised bootstrap cannot seed bad cattle.
	Say "bootstrapping the installer agent from $Channel (briard/$Release) ..."
	# From the target path, never a fixed one: the bootstrap parses the manifest and lays the
	# release down, and a stale one that cannot is exactly the forward-compat bricking the
	# channel layout exists to prevent. `briard-agent.exe` is the one artifact the channel
	# duplicates under its pointers for this fetch.
	$Boot = "$Prefix\bootstrap-agent.exe"
	try { Invoke-WebRequest -UseBasicParsing -Uri "$Channel/briard/$Release/windows-amd64/briard-agent.exe" -OutFile $Boot }
	catch { Die "could not fetch the bootstrap agent from $Channel/briard/$Release/windows-amd64 ($_)" }
	# Fail with the reason: a bootstrap that will not run (wrong arch, a blocked download) is not a
	# verification failure, and reporting it as one sends the reader hunting for a bad signature.
	$rc = 1
	try { $rc = Run $Boot help 6> $null } catch {}
	if ($rc -ne 0) { Die "the bootstrap agent at $Boot will not run on this machine; nothing installed" }
	$Agent = $Boot
}

# ---- 2. the Windows feature the VM runs on ----------------------------------------------
# The Windows Hypervisor Platform, which qemu accelerates the guest with (WHPX). Turned on before the
# agent's report card, which refuses a machine without it. Whether it works before a restart is the
# agent's to try (`install`): it does where Windows runs its hypervisor already.
if ((Get-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform).State -eq 'Enabled') {
	Say 'the Windows Hypervisor Platform is on'
} else {
	Say 'turning on the Windows Hypervisor Platform ...'
	Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All -NoRestart | Out-Null
}

# ---- 3. the install itself: the agent's ---------------------------------------------
# The report card first (a refusal with the fix named, before a byte of the release is fetched),
# then the verified set, config.env, the service, the network driver, saying what it does as it goes
# and why when it stops. 3010: the install is done and the VM runs only after a restart.
#
# The bootstrap goes either way: on a refusal it is the one thing we put down, and "nothing was
# installed" must be true while it sits there; on success the verified agent has replaced it.
$rc = Run $Agent install
if ($Boot) { Remove-Item $Boot -ErrorAction SilentlyContinue }
if ($rc -ne 0 -and $rc -ne 3010) { Die 'the install did not finish (the agent said why above)' }

# ---- 4. the hand-over -----------------------------------------------------------------
# The agent's service starts by itself at every boot, with no window. The hand-over is a task the
# agent laid down (host.OpenTask): at the installing account's next logon it starts the
# notification-area icon once with --logon, which shows a window while Briard starts and opens the
# dashboard in that person's browser once the node serves. With no restart there is no logon to wait
# for, and the task is run at once; it runs as that person, never as the administrator this is.
$exe = "$Prefix\agent\briard-agent.exe"

Unlock # installed: what follows is the ending, and a retry no longer races anything

# ---- 5. started, or the one restart ------------------------------------------------------
if ($rc -eq 0) {
	$rc = Run $exe start
	if ($rc -ne 0) { Die 'installed, but briard did not start (the agent said why above)' }
	# Absent for an install by no person (SYSTEM), and with the icon running from it already.
	$ErrorActionPreference = 'Continue'
	schtasks.exe /run /tn briard-open 2>&1 | Out-Null
	Say 'installed, and briard is starting. It opens in your browser once it is ready.'
	if ($NoRestart) { exit 0 }
	return
}
# Windows starts its hypervisor only with Windows: one restart, never a shutdown (a Fast Startup
# resume is not a start). Briard then finishes on its own, and opens when the installing account logs
# on. The exe's ending says it and leaves the restart to whoever ran us (the Store shows its own
# message for 3010).
if ($NoRestart) {
	Say 'installed. Restart Windows to finish (Restart, not Shut down): Briard starts by itself afterwards.'
	Say 'when you log on again, Briard opens in your browser once it is ready.'
	exit 3010
}
Say 'installed. Windows must restart once before briard can run.'
Say 'after the restart, log on: Briard finishes starting and opens in your browser.'
if ([Environment]::UserInteractive -and $Host.Name -eq 'ConsoleHost') {
	Read-Host 'press Enter to restart now (Ctrl-C to restart later yourself)' | Out-Null
}
shutdown /r /t 5 /f /c 'Briard: restarting once to finish the install'
