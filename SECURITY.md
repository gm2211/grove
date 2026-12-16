# Security

## Reporting a vulnerability

Please report it privately: open a draft advisory at
<https://github.com/gm2211/grove/security/advisories/new>. Don't open a public issue for something
that lets a job, a worker or a tailnet device do more than its credential allows.

Useful in a report: the grove version (`grove version`), the role of the machine involved (control
plane, worker, client), and the smallest steps that show the problem.

## What grove trusts

- The control plane and its operator credential: full control of the fleet.
- Worker Macs, Orchard and the sandbox runner: trusted to enforce and report the guest boundary.
- A job: untrusted code in a disposable offline VM. It receives neither broker credentials nor
  named secrets; clone credentials remain on the control plane.
- A release: only a build the release workflow of this repository made from a commit on `main`.
  `grove serve` and the worker's broker check that build provenance (a Sigstore attestation) before
  they install an update, as well as the release's checksums.

The design and the properties grove checks are in [ARCHITECTURE.md](ARCHITECTURE.md) and
[spec/README.md](spec/README.md).

## Current job boundary

Production `grove serve` requires isolation for every job kind. Explicit shared pools,
missing pools, GPU pools, broker credentials, named secrets, custom environments and host Xcode
are refused. Automatic placement and retries cannot select a shared template. Sealed jobs use
`grove-sealed-v1-<kind>-<pool>` IDs, so an old shared template cannot be reused by name.

A Linux or macOS VM has one slot and is deleted after its job attempt. Admission checks the
observed VM policy, including the exact Softnet block list `out @host`, `out 0.0.0.0/0` and no
allow rules. Guests have no internet, host, LAN, tailnet or control-plane access. Linux containers
also use `--network none` and `--pull never`; required images and dependencies must be preloaded.
Host directory sharing, shared clipboard/audio and nested virtualization are excluded.

Control-plane source retrieval accepts canonical GitHub repository URLs only, pins a validated
public destination for the connection and refuses redirects. It does not check out or execute
repository files on the control plane. Any authorized clone token is excluded from the guest
bundle. This source-fetch path and the host-side VM controls remain trusted components.

These are implementation requirements and offline regression checks, not evidence of a live
fleet rollout or a physical network-isolation audit. See [docs/OFFLINE.md](docs/OFFLINE.md) for
migration and verification. Retained shared-pool/broker documentation is historical.

## Repository settings this relies on

Self-update trusts `main`, so `main` should be protected: pull requests only, CI required, no
force-push, and review from code owners (`.github/CODEOWNERS`). A tag ruleset limiting who can push
`v*` tags is a second line; the release workflow already refuses a tag whose commit is not on `main`.
