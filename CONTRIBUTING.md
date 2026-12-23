# Contributing

Thanks for looking. Issues, pull requests, and forks are all welcome. This file is the stuff worth
knowing first: a few invariants the tests enforce, and the defaults a review will apply — written
down so they are not a surprise.

## The honest bit

Briard is written by a very small team, and it is early. The design still moves, and we will
sometimes decline a patch because it does not fit where the thing is going. If that happens we will
say so directly rather than let the PR rot.

So: for anything bigger than a bug fix, open an issue before writing the patch. Not as a process
gate — it is just a shame to write something that was never going to land.

**Open source, not open governance — said upfront.** Direction is ours; features start as
issues, not pull requests; pull requests are looked at weekly, and small ones go first. Saying
this now is cheap; introducing it later would be a betrayal.

Everything here is Apache-2.0. See [LICENSE](LICENSE).

**No CLA.** Contributions come in under the [Developer Certificate of Origin](https://developercertificate.org/)
— sign off your commits with `git commit -s`, which appends a `Signed-off-by:` line asserting you
have the right to submit the work. We deliberately do **not** ask for a Contributor License
Agreement: a CLA is what lets a company relicense contributors' code later, so not having one makes
the no-rug-pull promise structural rather than a matter of our continued good intentions.

## Build and install from source

You need [Nix](https://nixos.org/download/) with flakes enabled. The Go toolchain comes from the
dev shell — there is nothing to install globally.

```sh
nix develop                       # dev shell: go, gopls, staticcheck
go build ./... && go test ./...   # logic + the enforced architecture guards
nix flake check                   # flake integrity; boots no VMs
```

The one-liner in the README is the ordinary way to install. This is the same install without the
download — you build the artifacts the installer would otherwise fetch, then point the installer at
them. It is the path for auditing what you run, or installing from a checkout you have modified,
and it needs Nix (as above) and a Linux host with KVM.

```sh
# build the artifacts from this checkout
nix build .#artifacts.agent        -o result-agent
nix build .#artifacts.net-wrap     -o result-netwrap
nix build .#artifacts.qemu-bundle  -o result-qemu
nix build .#artifacts.guest-bundle -o result-gbundle  # the guest's own briard binaries, pushed in at bring-up
nix build .#artifacts.guest-disk   -o result-guest    # the guest VM image; the large one

# assemble a flat staging directory the installer reads
mkdir -p stage
install -m0755 result-agent/bin/briard-agent      stage/briard-agent
install -m0755 result-netwrap/bin/briard-net-wrap stage/briard-net-wrap
install -m0644 scripts/units/*                    stage/
install -m0755 scripts/agent/*                    stage/
cp -aL result-qemu stage/qemu && chmod -R u+w stage/qemu
tar -cf stage/guest-bundle.tar -C result-gbundle .
cp -L  result-guest/nixos.qcow2 stage/nixos.qcow2

# install from the staging directory
sudo BRIARD_ARTIFACTS="$PWD/stage" ./scripts/install.sh
```

The units and the update script under `scripts/agent/` (`briard-update`, beside its Windows
twin) are shipped artifacts, not something the installer renders: it refuses a staging directory
without them. The guest bundle is what lets the guest serve at all — the image bakes no reverse
proxy, dashboard or guest agent; the host pushes them in from that bundle at every bring-up.

The Windows programs are cross-built from the same checkout, on Linux
(`.#artifacts.agent-windows`, `.#artifacts.tray-windows`, `.#artifacts.setup-windows`,
`.#artifacts.qemu-bundle-windows`), and [`scripts/install.ps1`](scripts/install.ps1) takes a
`BRIARD_ARTIFACTS` directory as `install.sh` does. A released Windows binary is also
Authenticode-signed, which a build from source is not.

The last step runs as root: it sets up the guest's networking and boots the VM, the same thing the
hosted installer does — so it changes the machine, and it checks the host first and **refuses with
the reason** if it is unsuitable. The script is the same either way, so
[read it](scripts/install.sh) before you run it. The real install tests
(`nixosTest/install-macvtap.nix`) go one step further and build a signed, compressed release
channel the way `scripts/publish-release.sh` does, then install over HTTP from it — that is the
path a stranger's machine takes, and the one worth reading if you change the installer.

## The invariants — enforced, not requested

These are properties of the *code*, checked at build time by `go test ./internal/arch/`. They are
not style preferences, and a change that breaks one will fail CI. If a change appears to require
breaking one, it is almost certainly mis-scoped — open an issue and let's talk about it before
writing the patch.

1. **Host seam discipline.** The orchestration package `agent/host` must not import the concrete
   providers (the `netbird` overlay; `libvirt`, should a guest backend of that name ever exist). It
   reaches each one only through its seam interface; the concrete implementations are wired in at
   `main` and injected. `agent/host` *may* import `agent/drbd`, which is the observe-and-report
   package guarded by (2). A transitive dependency test enforces this, so an indirect import fails
   too.

2. **Failover stays out of the agent.** The agent *observes and reports* failover; it never drives
   it. No code path promotes or demotes DRBD, or claims the VIP, directly — `drbd-reactor` owns that
   lifecycle. This is checked twice: the `agent/drbd` package must expose no lifecycle-driving API,
   and no code may shell out to `drbdadm`/`drbdsetup` with a promoting verb.

3. **No force-promotion anywhere.** Nothing calls `drbdadm primary --force` or
   `--overwrite-data-of-peer`. DRBD is the sole write-authority, and a split brain resolved by
   forcing one side is data loss with extra steps.

4. **Host-OS calls stay in the per-OS files.** The packages built for both Linux and Windows
   (`agent/host`, `agent/platform`, `agent/nic`, `agent/subnet`, `agent/reportcard`) keep each
   mechanism in a `_linux.go` file with a `_windows.go` counterpart. A file both systems build
   names no `systemctl`, `ip`, `drbdadm` or `journalctl` and no path under `/proc`, `/sys` or
   `/etc`: those compile everywhere and fail only when run on the other system.

Three more guards run in the same package, about the tree rather than the architecture. Public code
and docs cite only the public docs (README, ARCHITECTURE, CONTRIBUTING, THIRD-PARTY) and public
external sources — never our private planning documents, an item id from our tracker, or a link to a maintainer's note —
so a rationale has to stand on its own words; no key material or credential may be committed;
and what a household installs is an *app* everywhere, the word *service* kept for its other
meanings (a systemd or Windows service, the VIP's service address, DNS-SD service records).
All three read every text file in the tree, not only Go. (The package also keeps two build facts in
step: the guest image's input hash covers every package its baked binary links, and the test rigs'
copy of the promoter chain matches the product's.)

These further rules are not machine-checked but are equally load-bearing:

- **The host/workload boundary is real.** The agent runs on the host and is privileged; the workload
  runs inside the guest; they communicate only over the defined channel. Never run workload logic in
  the agent or agent logic in the guest.
- **What leaves the house is a closed, audited allowlist.** Everything that can ever be sent upward
  is readable in `shared/api`. Widening it is a deliberate, visible change — never a quiet field —
  and nothing about what a node sends is remotely toggleable.
- **A destructive act needs a positive confirmation.** A probe that gives the same answer for
  "no" and "I could not tell" never gates a format, a metadata create or a delete. At every
  destructive call site, ask what its guard returns when the guard itself fails, and where that
  routes.
- **Where a directive came from is the call site's to say.** The origin (the cloud's channel or
  a local door) is a parameter to `dispatch` in `agent/host`, never a field on `api.Directive`:
  a field is something a sender could set, and the local-only kinds are refused by origin.
- **A fact whose only copy is a file survives a power cut.** Node-local state is written tmp +
  fsync + rename (`shared/atomicfile` does it; `agent/selfupdate/layout.go` is the shape). On
  the replicated volume, sync the filesystem after the write (`sync -f`), because stopping the
  guest is a power cut to it.
- **Where a fact lives follows its scope.** A node-scoped fact is held durably by the host and
  pushed to the guest at bring-up; a flock-scoped one lives on the replicated volume. The host
  cannot push what it does not durably hold.
- **Convergence restores drift; it never undoes an act.** A loop that puts back something an
  operator or a test did on purpose fights its own users. And only the script that launches the
  agent's own replacement (`briard-update`, and its PowerShell twin) is frozen by necessity: a
  fix to anything else baked into an installed script ships in a release and reaches no
  installed node.
- **Configuration is deployment wiring.** It is environment variables, with
  `/opt/briard/config.env` loaded once in `agent/host/config.go` as the layer under them, defaults
  in code and an empty
  value meaning off. Behavioural feature flags are not accepted. There are two writers and no
  third: `briard-agent install`, which both installers call, appends every `BRIARD_K` in the
  installer's environment as `K` and holds no key list, and `briard config set` rewrites one key
  at runtime (`vip` and the backup's three; `briard storage move` writes where the disks are
  through the same code). A reinstall keeps what the runtime writer wrote. The
  installer configures only what never changes — where files live, which units exist; every
  per-machine decision is the agent's, re-asked at every start, and the node's identity is
  minted by the agent, never the script.
- **Updates must work.** Briard is in beta, and an installed node updates itself in place. A
  change to a format, a layout or anything two releases must agree on carries its own migration
  and is tested by updating from the current stable release. The release floor, which makes a
  node reinstall, is for nodes too old to carry, never the routine answer.

## What a good change looks like

**Make the smallest change that satisfies the requirement.** The failure mode this project guards
against is expansion, not omission. If a change grows an abstraction, a dependency, a module, a
config option, or a *second way to do something that already has a way*, it needs a conversation
first — open an issue rather than leading with the patch.

Some specific defaults, so they are not a surprise in review:

- **New dependency: the default answer is no.** Not a reflexive ban — a small, stable, focused
  dependency that absorbs genuinely hard or security-sensitive logic (crypto, TLS/ACME) usually
  wins. A large SDK replacing a few trivial stable lines does not. Justify it in the PR.
- **New abstraction: not until three real call sites need it.** Don't abstract on the first or
  second instance.
- **New config option or flag: the default answer is no.** Flags multiply the states that have to be
  tested. Bake the decision into the code. Deployment wiring (device names, CIDRs, peer addresses,
  disk paths) is read from environment variables in one place and is not what this rule is about.
- **One way per concern.** Go standard library `net/http` for HTTP, standard `log` for logging,
  `fmt.Errorf` with `%w` for error wrapping. No client framework, no logging framework, no error
  package. Shared types are defined once in `shared/` and imported by both sides, never redefined.
- **The loop ticks for what it acts on.** A timer in the host agent is for serving, liveness,
  quorum and an alert's gate; a person's read is fetched when asked; a long read runs off the
  loop and the tick reads its last result; anything that changes the node is an act that runs
  off the loop, one at a time, refused as busy rather than queued. The guest channel is
  multiplexed by id and never wrapped — a new directive names its lane, or it is on the loop by
  accident. What the guest has to tell the host goes in its outbox (`agent/guestagent/outbox`):
  a new report from the guest is a kind there, never a verb the host polls.
- **Durable writes have one shape.** A fact whose only copy is the file must survive a power cut:
  node-local state is written tmp + fsync + rename (`shared/atomicfile`;
  `agent/selfupdate/layout.go` is the canonical form); writes on the replicated volume are
  `sync -f`'d, because stopping the guest *is* a power cut to the guest. This holds across
  language boundaries — a shell script gets the same care as a Go verb.
- **One sign-in per app, by what the app can take.** An app that reads its user from a reverse
  proxy is gated (`reverse-proxy/gate.go`); one that takes it only from an OpenID Connect
  provider signs in through the dashboard, which is that provider (`dashboard/oidc.go`). Never
  a second provider, and never a password of Briard's own.
- **Sizes said to a person are binary and named GB and MB**, as a file manager on Windows shows
  them (`gb` in `agent/host/app.go`); GiB is for comments.
- **Name components for the role, not the mechanism**, and prefer the standard term over an
  invented one (`reverse-proxy`, not a coined name): the audience is developers who already have
  the precise word, and the name should outlive the implementation.
- **Comments document the current state.** A comment says what the code does and why it is shaped
  that way — never "was/until/now". The temporal record lives elsewhere; if a comment only makes
  sense as history, it belongs in a commit message.

## Testing

- **Decision logic gets a unit test**, exhaustively — enumerate the state combinations rather than
  sampling them.
- **Mechanisms get a `nixosTest`.** Don't mock the thing you are verifying: the failover, upgrade,
  and install tests boot real VMs with real DRBD, real `drbd-reactor`, and a real VIP. A Windows
  mechanism has no `nixosTest`: it is proven on a Windows machine, by a probe with a control
  that fails.
- **The unit tests run on Windows too**, in CI at every push, for `./agent/...` and
  `./shared/...` without the guest's own packages. A test of Linux behaviour lives in a
  `_linux_test.go` file, never behind a skip.
- **New behaviour ships with the test that proves it**, and the test must be able to fail. An
  assertion that cannot fail — because the sandbox is offline, or the condition is vacuously true —
  is worse than no assertion, because it reads as coverage.
- **Tests declare their own values.** A test that inherits a product default cannot see that
  default being wrong — a defect that matches the lab is invisible to the lab. Name the address,
  the flag, the threshold in the test itself.
- **Assert from the user's vantage where the claim is about reachability.** A name is not
  published because a unit exists; it is published when something *else* can resolve it — so the
  mDNS tests ask from a second machine, over the same resolution path a real client uses.
- **A fallback's test is a delta over the default's, never the other way round.** If deleting the
  fallback would cost you a proof about the default, the proof is in the wrong file.
- Keep the `internal/arch` guards green.

You can run the fast suite anywhere:

```sh
go build ./... && go vet ./... && go test ./...
GOOS=windows go build ./... && GOOS=windows go vet ./...   # the Windows arm still compiles
nix build .#catalog-test -L   # the pinned app catalog, checked against this code
nix flake check          # evaluates the flake and builds config closures; boots no VMs
```

The VM tests boot real VMs and drive real DRBD — not mocks. They need KVM and take minutes on a
laptop, and they are the honest version of "see for yourself":

```sh
nix build .#tests.drbd-failover -L   # kill the primary → survivor takes over, data intact
nix build .#tests.drbd-fence -L      # partition the minority → it self-fences
nix build .#tests.hass-payload -L    # real Home Assistant, installed as a catalogued app
nix log .#tests.drbd-fence           # what a run printed
```

A whole tag is a list of names rather than a build target, and running one takes the cap
explicitly. Each of these tests boots two or three nested VMs, so letting nix start a tag's worth
of them at its default parallelism will take a workstation down rather than merely slow it:

```sh
m=$(nix build --no-link --print-out-paths .#test-manifest)
cat $m/tags/all                                          # every test the tier runs
nix build --max-jobs 1 -L $(sed 's|^|.#tests.|' $m/tags/drbd)   # the whole failover net
```

A test result is never fetched from a binary cache: it is a claim about the machine that ran it,
so the derivations set `allowSubstitutes = false` and every green you see was produced on your own
hardware. The flip side is that a host without KVM fails to build these rather than quietly
handing you someone else's verdict.

`--max-jobs 1` is the conservative setting: one test at a time, whatever the machine. Raise it
only if you know your box can hold that many guests at once — `$m/tests.tsv` carries each test's
node count and declared memory, which is what the arithmetic needs.

The architecture guards above are ordinary tests, and they fail the build:

```sh
go test ./internal/arch/
```

They reject a force-promotion appearing anywhere in the tree, an orchestrator importing a concrete
provider instead of its interface, any direct promote/demote call, a host-OS call in a file both
systems build, a pointer at a document a reader of this repository cannot open, committed secret
material, and *service* said of an app.

## Where the design lives

[ARCHITECTURE.md](ARCHITECTURE.md) is the public account of the design, written to be read rather
than referenced. Comments in the tree explain what the code does and why it is shaped the way it
is; the longer decision history sits in our own planning documents, which are not published.

Nothing here should require them. If a comment only makes sense with a document you cannot open,
that is a bug in the comment — please report it.

## Issues, discussions, and security

- **[Issues](https://github.com/briardhq/briard/issues)** are for bugs — something behaves
  differently from what the docs say.
- **[Discussions](https://github.com/briardhq/briard/discussions)** are for help, questions,
  and "should this work like X?".
- **Security bugs**: please email **security@briard.io** instead of opening a public issue, so it
  can be fixed before it is public. You will get a human reply, and credit in the fix unless you
  would rather not be named.
