# Contributing to Briard

Thanks for looking. This file is the contributor contract: what the project guarantees, what it
asks of a change, and the small set of invariants that are enforced by failing tests rather than by
reviewer argument.

## Posture, stated plainly

**Open source, not open governance.** Briard is developed by a very small team with a specific
product in mind. Issues, pull requests, and forks are all welcome; a seat at the design table is not
something we can currently offer, and pretending otherwise would waste your time. Design decisions
are made by the maintainers, and we will sometimes decline a good patch because it does not fit
where the product is going. When that happens we will say so directly rather than let the PR rot.

**Open is not the same as supported.** Everything that runs in your home is open source, and you may
run it, fork it, and modify it freely. That is not a support promise — there is no SLA on the free
tier, and "it broke" is not an incident we are obliged to respond to. Paid tiers are where a support
commitment exists.

**No CLA.** Contributions are accepted under the [Developer Certificate of Origin](https://developercertificate.org/)
— sign off your commits with `git commit -s`, which appends a `Signed-off-by:` line asserting you
have the right to submit the work. We deliberately do **not** ask for a Contributor License
Agreement. A CLA exists so a company can relicense contributors' code later; refusing one makes the
no-rug-pull promise structural rather than a matter of our continued good intentions.

Everything here is Apache-2.0. See [LICENSE](LICENSE).

## The invariants — enforced, not requested

These are properties of the *code*, checked at build time by `go test ./internal/arch/`. They are
not style preferences, and a change that breaks one will fail CI. If a change appears to require
breaking one, the change is almost certainly mis-scoped — open an issue and let's talk about it
before writing the patch.

1. **Host seam discipline.** The orchestration package `agent/host` must not import the concrete
   providers (`netbird`, `cloudflare`, `libvirt`). It reaches each one only through its seam
   interface; the concrete implementations are wired in at `main` and injected. `agent/host` *may*
   import `agent/drbd`, which is the observe-and-report package guarded by (2). A transitive
   dependency test enforces this, so an indirect import fails too.

2. **Failover stays out of the agent.** The agent *observes and reports* failover; it never drives
   it. No code path promotes or demotes DRBD, or claims the VIP, directly — `drbd-reactor` owns that
   lifecycle. This is checked twice: the `agent/drbd` package must expose no lifecycle-driving API,
   and no code may shell out to `drbdadm`/`drbdsetup` with a promoting verb.

3. **No force-promotion anywhere.** Nothing calls `drbdadm primary --force` or
   `--overwrite-data-of-peer`. DRBD is the sole write-authority, and a split brain resolved by
   forcing one side is data loss with extra steps.

Two further rules are not machine-checked but are equally load-bearing:

- **The host/payload boundary is real.** The agent runs on the host and is privileged; the workload
  runs inside the guest; they communicate only over the defined channel. Never run workload logic in
  the agent or agent logic in the guest.
- **What leaves the house is a closed, audited allowlist.** Everything that can ever be sent upward
  is readable in `shared/api`. Widening it is a deliberate, visible change — never a quiet field —
  and nothing about what a node sends is remotely toggleable.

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

## Testing

- **Decision logic gets a unit test**, exhaustively — enumerate the state combinations rather than
  sampling them.
- **Mechanisms get a `nixosTest`.** Don't mock the thing you are verifying: the failover, upgrade,
  and install tests boot real VMs with real DRBD, real `drbd-reactor`, and a real VIP.
- **New behaviour ships with the test that proves it**, and the test must be able to fail. An
  assertion that cannot fail — because the sandbox is offline, or the condition is vacuously true —
  is worse than no assertion, because it reads as coverage.
- Keep the `internal/arch` guards green.

You can run the fast suite anywhere:

```sh
go build ./... && go vet ./... && go test ./...
nix flake check          # evaluates the flake and builds config closures; boots no VMs
```

The VM tests need KVM and take longer, but they run on a laptop and are the honest version of
"run it yourself":

```sh
nix build .#tests.drbd-failover -L      # one test
nix build .#drbd                        # a whole tag
```

## A note on comment markers

Comments throughout the tree cite short internal identifiers — `V3.6d`, `B.40`, `M1.1`, `S0.5`,
and section references like `DESIGN §7.4`. These point into the maintainers' private planning and
design documents. They are kept for provenance, so a decision recorded in a comment can be traced
to the reasoning behind it, and dropping them would destroy that trail without making the code any
clearer.

You cannot open the documents they refer to, and you do not need to: every comment that carries one
also says what it means in plain language. Treat them as footnote markers and ignore them. New
contributions do not need to invent them.

[ARCHITECTURE.md](ARCHITECTURE.md) is the public account of the same design, written to be read
rather than referenced.

## Reporting security issues

Please do **not** open a public issue for a security vulnerability. See [SECURITY.md](SECURITY.md)
for the disclosure process.

## Issues and discussions

- **Issues** are for bugs — something behaves differently from what the docs say.
- **Discussions** are for help, questions, and "should this work like X?".

Both are read. Neither carries a response-time promise on the free tier.
