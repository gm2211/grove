package sandbox

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestUntrustedOutputNeverFetched(t *testing.T) {
	h := newHarness(t)
	h.vm.logs = []fakeLog{{at: time.Now(), text: "synthetic-output-marker"}}
	req := shellRequest()
	req.Kind = KindBuild
	req.ArtifactPrefix = "jobs/test/"
	if code := h.runner.Run(context.Background(), req); code != 0 {
		t.Fatalf("run failed: %d", code)
	}
	if h.stdout.Len() != 0 || strings.Contains(h.stderr.String(), "synthetic-output-marker") || len(h.uploader.objects) != 0 {
		t.Fatal("output escaped quarantine")
	}
	for _, cmd := range h.vm.commands {
		if strings.Contains(cmd, "docker logs") || strings.Contains(cmd, ":/workspace/artifacts") {
			t.Fatal("output was fetched from the VM")
		}
		if strings.Contains(cmd, "docker create") && !strings.Contains(cmd, "--log-driver none") {
			t.Fatal("Docker persisted output")
		}
	}
}

func TestRemoteDiagnosticErrorIsWithheld(t *testing.T) {
	h := newHarness(t)
	h.runner.say("remote operation failed: %v", errors.New("synthetic-output-marker"))
	if strings.Contains(h.stderr.String(), "synthetic-output-marker") || strings.Contains(h.runner.lastMessage(), "synthetic-output-marker") {
		t.Fatal("diagnostic leaked remote bytes")
	}
}

func TestGuestControlReplyRejectsOversizeStream(t *testing.T) {
	var sink = guestReply{limit: 64}
	if _, err := io.WriteString(&sink, "running 0"); err != nil {
		t.Fatal(err)
	}
	// Hide WriterTo so io.Copy would take a destination ReaderFrom shortcut.
	src := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", 1<<20))}
	if _, err := io.Copy(&sink, src); err == nil || sink.String() != "running 0" {
		t.Fatal("accepted or retained an oversized guest response")
	}
}
