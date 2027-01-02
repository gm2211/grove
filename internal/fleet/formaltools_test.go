package fleet

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/images/formal-tools"
)

// A shared macOS VM updates Specify's tools after it found the broker it downloads through and
// before Nomad can take a job. A Linux VM's jobs have them in their container image, and a sealed
// VM has no broker.
func TestFormalTools_UpdatedBeforeNomadRestarts(t *testing.T) {
	script := buildStartupScript(Pool{Name: "macos"}, "mac1", "macos-mac1-0", Options{})
	broker := strings.Index(script, "# --- credential broker ---")
	tools := strings.Index(script, "# --- Specify and its tools ---")
	nomad := strings.LastIndex(script, "launchctl kickstart -k system/com.grove.nomad")
	if broker < 0 || tools < broker || nomad < tools {
		t.Fatalf("broker at %d, tools at %d, Nomad restart at %d; want them in that order", broker, tools, nomad)
	}
	if again := buildStartupScript(Pool{Name: "macos"}, "mac1", "macos-mac1-0", Options{}); again != script {
		t.Fatal("the script differs between two renderings, so every reconcile would rebuild the VM")
	}
	for name, pool := range map[string]Pool{
		"linux":  {Name: "linux"},
		"sealed": {Name: "sealed-macos", OS: "macos", Network: NetworkIsolated},
	} {
		if strings.Contains(buildStartupScript(pool, "mac1", "vm", Options{}), "Specify and its tools") {
			t.Errorf("%s pool's script updates the tools", name)
		}
	}
}

// The script unpacks the embedded installer as it is in images/formal-tools, runs it through the
// broker with the broker's certificate trusted, survives its failure, and leaves an image without the tools alone.
func TestFormalTools_ScriptRunsTheEmbeddedInstaller(t *testing.T) {
	for _, tool := range []string{"bash", "perl", "tar", "base64", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	// Stands in for a host the broker answers for with a certificate of its own CA.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("a tool"))
	}))
	defer server.Close()
	want, err := formaltools.Files.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		has, fail bool
		noBroker  bool
	}{
		{name: "updates", has: true},
		{name: "failure is not fatal", has: true, fail: true},
		{name: "image without the tools"},
		{name: "no broker", has: true, noBroker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ca := base64.StdEncoding.EncodeToString(server.Certificate().Raw)
			if tc.noBroker {
				ca = "''"
			}
			if tc.has {
				if err := os.MkdirAll(filepath.Join(dir, "root/specify"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			exit := "0"
			if tc.fail {
				exit = "1"
			}
			fake := filepath.Join(dir, "bash")
			body := "#!/bin/sh\ncp \"$1\" " + dir + "/ran\necho \"$2 $https_proxy\" >" + dir + "/args\n" +
				"curl -fsS --noproxy '*' " + server.URL + " >" + dir + "/downloaded\ncp \"$NODE_EXTRA_CA_CERTS\" " + dir + "/node-ca\nexit " + exit + "\n"
			if err := os.WriteFile(fake, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer(macosFormalToolsRoot, dir+"/root", "/bin/bash", fake).Replace(macosFormalToolsScript())
			cmd := guestCmd(t, "", "-c", "set -eu\ngrove_priv() { \"$@\"; }\ngrove_gateway=192.168.64.1\ngrove_broker_ca="+ca+"\n"+script+"\necho reached-nomad")
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "reached-nomad") {
				t.Fatalf("%v\n%s", err, out)
			}
			ran, err := os.ReadFile(filepath.Join(dir, "ran"))
			if !tc.has || tc.noBroker {
				if err == nil {
					t.Fatal("the installer ran with no tools in the image, or no broker to download through")
				}
				return
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "downloaded")); string(got) != "a tool" {
				t.Errorf("a download the broker answers with its own certificate failed:\n%s", out)
			}
			nodeCA, _ := os.ReadFile(filepath.Join(dir, "node-ca"))
			if !strings.Contains(strings.ReplaceAll(string(nodeCA), "\n", ""), ca) {
				t.Error("npm isn't told to trust the broker's certificate")
			}
			if string(ran) != string(want) {
				t.Fatalf("ran another installer than images/formal-tools/install.sh:\n%s", out)
			}
			if args, _ := os.ReadFile(filepath.Join(dir, "args")); string(args) != "all http://192.168.64.1:3128\n" {
				t.Errorf("installer got %q", args)
			}
			if tc.fail != strings.Contains(string(out), "keeps the ones in its image") {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}
