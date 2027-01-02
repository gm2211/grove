# The signer

The signer uploads apps to App Store Connect with a key that no job, agent or other user can read.

```
 caller (argos user)          signer (its own macOS user)                 Apple
 ───────────────────          ───────────────────────────                 ─────
 grove signer ship ─┐
                    │ 1. build job ──► grove VM ──► archive, no key in sight
                    │
                    └ 2. "upload job X" ──► asks grove: what did job X run?
                                            asks GitHub: is that commit on main?
                                            fetches and checks the archive
                                            opens the sealed key
                                            xcodebuild signs and uploads ──► TestFlight
                                            deletes key file, logs, keychain
```

The caller sends a job id, never a file. The signer fetches everything it checks by itself.

## Using it

```
grove signer ship skim-ios --commit <full commit id> --build 293
grove signer ship skim-ios --job 1a2b3c4d5e6f7081     # upload what this job built
grove signer status
```

`ship` ends with an error when the build or the upload fails. A commit that was uploaded before is
success, and nothing is built. Run it on the signer's Mac, as the account it was set up for.

## Setting it up

1. `grove signer apps apps.json` asks for the apps the signer may upload.
2. `grove doctor --fix` shows an admin that list and, on a yes, creates the macOS user `_grovesigner`,
   installs the programs and starts the signer. Xcode must be in /Applications.
3. `grove signer set-key --key-id ID --issuer-id ID < AuthKey.p8` hands it the key. Signing with
   Apple's cloud certificate needs a team key with the Admin role.

```json
{"version": 1, "apps": [{
  "name": "skim-ios",
  "platform": "ios",
  "bundleId": "com.example.skim",
  "teamId": "ABCDE12345",
  "repo": "https://github.com/acme/skim",
  "branch": "main",
  "build": "bash scripts/archive.sh BUILD={build}",
  "artifact": "Skim.xcarchive.tar.gz"
}]}
```

The job's script must be `build` to the letter, with the build number in place of `{build}` and, if it
is there, the version in place of `{version}`. It leaves `artifact` in ./artifacts: a gzipped tar of
one unsigned `.xcarchive`. Export keeps the entitlements it finds on the app, so a build whose app has
any gives it an ad hoc signature with them first (`codesign --sign - --entitlements …`); that needs no
key.

To change the list, run steps 1 and 2 again. To update the signer's own program, run
`grove doctor --fix` as an admin; it never updates itself, because the worker's account may be able to
put code on grove's main.

## What it refuses

| Asked for | Why it is refused |
|---|---|
| An app that isn't on the list | Only an admin changes the list |
| A commit that is not on the app's branch | Unmerged code never ships |
| A job that ran another script, or had variables, secrets or a toolchain of its own | Any of them could change the build |
| A job that failed, or ran on a rented machine | Not a build grove vouches for |
| An archive of another app or build number, or with a stranger's extension inside | It isn't what was asked for |
| A build number Apple already has | One upload per build |

## Where the key is

| When | Where |
|---|---|
| At rest | `state/key.sealed`, encrypted to a key inside the Mac's Secure Enclave. Another Mac can't open it. |
| During an upload | The signer's memory, and a 0600 file in the run's folder, because xcodebuild takes a file and nothing else |
| Afterwards | Gone. The run's folder, its home, its keychain and the user's temporary folder (Xcode leaves tokens in its logs there) are emptied after the run and when the signer starts. |

There is no stored password: the run's keychain has a random one that is never written down.

## Limits

- **Root on that Mac can get the key.** So can anyone who takes over the signer's user.
- **The signer believes grove's record of a job and the archive grove kept.** Someone who controls the
  control plane's own account could forge both. They could then upload a false build of a listed app to
  TestFlight. They could not read the key, ship another app, or release anything to the App Store.
- **The build runs in a shared VM pool.** The signer checks what the job was told to run, not what
  else was on that VM.
- **Two tokens of the caller's** (grove and GitHub) pass through the signer's memory during a request.
  They are never written down.
