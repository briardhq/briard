# Security Policy

## Reporting a vulnerability

Email **security@briard.io**. Please do not open a public issue for a security
vulnerability, and please do not disclose it publicly until we have had a chance to
respond.

If you want to encrypt the report, say so in a first message with no details and we
will send you a key.

Useful things to include, in rough order of usefulness:

- What an attacker gains, and what they need in order to gain it (network position,
  credentials, physical access, a user action).
- The version or commit you tested.
- Reproduction steps, or a proof of concept.
- Whether you have disclosed this to anyone else, and any deadline you are working to.

A report that is only a scanner finding, with no argument for exploitability, is
still welcome — just say that is what it is, so we can triage honestly rather than
guess at your confidence.

## What we commit to

We are a very small team. These are deliberately modest so that they are promises we
can actually keep:

- **Acknowledgement within 3 working days**, from a human, saying whether we think it
  is a vulnerability and what we intend to do.
- **A fix or a written decision within 90 days.** "Written decision" includes *we do
  not consider this a vulnerability, and here is why* — you will get reasoning, not
  silence.
- **Public credit** in the release notes and the advisory, under whatever name or
  handle you choose, unless you would rather not be named.
- **No legal threats** for good-faith research conducted within the scope below. We
  will not pursue action against you for finding or reporting a problem.

We do not currently run a bug bounty and cannot pay for reports.

## Scope

**In scope** — anything that runs on a user's hardware, which is the whole of this
repository:

- The host agent and the in-guest agent, and the channel between them.
- The guest image and its update, snapshot, and rollback paths.
- The installer and the release-artifact verification path (signature, hash, and size
  checking, and the refuse-and-stay behaviour when verification fails).
- The DRBD replication and failover configuration we generate.
- Anything that crosses the boundary out of the house.

**Also in scope, and of particular interest**, because these are the claims the
project makes loudest:

- **A path by which a free-tier install contacts a network service we run.** The
  free tier is meant to be cloudless by default; a counterexample is a real finding.
- **A way to widen what a node reports upward** without a visible, deliberate change
  to the schema in `shared/api` — especially anything remotely triggerable.
- **A way to make a node force-promote, or to serve from two primaries at once.**
  Split brain is data loss, and the code is built so that this cannot be reached.

**Out of scope:**

- Our hosted control plane and infrastructure — not in this repository. Report those
  to the same address; they are simply not covered by this file.
- Denial of service by an attacker who already has root on the host, or physical
  access to the machine. The agent is privileged by design; it does not defend
  against its own host being compromised.
- Vulnerabilities in third-party dependencies with no Briard-specific exploit path.
  Report those upstream. If Briard's use of a dependency makes an otherwise-minor
  issue exploitable, that *is* in scope and we want to hear about it.
- Findings that require a configuration the software does not support or document.

## A note on what "supported" means here

Briard is open source, which is not the same as supported. There is no SLA on the
free tier for ordinary bugs. **Security reports are the exception** — the commitments
above apply regardless of which tier you are on, or whether you are a user at all.

## Supported versions

The project is pre-1.0 and ships from `main`. Security fixes land on `main` and in
the current release; there are no maintained backport branches. If you are running
something older, the fix is to update.
