# install Specification

## Purpose

What the role installer downloads onto a machine.

## Requirements

### Requirement: I1 Downloads are pinned and verified

Every binary the installer downloads from outside grove's own releases SHALL be a named version with
a SHA-256 pinned in code for the platform, and a download whose checksum differs SHALL be deleted
and nothing installed from it. A platform with no pin SHALL be refused.

- Formal: none (a table of pins and one compare, with no state to model; the tests drive the planner through the fake runner)
- Verify: test TestPinnedChecksumsCoverEverySupportedPlatform
- Verify: test TestPinnedTartDownloadIsVersionedNotLatest
- Verify: test TestPinnedNomadDownloadIsVersionedNotLatest
- Verify: test TestFetchVerifiedFailsClosedOnMismatch
- Verify: test TestControlPlanePlan_LinuxNomadMismatchFailsStep
- Implementation: internal/install/download.go
- Test-source: internal/install/download_test.go

#### Scenario: A checksum mismatch

- **WHEN** the downloaded Nomad archive's SHA-256 differs from the pin
- **THEN** the file is deleted and no install, chmod or unzip runs

### Requirement: I2 A worker's login keychain is reported and unlocked, never stored

A worker Mac's wrapper SHALL say whether the worker user's login keychain is unlocked in the worker
daemon's session (unlocked, locked, or unlock-failed after a wrong password) in a file holding only
that word, the broker SHALL report only those words, and the control plane SHALL list a locked one as
a needs-unlock problem of that worker so the Map offers Unlock keychain before a VM fails on it. The
password typed in SHALL reach the keychain only through memory, the broker's poll and the FIFO, never
a file, argv or log.

- Formal: none (a status word relayed through a file and a header, with no state machine to model; the tests drive the wrapper text, the reader and the control plane end to end)
- Verify: test TestReadKeychainState
- Verify: test TestWorkerWrapperWritesTheKeychainState
- Verify: test TestBrokerSyncReportsTheKeychain
- Implementation: internal/install/loginkeychain.go
- Implementation: internal/server/handlers_keychain.go
- Test-source: internal/install/keychainstate_test.go
- Test-source: internal/server/broker_keychain_state_test.go

#### Scenario: A worker's keychain is locked after a reboot

- **WHEN** a worker's broker reports its login keychain locked
- **THEN** /fleet lists a needs-unlock problem for that worker with no VM, and it goes once the broker reports it unlocked

### Requirement: I3 grove's own files never fill a host's disk

`grove serve` and every worker's broker SHALL keep what grove leaves on a host bounded: each `*.log`
in grove's log directories past 64 MiB SHALL be cut back in place to its last 8 MiB (launchd never
rotates them), only the newest two `grove.<version>.bak` binaries a self-update kept SHALL stay, and
on a worker Mac Tart's cached images and IPSWs that no clone opened in 7 days SHALL be pruned
through the Grove Tart shim, never a VM. Only regular files this user owns SHALL be touched, never
through a symlink.

- Formal: none (periodic housekeeping over files with no shared state to model; the tests drive each rule on real files and the fake runner)
- Verify: test TestCapLogsTrimsOnlyBigOwnedLogsToTheirTail
- Verify: test TestCapLogsAppendingWriterAcrossATrim
- Verify: test TestCapLogMarkerNamesWhatWasKept
- Verify: test TestPruneUpdateBackupsKeepsTheNewestByVersion
- Verify: test TestDiskGuardPrunesTartCachesOnlyThroughTheShim
- Implementation: internal/install/diskguard.go
- Test-source: internal/install/diskguard_test.go

#### Scenario: A daemon's log passes 64 MiB

- **WHEN** a worker's broker.err.log, held open by launchd in append mode, grows past 64 MiB
- **THEN** it is cut to its last 8 MiB from a line boundary behind a marker line, and the daemon's next line lands at the new end

#### Scenario: Many self-updates

- **WHEN** grove.0.1.9.bak, grove.0.1.10.bak, grove.0.1.99.bak and grove.0.1.100.bak sit beside grove
- **THEN** only grove.0.1.100.bak and grove.0.1.99.bak stay

### Requirement: I4 A worker's Tart is never older than grove's pinned Tart

The worker install's tart step SHALL be satisfied only when the Tart the Grove Tart copy is made
from is at least TartVersion, and an older one SHALL be updated by the same worker install that a
grove self-update re-runs: `brew upgrade tart` when Homebrew is this user's own and holds the Tart,
otherwise (or when that leaves it old) the pinned, checksummed release tarball into grove's own
place. Of several installed Tarts the copy SHALL be made from the newest, and `grove doctor` SHALL
fail its tart check naming an older version. A Tart whose version can't be read SHALL not be
reinstalled for that.

- Formal: none (a version compare over installed bundles, with no state to model; the tests drive the step and the doctor through the fake runner)
- Verify: test TestTartStep_UpdatesAnOldTartWhenHomebrewIsForeign
- Verify: test TestTartStep_UpgradesTheUsersOwnHomebrewTart
- Verify: test TestTartStep_LeavesACurrentTartAlone
- Verify: test TestInstalledTartSource_PicksTheNewestTart
- Verify: test TestCheckTart_FlagsAnOldTart
- Implementation: internal/install/tartinstall.go
- Implementation: internal/install/tartheadless.go
- Implementation: internal/install/doctor.go
- Test-source: internal/install/tartupdate_test.go

#### Scenario: A worker whose own Tart predates Orchard's options

- **WHEN** a worker's grove-installed Tart is 2.37.0, its Homebrew is an admin's, and grove pins 2.41.1
- **THEN** the tart step fails its check, installs the pinned 2.41.1 tarball over it, and the Grove Tart copy is re-made from 2.41.1

### Requirement: I5 A worker asks again for its image login

A worker's Grove Tart shim SHALL ask the control plane for the registry login before a pull, or a
clone from a registry, and SHALL hand it to that one tart in its environment only, never in an
argument, a file or a log. With no answer tart SHALL get the environment the shim was given. No
other tart command SHALL ask.

- Formal: none (a branch in a shell script; the test runs it with a fake tart and a fake grove)
- Verify: test TestGroveTartShim_FetchesTheImageLoginForAPull
- Verify: test TestGroveTartShim_KeepsTheLoginOffDisk
- Implementation: internal/install/tartheadless.go
- Implementation: internal/install/worker.go
- Implementation: internal/install/doctor.go
- Test-source: internal/install/tartshim_test.go

#### Scenario: The request at start failed

- **WHEN** a worker whose wrapper got no login clones an image from the registry
- **THEN** the shim asks again and that clone has the login

### Requirement: I6 An update restarts the Orchard worker only for a change it needs

A worker's install SHALL replace a stale Grove Tart shim by rename, without rebuilding the Grove
Tart copy or restarting the Orchard worker. A re-run with no `--server` SHALL keep the server URL
the worker was installed with. The root script for its daemons SHALL reload only those that are not
installed as rendered, loaded and current.

- Formal: none (file and argument comparisons in one install run, with no state to model; the tests drive the steps through the fake runner)
- Verify: test TestTartHeadlessStep_StaleShimRestartsNothing
- Verify: test TestTartHeadlessStep_ANewTartStillRebuildsAndRestarts
- Verify: test TestWorkerPlan_ReinstallKeepsTheInstalledServerURL
- Verify: test TestInstalledServerURL_IgnoresAnotherUsersDaemon
- Verify: test TestWorkerDaemonsRootScript_LeavesACurrentWorkerRunning
- Implementation: internal/install/tartheadless.go
- Implementation: internal/install/common.go
- Implementation: internal/install/daemon.go
- Test-source: internal/install/update_restart_test.go

#### Scenario: A newer grove renders a different shim

- **WHEN** an update's install finds the Grove Tart copy sound and only the shim different
- **THEN** it rewrites the shim and signals no process

### Requirement: I7 What a worker does on its own waits for the jobs on its Mac

The control plane SHALL tell a bound worker's broker whether a job is running or being set up on its
Mac, and leave that out when it can't tell. An update the broker makes on its own SHALL wait until
none does, for at most two hours, and a Tailscale update it was asked for for at most 24 hours. An
answer that leaves it out SHALL NOT replace an earlier word. With no word, or one older than two
minutes, the broker SHALL wait only until it holds no credential entry. An unattended re-install SHALL keep the grove program the
broker was installed with, unless the user has their own copy.

- Formal: none (a comparison of one report against a clock; the tests drive the gate with a fake clock and the handler with a fake queue)
- Verify: test TestBrokerEntries_SayWhetherAJobRunsOnTheWorker
- Verify: test TestIdleGateWaitsForJobsAtMostTwoHours
- Verify: test TestIdleGateBelievesTheControlPlaneOverCredentials
- Verify: test TestIdleGateFallsBackToCredentials
- Verify: test TestIdleGateKeepsTheLastWordUntilItRunsOut
- Verify: test TestJobsRunningWhileAnotherPollIsReading
- Verify: test TestBrokerFetchHearsWhetherJobsRunHere
- Verify: test TestNothingToDoStartsNoWait
- Verify: test TestWorkerPlan_UnattendedReinstallKeepsTheInstalledGrove
- Implementation: internal/server/handlers_jobsrunning.go
- Implementation: internal/cli/idle_gate.go
- Implementation: internal/cli/self_update_loop.go
- Implementation: internal/install/daemon.go
- Test-source: internal/server/handlers_jobsrunning_test.go
- Test-source: internal/cli/idle_gate_test.go
- Test-source: internal/install/update_restart_test.go

#### Scenario: A job that holds no credential

- **WHEN** a release appears while a job with no credential runs on a worker's Mac
- **THEN** the broker installs it once the job has ended, or two hours later

### Requirement: I8 An operator unlocks a worker's keychain from the command line

`grove worker unlock-keychain <worker>` SHALL take the worker user's login password only from a
prompt that does not echo it, or as one line on stdin with `--password-stdin`, never from argv, a
flag value or the environment, SHALL send it only in the body of POST /workers/{name}/unlock-keychain,
and SHALL then report what that worker's broker said of its keychain after the send: unlocked, a
failed unlock as an error, or still waiting.

- Formal: none (one request and a bounded poll of a status word; the tests drive the reader, the wait and the report)
- Verify: test TestReadUnlockPassword_StdinIsOneLineKeptExactly
- Verify: test TestWaitForUnlock_StopsOnceTheBrokerReportsAfterTheSend
- Verify: test TestReportUnlock_AWrongPasswordFails
- Implementation: internal/cli/worker_unlock.go
- Test-source: internal/cli/worker_unlock_test.go

#### Scenario: A Mac rebooted and its macOS VM can't boot

- **WHEN** the operator runs `grove worker unlock-keychain studio` and types the password
- **THEN** the command waits for studio's broker and prints Unlocked once it reports the keychain unlocked

### Requirement: I9 A finished sealed or private job's log can still be read

The control plane's own Nomad client SHALL keep its newest finished jobs' logs whatever the disk use,
bounded by their number. `grove serve` SHALL give a client an older grove set up the same settings while
no sealed or private job runs, SHALL change nothing else in its config, and SHALL put the old config back
when the client does not come up healthy. A log Nomad has deleted SHALL be reported as gone, never as an
empty one.

- Formal: quint spec/quint/joblogs.qnt safe main=joblogsFixed
- Formal: quint spec/quint/joblogs.qnt safe main=joblogsUngated expect=fails
- Formal: quint spec/quint/joblogs.qnt newestLogsAlwaysKept main=joblogsBefore expect=fails
- Formal: quint spec/quint/joblogs.qnt neverCalledEmpty main=joblogsBefore expect=fails
- Formal: quint spec/quint/joblogs.qnt noJobCut main=joblogsUngated expect=fails
- Verify: test TestRenderNomadSandboxClientConfig
- Verify: test TestHealNomadSandboxClient_KeepsFinishedJobsLogs
- Verify: test TestHealNomadSandboxClient_PutsTheOldConfigBack
- Verify: test TestHealNomadSandboxClient_LeavesOthersAlone
- Verify: test TestLogs_ADeletedLogIsNotAnEmptyOne
- Verify: test TestJobLogs_ADeletedLogIsGone
- Implementation: internal/install/nomadclientheal.go
- Implementation: internal/install/render.go
- Implementation: internal/cli/serve_controller_heal.go
- Implementation: internal/dispatch/service.go
- Implementation: internal/server/handlers_jobs.go
- Test-source: internal/install/nomadclientheal_test.go
- Test-source: internal/install/render_test.go
- Test-source: internal/dispatch/service_test.go
- Test-source: internal/server/handlers_jobs_test.go

#### Scenario: A private job ends on a Mac whose disk is 87% full

- **WHEN** Nomad's default limit of 80% would delete the job's log 66 ms after it ended
- **THEN** the log stays, and the caller reads the sealed answer from it

### Requirement: I10 A shared VM keeps ended jobs' logs

A shared VM's Nomad client SHALL keep the newest ended jobs' logs until the VM's disk is 95% full, not
Nomad's default 80%, which a VM's image and caches can pass on their own. A job that ends SHALL leave
only its `./artifacts` and its log in its allocation: its checkout, build output and temp files SHALL be
deleted, also when another job starts in the VM meanwhile, and that SHALL NOT change the job's exit code.

- Formal: quint spec/quint/vmlogs.qnt safe main=vmlogsFixed
- Formal: quint spec/quint/vmlogs.qnt safe main=vmlogsBefore expect=fails
- Formal: quint spec/quint/vmlogs.qnt newestLogsKept main=vmlogsBefore expect=fails
- Formal: quint spec/quint/vmlogs.qnt newestLogsKept main=vmlogsOnlyThreshold expect=fails
- Formal: quint spec/quint/vmlogs.qnt newestLogsKept main=vmlogsOnlyCleaned expect=fails
- Verify: test TestBuildStartupScript_KeepsEndedJobsLogs
- Verify: test TestAnEndedJobLeavesOnlyItsArtifacts
- Verify: test TestAJobStartingDoesNotCutAnotherJobsCleanupShort
- Verify: test TestStreamLogsToStdout_SaysALogIsGone
- Implementation: internal/fleet/scripts.go
- Implementation: nomad/jobs/build.nomad.hcl
- Implementation: nomad/jobs/agent.nomad.hcl
- Implementation: nomad/jobs/shell.nomad.hcl
- Implementation: internal/cli/logs.go
- Implementation: internal/apiclient/apiclient.go
- Test-source: internal/fleet/scripts_test.go
- Test-source: nomad/jobs/macjobs_test.go
- Test-source: internal/cli/logs_test.go

#### Scenario: A test job ends on a Linux VM whose image fills 82% of its disk

- **WHEN** the job ends and somebody runs `grove logs` ten minutes later
- **THEN** they read the job's log
