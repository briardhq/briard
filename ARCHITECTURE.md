# Architecture

A high-level tour of how Briard is built and why. It is deliberately short — enough to
judge the foundations and find your way around the code, not a subsystem reference.

## The shape

One **agent** runs on the host you own. It is privileged, and it is the only thing you
install. Everything it manages runs inside a **guest VM** built from a NixOS image that
ships with the agent. The host is a Linux or a Windows machine: the agent is a systemd service
on the one, and on the other a Windows service with an icon in the notification area. The
guest is the same image on both, run by the QEMU a release ships, under KVM or WHPX.

```
        ┌──────────────────────────────────────────────┐
        │ host (your machine)                          │
        │                                              │
        │   briard-agent ──────┐                       │
        │   (privileged)       │ control channel       │
        │                      ▼                       │
        │   ┌──────────────────────────────────────┐   │
        │   │ guest VM (NixOS)                     │   │
        │   │   reverse proxy (answers the VIP)    │   │
        │   │   your apps — or none yet            │   │
        │   │   DRBD + drbd-reactor, over LUKS     │   │
        │   │   a small guest agent                │   │
        │   └──────────────────────────────────────┘   │
        │        │ NICs: children of the host's NIC    │
        └────────┼─────────────────────────────────────┘
                 ▼ your LAN — the guest is an ordinary machine on it
```

**The host/workload boundary is real and never collapses.** The agent orchestrates; the
workload runs in the guest; they speak only over a defined channel. The host holds every
identity and every decision; the guest agent is *hands* — it carries out what the host pushes
and reports what it sees. That boundary is what lets the agent replace, snapshot, or roll back
the entire guest without the workload having any say in it — and what keeps a compromised
workload away from the host.

The guest is **cattle**. It is a build artifact, rebuilt rather than repaired, delivered as a
whole disk image, and its identity is the store path of its system closure. Everything that
makes a node *this* node — its name, its addresses, its storage layout, its peers — is held by
the host and pushed in at every bring-up, never baked into the image. A fact shared by the whole
home lives instead on the replicated volume, written by the primary and read by whichever node
promotes next. Eight qualify: the VIP address, the installed apps' manifests, the TLS
material, the backup's key with the flag that says you have saved it, and the dashboard's
three records (the trusted devices, the user, and a "Not now" on the address step). Everything
else is re-derived or pushed, so a stale copy has nowhere to live.

The guest's OS is a **read-only image** under a tmpfs root: nothing it writes lands in the OS,
and an OS update is a different file, never a changed one. Everything it does write — the
container store, the journal, each boot's scratch — goes to a small node-local **state disk**
that an install grows before it pulls. Its memory is grown and given back, never guessed: the
guest boots small, is grown by memory hotplug to what the installed apps declare they hold
before they start, is given more whenever a reading finds it short (while the host keeps a
floor for itself), and hands a block back once it has had room to spare for half an hour.
Every launch starts over at the boot size. A host that fills up under a running guest never
pauses it: the write fails inside the guest, where the app can see it, and the host warns you.

**The guest is a citizen of your LAN, not a tenant behind your host.** Its network interfaces
sit on the host's own NIC, so it takes an address from your router like any other machine,
owns the service address (the **VIP**) natively, and is found by name (`briard-<name>.local`,
and optionally a claimed `<name>.briard.casa` with a real certificate) with no reflector or
relay. On Linux they are children of that NIC (macvtap on a wired NIC, ipvtap on a wireless
one): we never create a bridge, never move the host's address, and never run a second DHCP
server; if the machine already has a bridge — libvirt, Proxmox, Incus — the guest joins it
instead. Windows has no such child device, so a Windows service of ours carries the guest's
frames in and out of the NIC through a signed packet-filter driver, and Windows' own network is
left as it is. Which shape a node gets is *derived from the machine*, never configured. A Wi-Fi machine is a
**single-anchor** node: fully serving, and unable to take a second machine until it is wired,
because a wireless station carries one MAC and the guest borrows it. If the NIC the guest
hangs off disappears, the agent re-parents the guest onto the machine's new uplink. A macvtap
cannot move, so that costs one guest restart, and it is paced so an ordinary blip does not
trigger it.

**Every node has a node IP, the one address anything uses to reach it.** DRBD binds there, and
so does everything a peer or the host dials. It sits on a **system subnet** the first node draws
for the home from 10/8, never a fixed range, because any fixed range is somebody's real
household network. The draw skips the ranges convention has already claimed, checks against
every route the host can see, and probes the LAN for the candidate before using it. It refuses
with the variable to set rather than guess when the host has 10/8 carved up. A machine that
joins takes the existing home's subnet. Under macvtap a host cannot reach its own guest across
the LAN, so each host also gets a **private link** to its guest: a point-to-point tap on a
subnet drawn the same way, carrying the host's half of recovery and the witness forwarder.
The addresses Briard draws are IPv4 only. The guest also takes the IPv6 your router
advertises, as any machine on the LAN does.

**There is no Briard account and no Briard password.** Proof of access to the `briard` CLI on
the host is the household's credential: it mints a one-time code that becomes a per-device
session, and further devices join by a six-digit quick-connect code. The admin is one user
record on the volume, written at the first open: who every app is told it is talking to. The
dashboard is served from the guest at the VIP; the host keeps only a local admin socket, driven
by the `briard` CLI and, on Windows, the tray icon, for the jobs a guest cannot do for itself.

## High availability

Storage replication is **DRBD**, and DRBD is the sole write-authority. The rules are few
and absolute:

- **Single primary.** Exactly one node may write at a time.
- **Quorum decides.** A node that loses quorum stops serving rather than guessing. Losing
  a machine is recoverable; two divergent copies of your home is not.
- **Nothing ever force-promotes.** There is no override, no flag, and no code path. This
  is enforced by a test that fails the build.

Failover itself is driven by **drbd-reactor**, not by the agent. The agent *observes and
reports* — it never promotes, demotes, or claims the service address. This is not a
stylistic choice: an orchestrator that can also promote is an orchestrator that can cause
split brain when it is confused, partitioned, or simply wrong. Removing that power removes
the failure mode. Two architecture tests hold the line, one at the API surface and one at
the exec surface.

What promotion starts is the **promoter chain**: five units, in order — the data mount, the
VIP, the apps, the reverse proxy and the dashboard. The list is defined once, in
[`shared/chain`](shared/chain), and read by both the product and the test rigs. On a node with
peers, drbd-reactor starts the chain on whichever node wins promotion; on a lone node a static
target starts it. Apps are rendered *at promotion* from the manifests on the volume, so a
node that has just taken over runs exactly what the old primary ran without being told.

**Both sides of the boundary watch each other.** If the guest stops hearing from its host agent
for about six minutes, the guest's **deadman** reboots it gracefully: the chain tears down in
order and DRBD demotes cleanly, which is what lets a peer take over at once. If the host finds
the guest mute, it reconnects first, relaunches a stopped VM at once, and power-cycles a running
but silent one after ten minutes, then keeps retrying every two hours and never gives up. Both
reboots pass the same gate: it allows one only on a lone node, on a node that has already lost
quorum, or when the peers keep quorum without this node. A reboot is never what takes a home
below quorum.

A two-machine home can use a third **diskless witness** as a tiebreaker — it votes but
stores nothing, so quorum is real without a third full copy of your data.

**A lone machine runs without DRBD.** With one copy, replication protects nothing and turns
a single bad block into a dead node; so a single node runs its filesystem directly on the
volume, and DRBD is slid underneath it — in place, one reboot, no migration — the day a
second machine joins. The storage layout reserves the room for that from the first install.

Each of those guarantees is checked continuously by a long-running fault soak, and each has
a test in this repository you can run yourself:

| guarantee | holds when | run it |
|---|---|---|
| single primary | drbd-reactor promotes exactly one node, and starts the serving stack only there | `.#tests.drbd-promote` |
| the minority refuses | an isolated node loses quorum and self-fences rather than promoting | `.#tests.drbd-fence` |
| failover keeps data | kill the primary; a survivor takes over with data intact | `.#tests.drbd-failover` |
| a witness is enough | a two-machine home survives losing one machine, and behaves when the witness itself goes | `.#tests.drbd-witness`, `.#tests.drbd-witness-loss` |
| writes really replicate | a write on the primary is on the peer before it is acknowledged | `.#tests.drbd-replicate` |
| no force-promotion exists | the pattern appears nowhere in the tree | `go test ./internal/arch/` |

## Storage

Your data lives on one disk the guest owns, built as
`disk → LUKS → LVM → (DRBD, once there is a peer) → btrfs`. The LVM layer exists for one
property: a logical volume can have its backing swapped underneath a device that is open, so
encryption can be turned on — or the disk moved — while DRBD never closes its device and never
resyncs. The layout is written by the host and built by the guest at bring-up, on a blank disk
only; a disk that already carries a signature is refused, never overwritten.

**Encrypted at rest by default, ready to be armed.** Where the CPU has AES the volume is
LUKS2 with a key stored in a token on the same disk, so it opens unattended on every boot —
the only unlock scheme that works on a stranger's LAN with nobody at a keyboard. That is not
protection against someone who has the disk; it is the state from which protection is one
command away, without a reformat. Where the CPU has no AES it runs in the clear rather than
crawl.

An app's storage comes in up to four **tiers**, named for what they hold, each a directory of
one btrfs subvolume per app at `/var/lib/briard/<tier>/<app>`: **data**, what it keeps to run,
rolled back with it; **files**, what the household keeps in it, never rolled back and kept as
hourly-to-weekly Versions; **cache**, what it can make again, emptied at every rollback; and
**unversioned**, kept but never snapshotted or backed up. A snapshot and a rollback touch one
app and nothing else, and an app writes only the directories its manifest mounts. The Files
app shows every app's folders in a browser, and a Samba container in its pod serves the same
view to the machine Briard runs on as a drive (a letter the tray maps on Windows), opened with
a credential the host mints and no person is shown.

**The volume is resized while the apps run.** It starts at 4 GB. `briard storage resize` grows
or shrinks it, and a lone node does both by itself: it grows the volume when room runs short,
keeping free space on the host, and shrinks one with room to spare at night, after the backup.
`briard storage move` moves the node's disks to another folder under the running guest.

**Off-site is a folder you own.** Every night the node backs up, with `restic`, each app's
data — the same read-only sample its History already takes, so consistency is free — and the
household's files, into a
folder on the host (`Briard Backup` in the installing user's home by default, their Documents
on Windows, or any folder you point it at: a USB disk, a NAS mount, a synced drive). It is on
from install, asks nothing, keeps the last two nights and the last one of each of the two weeks
before, and
ships inside each night everything a fresh install needs to come back as *this* household. The
archive's key lives on the replicated volume and stays on the Briard dashboard until you say you
have saved it, with a README beside the
archive telling you to copy it; the node warns after two failed runs in a row or when the
newest backup is three days old, runs one at once when it is a week old, and never gates an
update on the copy. Restoring a night is an ordinary undo (below): the night is materialised as
a point in the app's History and the same Undo steps back to it. That puts back an app's data;
the files in a night are read out of the folder with `restic` itself.

## Updates, and undoing them

The update model is the product, so it is built to be reversible. There are two kinds of
update, and they are deliberately kept apart:

**An app update** — a new version of its catalog entry, pinning a new container image — is
taken when you ask (a node offers what the catalog lists and never installs it unasked), and is
a `{code + data}` unit:

1. **Snapshot** the app's data before anything changes.
2. **Switch** to the new manifest.
3. **Gate** on health: the app must actually come back and serve. Unhealthy, or still
   starting when the gate closes, reverts. A health the node *cannot read* keeps the update and
   says so, because reverting a working app over our own failed probe would be the gate
   doing the damage it exists to prevent.
4. **Roll back automatically** if it does not — *code and data together*, to the pair that
   was known good.

Code and data revert as a unit deliberately. Rolling back code while leaving migrated data
in place is how a "safe" rollback corrupts a home; the snapshot and the manifest are pinned
to each other so that cannot happen.

The same pairs make a short **history** that `briard app undo` and the dashboard's History
page can step back through. Every
app start and every operation takes a snapshot, and an hourly sample fills the quiet
stretches. Points stay undoable for five days, and the most recent update's for two weeks,
since "the update broke my house" is found days later. Home Assistant is **quiesced** for a
sample: its recorder pauses writes so the database is caught consistent. A sample taken when
the pause did not hold is recorded as crash-consistent instead. Each point is judged once,
after the start that follows it, by the app's own health — healthy, unhealthy, still
starting, or unknown — and the app-update gate reads the same verdict: it reverts on unhealthy
or still starting, never on unknown. Undoing a row undoes exactly the rows above it.

Leaving is the install's inverse: `briard uninstall` stops the units (the guest by a clean
stop), removes what the install laid down, and by default keeps your data and the node's
identity whole, so the same install resumes the same home; `-delete-data` is the only finer
knob. It tells nobody — a claimed name simply lapses. Uninstalling one app keeps its data for
30 days, and installing it again within them brings it back as it was.

**An OS update** — a whole new guest image — never touches your apps. The new OS boots,
runs the same containers on the same data, and is gated on their health; if it fails the
gate, the OS reverts and the workload has not been stopped, snapshotted, or restored. The
line is *read versus mutate*: the OS gate may read app health to judge itself; it may
never rewrite what an app owns. On a two-machine home, a node that is serving refuses to
reboot for an update while a peer could take over: that reboot *is* a failover, and sequencing
one is a handover to schedule, not a decision a node makes about itself.

The agent can also update **itself**, daily, by one procedure on both systems. Because an
agent cannot supervise its own replacement, the launcher is deliberately dumb: a frozen script
(`briard-update`, run by a systemd timer on Linux; its PowerShell twin, by a scheduled task on
Windows) downloads the target release's agent, has the installed agent check it against the
signed release manifest, and runs it with `--update`. That candidate binary does the whole update:
it stages what changed, tests the QEMU it brings, stops the agent, swaps, and starts the new
one. The new agent signalling readiness *is* the commit; if it never does, the old release is
put back.

The agent itself is watched from outside for the one failure shape with no other reflex — an
agent that is alive but stuck. On Linux that is systemd's watchdog; Windows has none, so
there a second Windows service of ours does it. A trip kills the agent with a full stack dump
of every goroutine in its log (evidence, not just a restart), the restarted agent re-adopts
the running guest, and your app never notices.

## When something needs you

The agent keeps a small, closed set of **alerts** — a disk filling up, a clock that has not
synchronised for an hour, updates that stopped, an app down for ten minutes, an app killed for
memory, the guest not answering, a backup that failed twice running or has grown old, a disk
reporting media errors, a machine that went to sleep. Each is raised by the thing that
observes it and cleared by the same thing when the condition ends; an alert the code does not
list does not exist. They land where you already look: `sudo briard alerts` on the host, the
Briard dashboard's banner, the tray icon on Windows, Home Assistant's Repairs panel, and — if
you set an `ntfy` topic (`NOTIFY_URL` in `config.env`) — your phone. Nothing is sent anywhere else.

## Local-first, and cloudless by default

**The home keeps working with the internet down, and with our cloud down.** Local access is
the floor. Nothing on the critical path to serving your smart home requires reaching us.

What you install here goes further: it **reports nothing on its own**. No account, no
telemetry, nothing periodic. A free install contacts us in exactly four ways, all of them code
you can read in this tree:

- It downloads signed files from the same static channel the installer used: the daily update
  check (`briard-update`), the daily read of the catalog's list, and an app's catalog
  entry when you install it.
- A household that has chosen a `briard.casa` name sends its claim, the address the name should
  answer at, and its certificate requests.
- When you press **"I want this"** on an app that cannot be installed yet, your machine tells us
  which app, once (`shared/api` `Wish`), so we build the most-wanted one next. With it goes an
  anonymous code: a one-way hash of your home's id, made for this alone, so your home counts
  once however often you press. We store the app, the code and the time, never your address,
  and forget the code after 30 days. Taking the wish back sends nothing, and the button says
  what it sends before you press it.
- When something fails and you press **Send** on its report (or answer yes to
  `briard report send`), your machine sends us the text that page shows you (`shared/api`
  `Report`): what failed, and what Briard logged. The names of your account, your computer and
  your home are taken out before you are shown it, and what your apps log is never in it. A
  report waits on your machine until you send it, and is deleted there after 14 days; nothing
  sends one by itself, and `internal/arch` has a test that says so.

Nothing else leaves. You can verify that claim rather than trust it — the whole agent is here.

**What the download channel records:** `get.briard.io` serves signed static files, and its own
request logs give a per-day, per-file count of successful fetches. Nothing else is kept, and
nothing in that log identifies you. The count is deliberately **not de-duplicated** — telling a
returning visitor from a new one would mean tracking someone — so it over-counts, and we would
rather say that than imply a precision we did not earn. Briard itself never reports a download:
once installed, it calls home only for a `briard.casa` name you chose, a wish you pressed or a
report you sent.

A managed tier — where we operate the machines and are on the hook for them — is the one
case where minimal health signals leave the house. What may ever be sent is a **closed
allowlist**, readable in one place (`shared/api`). Two properties make it checkable:

- Widening it is a visible source change. There is no dynamic field, no free-form blob.
- **Nothing about what a node reports is remotely toggleable.** No flag we flip can make
  your node say more than the code in front of you says it does.

Your home's data — automations, history, photos — stays on your hardware either way.

## Apps

A node installs **no app**: a machine is set up first, and then you choose what runs on
it. What can run is the **catalog**, which lives in its own repository,
[briardhq/catalog](https://github.com/briardhq/catalog): one manifest file per version of an
app, and a list that names each app's newest version by the SHA-256 of its file. Only the list
is signed, with the release key, in [briardhq/signing](https://github.com/briardhq/signing),
so a change to what nodes are offered is reviewable before it is live. A node reads the list
from the release channel once a day and checks each manifest against the hash its line names.
A manifest names the image by digest; the node keeps the raw manifest on its replicated
volume, renders it into Podman units on whichever node is primary, and the reverse proxy
routes to it by name. Nothing about an app is baked into the guest image, which is why the OS
and the apps update on independent schedules. What an app needs beyond its manifest is code
here, keyed on its catalog name (`agent/apps`).

The catalog holds ten apps: Home Assistant, Mosquitto, Files, ESPHome, Audiobookshelf,
Navidrome, FreshRSS, Mealie, Actual Budget and Docker.

**A browser is signed in to an app from the dashboard's session**, one way per app, by what the
app can take. An app that reads its user from a reverse proxy is **gated**
(`reverse-proxy/gate.go`): the proxy admits only a device the dashboard trusts and tells the
app who it is, by a signed token (Files), a header with a secret (Mealie) or a header the app
trusts by address (Navidrome). An app that takes its user only from an OpenID Connect provider
(Audiobookshelf, Actual Budget, Docker's Arcane) is signed in by the dashboard, which is that
provider (`dashboard/oidc.go`). A phone's app signs in through the same provider where it can:
opening the QR code under "On your phone" arms a ten-minute window for that app and the
address that opened it, good for one sign-in (`dashboard/window.go`). One that cannot uses the
app's own credential, which the same dialog shows.

**Docker is the unmanaged tier.** The Docker app is an engine nested in one container, with
Arcane as the page to run it from, for the containers the catalog lacks. Its volumes are the
app's data, with History and backup like any other; which containers run there, and their
updates, are the household's.

**Radios ride the LAN.** ESPHome's Device Builder is a catalog app. Home Assistant's entry
carries the Matter Server as a second container, started by the first connection to its port,
and Matter devices on the wire or on Wi-Fi are reached over the LAN's own IPv6.

## The protocols

There are two: **host ↔ guest**, over a control channel, and **agent ↔ cloud**, used by a
managed machine — and, on a free install, only for the optional `briard.casa` name (the claim
and its polls, the certificate signing requests, and the signed writes of the name's address).
The managed protocol is defined in [`shared/api`](shared/api) and the name service's in
[`shared/casa`](shared/casa); each is the normative definition — one set of types, imported by
both sides, so they cannot drift apart. The guest protocol lives
in [`agent/guestfirmware`](agent/guestfirmware) (the framing, the handshake and the push verbs
the image bakes) and [`agent/guestagent`](agent/guestagent) (everything the pushed agent
serves); nothing on that channel leaves the house, so it is kept out of the audited allowlist.

The host↔guest channel is a virtio-serial port, not a network socket: it does not share fate
with the guest's IP stack, so it survives exactly the events it exists to observe — a VIP
teardown, a DRBD partition, a self-fence. There is **no protocol version number**: the guest's
handshake reply advertises the verbs it serves, and the host refuses exactly the one operation a
guest cannot serve while every other path keeps working — a number could only refuse the whole
channel, and the channel is what fixes a node. The guest's own briard binaries are pushed in by
the host at every bring-up, so the two sides cannot drift apart; the cross-release floors that
do exist ride the signed release manifests (a guest image names the oldest agent that may install
it, a release names its own upgrade floor).

The host's observe loop ticks only for what it acts on — serving, liveness, quorum, an
alert's gate. A person's or the dashboard's read is fetched when asked; a long read runs off
the loop and the tick reads its last result; anything that *changes* the node — an install, a
restore, an update, a handover — is an **act** that runs off the loop, one at a time, and a
second act is refused as busy rather than queued. The channel carries many calls at once,
demultiplexed by id: a deadline abandons its own call (and cancels it in the guest), and the
channel is declared down only when the guest has answered nothing at all since that call was
sent. A hung act therefore never stops the tick that would notice the guest is gone.

What the guest has to tell the host goes in its **outbox**
([`agent/guestagent/outbox`](agent/guestagent/outbox)): a spool on the state disk that any
process in the guest can put a message in. The guest rings, the ring carries nothing, and the
host takes the messages and acknowledges them at its next take, so one lost on the way is taken
again. An alert raised in the guest, and the report of a backup or another long run, arrive
this way; the host polls for none of them.

One more tiny channel runs from an app to the guest agent. An app that restarts *itself* —
Home Assistant does, far more often than we restart it — needs to tell the guest agent so, and
be told when it may proceed, so each app gets one socket and a token minted for it alone. The
caller is untrusted (for Home Assistant that is every custom component ever installed): it
never names itself, no verb names a path, no verb chooses what is destroyed, and every verb is
bounded.

There is no prose specification of either protocol. Pointing you at types that are compiled
and tested is more honest than a document that could quietly drift from them.

## Reproducibility

The system is built with **Nix**, so the guest image and the agent are deterministic build
products of this repository — not binaries we ask you to trust.

The identity of what your house runs is a **store path**, and a store path is a hash of
every input that produced it. So "am I running what they published?" is a question with an
exact answer:

```sh
# what this source tree produces
nix eval --raw .#artifacts.guest-disk.system                      # the VM release manifest's "system"
nix build .#artifacts.agent && sha256sum result/bin/briard-agent  # its "sha256" in the briard release manifest
```

Build from a checkout of the commit your release names — the last field of its id, which
`briard version` prints — and compare against the signed release manifests. Matching hashes mean the artifact came from this source and nothing else —
no trust in our build machine required. Differing hashes mean something is wrong, and that
is worth telling us about.

This is also how rollback is defined internally: a rollback point is a store path, not a
version number, which is why reverting is exact rather than approximate.

## Testing

The claims above are mechanical, so they are tested mechanically — against real VMs, real
DRBD, and a real `drbd-reactor`, not mocks. Killing a primary in a test kills a real
primary.

You can run this yourself in minutes on a laptop:

```sh
nix build .#tests.drbd-failover -L   # kill the primary, survivor takes over, data intact
nix build .#tests.drbd-fence -L      # partition the minority, it self-fences
```

A whole tag is a list of names, not a build target — each test boots two or three nested VMs, so
running a group takes an explicit cap:

```sh
m=$(nix build --no-link --print-out-paths .#test-manifest)
nix build --max-jobs 1 -L $(sed 's|^|.#tests.|' $m/tags/drbd)   # the whole failover net
```

A test that cannot fail is not evidence, so the suite is written to fail: the rollback
tests use a deliberately broken upgrade, and the fencing tests assert that a node
*refuses* to promote.

A release passes one more gate before it is published, and the published one passes it again
every night: its own installer, fetched from the live channel onto a stock Ubuntu and a stock
Windows, then the README's steps, asserted from another machine. That gate runs on our
hardware and is not in this repository. It is also where the Windows mechanisms are proven
(the network, sleep and resume, re-adopting the guest), since a Windows host has no
`nixosTest`. The unit tests run on both systems at every push.

## Terms

The words the code and its comments use, briefly:

- **Machine / node** — the same thing. The product says *machine* to people; the code says
  *node*.
- **App** — what you install from the catalog, everywhere: in identifiers, wire and file names
  (`app-install`, `.apps/`), messages, comments and docs. The word *service* is kept only for its
  other meanings: a systemd service, the Windows service the agent runs as, the VIP's
  service address, and DNS-SD service records.
- **Flock** — the home's nodes under one name. Every install has one, and a **lone node** is a
  flock of one, running no DRBD.
- **Anchor** — an always-on node that holds a full copy of the data and can be primary. A
  **single-anchor** node is a Wi-Fi machine: serving, and unable to take a peer until wired.
- **Witness** — a diskless DRBD member that votes but stores nothing, run locally or by us.
- **VIP** — the service address, held by whichever node is primary.
- **Node IP, system subnet, private link** — a node's own address, the home's range it comes
  from, and the host-to-guest tap (see [The shape](#the-shape)).
- **Substrate** — how the guest's NICs attach to your LAN: macvtap on a wired NIC, ipvtap on a
  wireless one, a bridge where a Linux machine already has one, or the packet-filter driver on
  Windows. Derived, never configured.
- **Bring-up** — the host starting a guest and pushing it everything that makes it this node:
  binaries, name, addresses, storage spec, peers.
- **Node-scoped / flock-scoped** — a fact the host holds and pushes, or one that lives on the
  replicated volume.
- **Promoter chain** — the five units promotion starts, in order.
- **Briard chain / VM chain** — the two release lines on the channel: every Briard binary,
  wherever it runs, and the guest's OS image. `briard update` moves the first,
  `briard update -vm` the second.
- **Outbox** — the guest's spool of what it has to tell the host: the guest rings, the host
  takes.
- **Gated app** — an app the reverse proxy signs a trusted device in to.
- **Deadman** — the guest's reboot when its host agent has gone silent.
- **Quiesce** — pausing an app's writes so a snapshot of it is consistent.
- **Storage tiers** — data, files, cache and unversioned (see [Storage](#storage)), named for
  what they hold, never for whose it is. An app's **area** is its one subvolume in a tier.
- **History / Undo** — the per-app list of points you can go back to, and going back to one.
  Never *backup* (that is the off-site copy) and never *version* (that is the app's own
  release).
- **Versions** — the files tier's hourly-to-weekly copies, browsed and copied back from, never
  undone to.
- **Report card** — the verdict on whether a machine can be a node, at install and on demand
  with `briard doctor`. It refuses with a reason rather than half-installing.
- **Dashboard** — the Briard dashboard, the household page at `briard-<name>.local`.

## Code map

```
agent/            the host daemon: orchestration, and the provider seams
  agent/cmd       the programs: the agent, the guest's two, the Windows tray and setup, the witness forwarder
  agent/host      orchestration — talks to providers only through interfaces
  agent/cli       `briard`, the operator front: a mode of the same binary
  agent/drbd      reads DRBD status; drives nothing
  agent/guest     the host↔guest boundary and the upgrade/rollback mechanism
  agent/guestfirmware  the half of the guest protocol the image bakes: framing, handshake, push verbs
  agent/guestagent  the guest side of that boundary: executes and reports, decides nothing
  agent/platform  launching and stopping the guest: QEMU, its units and routes, per OS behind a build tag
  agent/nic, agent/subnet  the guest's place on your LAN, derived from the host's
  agent/quadlet   a manifest rendered into Podman units; an app's history
  agent/apps      the registry of what a catalogued app needs beyond its manifest, one package
                  per app beside it (agent/hass, agent/files, agent/docker, ...)
  agent/cloud, agent/overlay  the cloud and overlay seams, each with a stub
  agent/install, agent/selfupdate  fetching and verifying a release; the agent's own update
  agent/reportcard  the install-time verdict on whether this machine can be a node
shared/           wire types (api), domain types (model), the manifest schema, the casa contract, the notify seam
catalog/          the check of the catalog against this code, and the recipe of the drive's Samba image
guest-image/      the NixOS guest: DRBD, drbd-reactor, storage (ships running nothing)
reverse-proxy/    the reverse proxy: answers the VIP, routes by name, terminates TLS, hot-reloads both, gates apps
dashboard/        the household dashboard, served from the guest at the VIP
internal/arch     the architecture guards, as failing tests
nixosTest/        real-VM tests of the mechanisms above
scripts/          the installers, the units and the frozen update script they ship, the release pipeline
```

The reverse proxy, the dashboard and the guest agent are not baked into the image: the host pushes
them into the guest at every bring-up, from the release it holds. Provider integrations (the
overlay, the cloud) sit behind **interfaces**, each with a real implementation and a stub, and
the per-OS guest backend behind a build-tag seam. The orchestrator only ever sees the interface,
which is why the whole system is testable without any of them.

See [CONTRIBUTING.md](CONTRIBUTING.md) for the invariants that are enforced rather than
merely intended.
