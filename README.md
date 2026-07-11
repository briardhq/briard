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
