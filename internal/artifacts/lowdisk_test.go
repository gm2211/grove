package artifacts

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeFree(t *testing.T, free func() int64) {
	t.Helper()
	old := freeSpace
	freeSpace = func(string) (int64, error) { return free(), nil }
	t.Cleanup(func() { freeSpace = old })
}

func TestPutRefusesWhatWouldTakeTheVolumeBelowMinFree(t *testing.T) {
	s, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.MinFree = 100 << 20
	fakeFree(t, func() int64 { return 150 << 20 })

	if err := s.Put(context.Background(), "jobs/a/small.txt", strings.NewReader("ok"), 2, ""); err != nil {
		t.Fatalf("a small upload with room: %v", err)
	}
	big := int64(60 << 20)
	err = s.Put(context.Background(), "jobs/a/big.bin", bytes.NewReader(make([]byte, big)), big, "")
	if !errors.Is(err, ErrLowDisk) {
		t.Fatalf("an upload that would leave 90 MiB of a 100 MiB floor: %v, want ErrLowDisk", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), "jobs", "a", "big.bin")); !os.IsNotExist(err) {
		t.Fatalf("the refused upload landed: %v", err)
	}
}

func TestPutStopsAnUploadOfUnknownSizeWhenTheDiskFillsUp(t *testing.T) {
	s, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.MinFree = 100 << 20
	free := int64(200 << 20)
	written := func() int64 {
		var n int64
		entries, _ := os.ReadDir(filepath.Join(s.Dir(), tmpDir))
		for _, e := range entries {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return n
	}
	fakeFree(t, func() int64 { return free - written() })

	size := int64(300 << 20)
	err = s.Put(context.Background(), "jobs/b/stream.bin", bytes.NewReader(make([]byte, size)), -1, "")
	if !errors.Is(err, ErrLowDisk) {
		t.Fatalf("an unknown-size upload past the floor: %v, want ErrLowDisk", err)
	}
	if n := written(); n != 0 {
		t.Fatalf("%d staged bytes left behind", n)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), "jobs", "b", "stream.bin")); !os.IsNotExist(err) {
		t.Fatalf("the stopped upload landed: %v", err)
	}
}
