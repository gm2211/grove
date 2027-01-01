## ADDED Requirements

### Requirement: I12 A worker's VMs stay in the folder chosen for them

A worker Mac SHALL keep its VMs and images in the folder recorded as `worker.vmStorage`, or in
`~/.tart` when there is none, and its Grove Tart shim SHALL be the only thing that hands Tart that
folder. While the folder is missing or can't be written the worker SHALL NOT start, and grove SHALL
NOT create it or use another in its place. `grove worker storage` SHALL accept only a folder this user
owns on an APFS volume, SHALL change it only once no VM runs on the Mac, and SHALL end a snooze it
started whatever happens.

- Verify: test TestVMStorage_ShimHandsTartTheChosenFolder
- Verify: test TestVMStorage_MissingDriveIsRefusedNeverReplaced
- Verify: test TestVMStorage_TheStartCheckSaysWhetherTheWorkerCanWrite
- Verify: test TestVMStorage_WrapperStopsOnlyWithoutTheFolder
- Verify: test TestVMStorage_BadConfigNeverMeansTheDefaultPlace
- Verify: test TestPrepareVMStorage_NeedsAnAPFSFolderOfThisUser
- Verify: test TestMoveWorkerStorage
- Implementation: internal/install/vmstorage.go
- Implementation: internal/install/tartheadless.go
- Implementation: internal/install/worker.go
- Implementation: internal/install/doctor.go
- Implementation: internal/cli/worker_storage.go
- Implementation: internal/cli/config.go
- Implementation: internal/config/config.go
- Test-source: internal/install/vmstorage_test.go
- Test-source: internal/cli/worker_storage_test.go

#### Scenario: The external drive is not connected after a reboot

- **WHEN** a worker whose VMs are kept on /Volumes/Fast starts while that drive is missing
- **THEN** it exits without offering work, nothing is written to the Mac's own disk, and it starts once the drive is back

#### Scenario: The folder is changed while a job runs

- **WHEN** an operator runs `grove worker storage /Volumes/Fast/grove-vms` while a VM runs a job
- **THEN** the worker is snoozed, the folder changes only after the job's VM is gone, and the worker is woken
