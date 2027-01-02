package install

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// The Studio, 2026-12-24: grove's own Tart was 2.37.0 and Homebrew was an admin's, so every VM
// failed at launch on `--no-usb-accessories`, and the tart step was satisfied because a Tart was
// there at all. An old Tart now fails the check and is replaced by the pinned release.
func TestTartStep_UpdatesAnOldTartWhenHomebrewIsForeign(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	dest := groveManagedTartApp(opts)
	makeTartBundle(t, dest)
	if err := linkManagedTart(opts); err != nil {
		t.Fatal(err)
	}
	fr := NewFakeRunner()
	scriptForeignBrew(fr)
	fr.Script("brew --prefix tart", FakeResult{Stdout: "/fake-brew/opt/tart\n"})
	scriptTartBundle(fr, resolvedPath(dest), "2.37.0")
	d := scriptTartTarball(fr, opts)
	scriptTartBundle(fr, dest+".extract/tart.app", TartVersion)

	step := tartStep(tarFakeRunner{fr, t}, opts, io.Discard)
	if ok, _ := step.Check(context.Background()); ok {
		t.Fatal("Tart 2.37.0 satisfied the tart step")
	}
	if err := step.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(downloadDir(opts), d.File)
	if !fr.CalledWith("curl -fsSL --proto =https --tlsv1.2 -o " + staged + " " + d.URL) {
		t.Errorf("did not fetch the pinned release; calls: %v", fr.Calls)
	}
	for _, c := range fr.Calls {
		if c.Name == "brew" && len(c.Args) > 0 && (c.Args[0] == "upgrade" || c.Args[0] == "install") {
			t.Errorf("ran %s on another user's Homebrew", c)
		}
	}
	scriptTartBundle(fr, resolvedPath(dest), TartVersion)
	if ok, _ := step.Check(context.Background()); !ok {
		t.Error("tart step not satisfied after the update")
	}
}

func TestTartStep_UpgradesTheUsersOwnHomebrewTart(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	brewApp := makeTartBundle(t, filepath.Join(home, "brew", "opt", "tart", "libexec", "tart.app"))
	opts = tartOnPath(opts, filepath.Join(brewApp, "Contents", "MacOS", "tart"))
	fr := NewFakeRunner()
	fr.Script("brew --prefix tart", FakeResult{Stdout: filepath.Join(home, "brew", "opt", "tart") + "\n"})
	scriptTartBundle(fr, brewApp, "2.38.0")
	scriptTartTarball(fr, opts)
	scriptTartBundle(fr, groveManagedTartApp(opts)+".extract/tart.app", TartVersion)

	step := tartStep(tarFakeRunner{fr, t}, opts, io.Discard)
	if ok, _ := step.Check(context.Background()); ok {
		t.Fatal("Tart 2.38.0 satisfied the tart step")
	}
	if err := step.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !fr.CalledWith("brew upgrade tart") {
		t.Errorf("did not upgrade Homebrew's Tart; calls: %v", fr.Calls)
	}
	// The fake's Homebrew stays at 2.38.0, so the step falls back to the pinned release.
	if !isRegularFile(groveManagedTartExecutable(opts)) {
		t.Error("an upgrade that left Tart old did not fall back to the pinned release")
	}
}

func TestTartStep_LeavesACurrentTartAlone(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	dest := groveManagedTartApp(opts)
	makeTartBundle(t, dest)
	fr := NewFakeRunner()
	scriptForeignBrew(fr)
	scriptTartBundle(fr, resolvedPath(dest), "2.43.0")
	step := tartStep(fr, opts, io.Discard)
	if ok, _ := step.Check(context.Background()); !ok {
		t.Fatal("Tart 2.43.0 failed the tart step")
	}
	if err := step.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range fr.Calls {
		if c.Name == "curl" || c.Name == "brew" && len(c.Args) > 0 && c.Args[0] != "--prefix" {
			t.Errorf("ran %s for a current Tart", c)
		}
	}
}

// An admin's old Homebrew Tart beside grove's newer install: the copy is made from the newer one.
func TestInstalledTartSource_PicksTheNewestTart(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	managed := makeTartBundle(t, groveManagedTartApp(opts))
	brewApp := makeTartBundle(t, filepath.Join(home, "brew", "opt", "tart", "libexec", "tart.app"))
	r := NewFakeRunner()
	r.Script("brew --prefix tart", FakeResult{Stdout: filepath.Join(home, "brew", "opt", "tart") + "\n"})
	scriptTartBundle(r, brewApp, "2.37.0")
	scriptTartBundle(r, managed, TartVersion)
	src, err := installedTartSource(context.Background(), r, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	if src.App != managed || src.Version != TartVersion {
		t.Errorf("source = %s %s, want %s %s", src.App, src.Version, managed, TartVersion)
	}
}

func TestCheckTart_FlagsAnOldTart(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	dest := groveManagedTartApp(opts)
	makeTartBundle(t, dest)
	opts = tartOnPath(opts, groveManagedTartExecutable(opts))
	r := NewFakeRunner()
	r.Script("brew --prefix tart", FakeResult{Stdout: "\n"})
	scriptTartBundle(r, resolvedPath(dest), "2.37.0")
	res := checkTart(context.Background(), r, opts)
	if res[0].OK || !strings.Contains(res[0].Detail, "2.37.0") {
		t.Errorf("tart check = %+v, want a failure naming 2.37.0", res[0])
	}
	scriptTartBundle(r, resolvedPath(dest), "2.43.0")
	if res := checkTart(context.Background(), r, opts); !res[0].OK {
		t.Errorf("tart check = %+v for 2.43.0", res[0])
	}
}
