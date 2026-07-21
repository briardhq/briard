# Briard

Managed, highly-available home automation. You install **one agent** on hardware you own; it runs
Home Assistant (later, other services) inside a controlled VM and handles the sysadmin —
**failover** if a machine dies, **safe updates** with auto-rollback, **reach-by-name** with TLS — so
the home keeps working with no internet and no dependency on our cloud. See
[docs/OVERVIEW](docs/OVERVIEW.md) for the why/what.

> **Status: v3 (Strangers) — active.** v0 (the failover nucleus), v1 (longitudinal soak), and v2
> (a real cloud control plane) are closed: the failover / safe-upgrade / reach-by-name stack is
> built and soak-certified on a virtual test fleet. v3 takes it to homes we don't control. The
> build plan is in [docs/V3.md](docs/V3.md); each epoch doc (V0–V3) carries its own **TODO** +
> **Backlog** section for progress.

## Docs

| | |
|---|---|
| [docs/OVERVIEW.md](docs/OVERVIEW.md) | why / what / who (read first) |
| [docs/V0.md](docs/V0.md) · [docs/V1.md](docs/V1.md) · [docs/V2.md](docs/V2.md) · [docs/V3.md](docs/V3.md) | per-epoch build plans — each ends with a **TODO** + **Backlog** section (live progress); V3 is the active epoch |
| [docs/DESIGN.md](docs/DESIGN.md) | deep per-subsystem reference |
| [AGENTS.md](AGENTS.md) | contract for contributors & AI agents |

## Layout

```
agent/        host-side daemon (Go): orchestration + the overlay/guest/cloud seams + per-OS backends
shared/       shared by agent & cloud: types (api = wire, model = domain) + the dns & notify seams
cloud/        cloud control plane (real since v2): server + control + Postgres store
internal/arch executable architecture guards (go test)
guest-image/   the NixOS VM image (DRBD 9 + drbd-reactor + payload) and in-repo packages
dummy-service test fixture · nixosTest hermetic topologies · lab fleet harness + soak (was deploy/)
```

## Build & develop

### Prerequisites

- **Nix** with flakes enabled (`experimental-features = nix-command flakes`).
- Optional: **direnv** + **nix-direnv** to auto-load the dev shell (`direnv allow`).
- The Go toolchain comes *from the dev shell* — nothing to install globally.
- Building the guest image wants **KVM**; the DRBD module is normally in the binary cache.

### Dev shell (Go toolchain)

```sh
nix develop          # or, with direnv: direnv allow
```

Provides `go`, `gopls`, `gotools` (goimports), `go-tools` (staticcheck).

### The Go agent skeleton

Inside the dev shell:

```sh
go build ./...
go vet ./...
gofmt -l .           # prints nothing when clean
go test ./...
go run ./agent/cmd/agent   # the agent binary (host mode; --guest runs the in-guest agent)
```

### Architecture guards (enforced invariants)

```sh
go test ./internal/arch/
```

Fails the build if `agent/host` imports a concrete provider (netbird/cloudflare/libvirt) instead of
going through its seam interface, if `agent/drbd` exposes a lifecycle-driving API, if any code path
shells out to `drbdadm`/`drbdsetup primary`/`secondary` directly, or if force-promotion appears
anywhere in the code (AGENTS.md §4).

### drbd-reactor (in-repo package — not in nixpkgs)

```sh
nix build .#drbd-reactor
./result/bin/drbd-reactor --version    # -> drbd-reactor 1.11.0
```

### The NixOS guest image

```sh
nix build .#nixosConfigurations.guest.config.system.build.toplevel
```

Builds the guest's system closure, including the out-of-tree **DRBD 9.2.16** module compiled against
the default **6.18 LTS** kernel, plus drbd-reactor.

### Test types

Five kinds of test, from cheapest to heaviest:

| kind | run with | hermetic? | what it covers |
|---|---|---|---|
| **Go unit** | `go test ./...` | yes — no net, no secrets | the bulk; logic + the `internal/arch` guards |
| **env-gated Go integration** | `go test` + a flag (else skipped) | no — needs a live dep | real Postgres (`BRIARD_STORE_DSN`) · real Cloudflare + LE cert issuance (`BRIARD_ACCEPTANCE=1`, LE staging; `BRIARD_ACME_PROD=1` for prod) |
| **nixosTest** | `nix build .#tests.<name>` | yes — real VMs in the Nix sandbox | the failover / upgrade / HA nets (below) |
| **fleet soak** (candidate + canary) | `lab/scripts/soak-demo.sh`, `cmd/soak` | no — privileged container fleet, longitudinal | survival over many fault cycles; accept-bar 50 (candidate = compressed synthetic, canary = the real shipped build in real time) |
| **manual demos / drills** | `lab/scripts/*-demo.sh` | no — operator-run | watch one mechanism work (bring-up, upgrade, alert, …); not automated pass/fail |

The two gating env flags (`BRIARD_STORE_DSN`, `BRIARD_ACCEPTANCE`) keep real-dependency tests committed
but out of `go test ./...` and CI — an operator runs them out-of-band. (`BRIARD_BROKEN=1` is *not* a
test gate — it's the runtime flag that makes the dummy payload never healthy, a bad-upgrade fixture.)

### nixosTests — the failover chaos net

Each boots real VMs on the two-subnet model (DRBD on a private subnet, VIP on the LAN) and drives
the real DRBD + drbd-reactor stack:

| check | proves |
|---|---|
| `guest-drbd9` | the 9.x DRBD module + drbd-reactor daemon boot |
| `drbd-replicate` | a write reaches the peer (protocol C) |
| `drbd-promote` | the promoter runs the ordered unit on the primary |
| `drbd-failover` | kill the primary → survivor takes over, data intact |
| `drbd-fence` | partition the minority → self-fence; majority takes over |
| `drbd-witness` | diskless tiebreaker → a 2-node home survives one failure |

```sh
nix build .#tests.drbd-fence -L   # one test
nix log   .#tests.drbd-fence      # its output
```

### The regression gate — two tiers

The hermetic nixosTests are grouped into **tags** you build on demand (DESIGN §9.2):

| tag | what |
|---|---|
| `nix build .#drbd` | the DRBD failover net (bring-up, promote, failover, fence, witness, quorum) |
| `nix build .#upgrade` | OS/payload rolling upgrade + TLS serving (V1.2/V1.6) |
| `nix build .#ha` | real Home Assistant in the payload slot + its failover |
| `nix build .#integration` | the agent driving a *nested* guest (needs nested KVM) |
| `nix build .#all` | **every test** — all four tags in one build |
| `nix build .#tests.<name> -L` | a single test by name (e.g. `drbd-fence`) |

CI runs in two tiers (DESIGN §9.2, B.16):

| tier | what | when |
|---|---|---|
| **commit** (`ci.yml`) | Go checks (fmt/vet/test) + a parse-only `*.nix` check — no VM builds | every push, cloud/hosted |
| **nightly** (`nightly.yml`) | `nix flake check` (flake eval integrity) + `nix build .#all` (every VM test) | daily, self-hosted L0 box (real KVM + warm store) |

Locally, before merging anything that touches `*.nix`, run a tag for the area you touched (and the
Go guards); `nix flake check` stays light (flake eval — it boots no VM tests):

```sh
go test ./... && go vet ./... && gofmt -l .   # logic + arch guards (in `nix develop`)
nix build .#drbd -L                           # the failover net (or another tag)
nix flake check                               # flake eval integrity (no VM boots)
```
