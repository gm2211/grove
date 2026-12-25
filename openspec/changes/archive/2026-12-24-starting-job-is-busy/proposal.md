# A job still being set up counts as busy

A ready node counted as busy only while an allocation ran, so between Nomad placing a job and
starting it the fleet and the autoscaler could replace or remove the VM. F6 now says such a VM runs a
job, checks it with `TestVMLoads_DownNodeWithLiveAllocIsBusy`, and binds the autoscaler, which reads
the same answer.
