# Briard

Managed, highly-available home automation. You install **one agent** on hardware you own; it runs
Home Assistant (later, other services) inside a controlled VM and handles the sysadmin —
**failover** if a machine dies, **safe updates** with auto-rollback, **reach-by-name** with TLS — so
the home keeps working with no internet and no dependency on our cloud. See
[docs/OVERVIEW](docs/OVERVIEW.md) for the why/what.

> **Status: early prototype (v0).** We're building the failover nucleus. Most of what's here is
> scaffolding + enforced contracts — there's no runtime behavior yet. The build plan is in
> [docs/V0.md](docs/V0.md); each epoch doc (V0/V1/V2) carries its own **TODO** section for progress.

## Docs

| | |
|---|---|
| [docs/OVERVIEW.md](docs/OVERVIEW.md) | why / what / who (read first) |
| [docs/V0.md](docs/V0.md) · [docs/V1.md](docs/V1.md) · [docs/V2.md](docs/V2.md) | per-epoch build plans — each ends with a **TODO** + **Backlog** section (live progress) |
| [docs/DESIGN.md](docs/DESIGN.md) | deep per-subsystem reference |
| [AGENTS.md](AGENTS.md) | contract for contributors & AI agents |

## Layout

```
agent/        host-side daemon (Go): core + the four seam interfaces + per-OS backends
shared/       types shared by agent & cloud (api = wire, model = domain)
cloud/        cloud control plane (stubbed in v0)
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
go run ./agent/cmd/agent   # the agent binary (a no-op stub in v0)
```

### Architecture guards (enforced invariants)

```sh
go test ./internal/arch/
```

Fails the build if `agent/core` imports a real provider, if `agent/drbd` exposes a
lifecycle-driving API, or if force-promotion appears anywhere in the code (AGENTS.md §4).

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
nix build .#checks.x86_64-linux.drbd-fence   # one topology
nix log   .#checks.x86_64-linux.drbd-fence   # its output
```

### The regression gate — three tiers

Tests are tiered by cost so the fast signal stays fast (DESIGN §9.2):

| tier | what | when |
|---|---|---|
| **commit** (`ci.yml`) | Go checks + `nix flake check --no-build` (flake eval) + `nix eval .#heavy.drvPath` (eval-guard the heavy tier) | every push — no VM builds |
| **nightly** (`nightly.yml`) | `nix flake check` — the six DRBD nixosTests boot for real | daily on GitHub |
| **heavy** (`nix build .#heavy`) | HA-payload boot + the nested-KVM agent integration | manual / daily on a dev machine (KVM + warm store) |

Locally, run the pre-merge gate before merging anything that touches `*.nix`, and the heavy tier when
you've touched the payload/agent/upgrade path:

```sh
nix flake check                                          # the six nixosTests + flake eval (pre-merge)
go test ./... && go vet ./... && gofmt -l .              # logic + arch guards (in `nix develop`)
nix build .#heavy -L                                     # HA boot + nested-KVM integration (dev box)
```
