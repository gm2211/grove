package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHistoricalOutputQuarantinePreservesHealthRecords(t *testing.T) {
	svc := newTestService(t, &fakeNomad{}).(*service)
	secret := "synthetic-output-marker"
	original := Job{Fallback: &Fallback{From: "pool-1", To: "pool-2", Reason: secret}, ID: "historical", Status: StatusSuccess,
		Request:   JobRequest{Credentials: []Credential{{Token: secret}}},
		Artifacts: []Artifact{{Path: secret, URL: secret}}, Meta: map[string]string{"message": secret},
		FailureReason: &secret, PendingReason: secret, Signal: &secret,
		Attempts:  []Attempt{{VM: "vm-1", VMUID: "uid-1", Worker: "worker-1", Outcome: AttemptLost, Reason: secret}},
		Evictions: []Eviction{{Worker: "worker-1", Reason: secret}},
	}
	if err := svc.store.put(&record{Job: original}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Get(context.Background(), original.ID)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := svc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range append(listed, *got) {
		b, err := json.Marshal(job)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), secret) {
			t.Fatal("historical output leaked through job metadata")
		}
		if len(job.Attempts) != 1 || job.Attempts[0].VMUID != "uid-1" || job.Attempts[0].Outcome != AttemptLost {
			t.Fatal("typed health record was lost")
		}
	}
	rec, _ := svc.store.get(original.ID)
	if rec.Attempts[0].Reason != secret || original.Evictions[0].Reason != secret {
		t.Fatal("reader mutated stored records")
	}
}
