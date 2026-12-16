package sandbox

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Slots caps how many jobs run at once in each sealed VM. Nomad can't do it, since the VMs run no
// Nomad client: every `grove sandbox run` on the control plane instead holds an exclusive lock on
// one of a VM's slot files for as long as its job runs. The kernel drops a lock when its process
// exits, however it exits, so a crashed runner never strands a slot.
type Slots struct {
	// Dir holds the lock files, one per VM and slot (<vm>.<n>.lock).
	Dir string
	// PerVM is how many jobs one VM runs at once; ignored for compatibility: sealed VMs always admit one job.
	PerVM int
}

// Slot is a held slot in one VM.
type Slot struct {
	VM   string
	file *os.File
}

// Release frees the slot.
func (s *Slot) Release() {
	if s != nil && s.file != nil {
		unlockFile(s.file)
		s.file.Close()
		s.file = nil
	}
}

// TryAcquire takes a free slot in the VM among vms that has the most of them, spreading jobs
// across a pool's VMs. It returns nil when every slot is taken.
func (s Slots) TryAcquire(vms []string) (*Slot, error) {
	perVM := 1
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("slot directory: %w", err)
	}

	held := make(map[string][]*os.File, len(vms))
	releaseAll := func() {
		for _, files := range held {
			for _, f := range files {
				unlockFile(f)
				f.Close()
			}
		}
	}

	best := ""
	for _, vm := range slices.Sorted(slices.Values(vms)) {
		for n := range perVM {
			f, err := os.OpenFile(filepath.Join(s.Dir, fmt.Sprintf("%s.%d.lock", vm, n)), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				releaseAll()
				return nil, fmt.Errorf("slot file: %w", err)
			}
			ok, err := tryLockFile(f)
			if err != nil || !ok {
				f.Close()
				if err != nil {
					releaseAll()
					return nil, fmt.Errorf("lock slot file: %w", err)
				}
				continue
			}
			held[vm] = append(held[vm], f)
		}
		if len(held[vm]) > len(held[best]) {
			best = vm
		}
	}
	if best == "" {
		releaseAll()
		return nil, nil
	}

	keep := held[best][0]
	held[best] = held[best][1:]
	releaseAll()
	return &Slot{VM: best, file: keep}, nil
}

// Free counts the free slots among vms' slots, without taking any.
func (s Slots) Free(vms []string) (int, error) {
	perVM := 1
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return 0, fmt.Errorf("slot directory: %w", err)
	}
	free := 0
	for _, vm := range vms {
		for n := range perVM {
			f, err := os.OpenFile(filepath.Join(s.Dir, fmt.Sprintf("%s.%d.lock", vm, n)), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return 0, fmt.Errorf("slot file: %w", err)
			}
			ok, err := tryLockFile(f)
			if ok {
				free++
				unlockFile(f)
			}
			f.Close()
			if err != nil {
				return 0, fmt.Errorf("lock slot file: %w", err)
			}
		}
	}
	return free, nil
}

// claim permanently consumes a VM identity before any workload setup. Unlike the
// slot lock this record survives runner death, guest reboot, and guest disk changes.
// Callers hold the VM's slot while claiming; EEXIST is also atomic across processes.
func (s Slots) claim(uid string) (bool, error) {
	if uid == "" {
		return false, fmt.Errorf("cannot claim a VM without a UID")
	}
	name := filepath.Join(s.Dir, fmt.Sprintf("spent-%x", sha256.Sum256([]byte(uid))))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim VM: %w", err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return false, fmt.Errorf("sync VM claim: %w", err)
	}
	dir, err := os.Open(s.Dir)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return false, fmt.Errorf("sync VM claim directory: %w", err)
	}
	return true, nil
}
