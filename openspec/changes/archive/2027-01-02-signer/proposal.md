# Grove signs and uploads apps with a key no job can read

## Why

Uploading an app to Apple takes an App Store Connect key that can ship anything the team owns. A named
secret hands that key to the job. The worker's broker can't swap it in on the way out either: Apple's
tools sign their own short-lived tokens with the key itself, and do not trust a broker's certificate.
Its owner asked for a part of grove that signs without the key reaching the job (2027-01-02).

## What Changes

- A new process, `com.grove.signer`, runs on the control plane's Mac as its own macOS user and holds
  the key, sealed by the Secure Enclave. It checks grove's record of a build job, GitHub's record of
  the commit and the archive itself, then has Apple's tools sign and upload it.
- `grove signer ship APP --commit SHA --build N` builds and uploads. `apps`, `set-key` and `status` go
  with it. `grove doctor --fix` sets the signer up after an admin agrees to its list of apps.
- The local socket moves from internal/server to internal/localsock, so the signer can use it.

## Impact

- Affected specs: signer (new, G1 to G5), api-scopes (S28 added), release (R11 covers Swift)
- Affected code: internal/signer, internal/install/signer.go, internal/cli/signer.go, internal/localsock
- No API route, scope or job payload changes.
