package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stubbed writes a copy of script with each fixed path replaced, plus fake commands in fake/, and
// returns the copy's path, the fake directory and the temporary root.
func stubbed(t *testing.T, script string, paths map[string]string, fakes map[string]string) (string, string, string) {
	t.Helper()
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	text := string(body)
	for from, to := range paths {
		if !strings.Contains(text, from) {
			t.Fatalf("%s no longer mentions %s; update the test", script, from)
		}
		text = strings.ReplaceAll(text, from, strings.ReplaceAll(to, "$ROOT", root))
	}
	copyPath := filepath.Join(root, filepath.Base(script))
	writeFile(t, root, filepath.Base(script), text)
	for name, fake := range fakes {
		writeFile(t, root, filepath.Join("fake", name), fake)
	}
	return copyPath, filepath.Join(root, "fake"), root
}

// The Linux worker's boot unit registers Rosetta for x86_64 ELF binaries with the exact
// registration string Apple documents (magic and mask as literal \xNN escapes, which binfmt_misc
// decodes itself), and a VM started without the Rosetta share still boots.
func TestRosettaBinfmt_RegistersTheDocumentedMagicOnlyWithTheShare(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	const want = `:rosetta:M::\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00:` +
		`\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff:$ROOT/mnt/rosetta/rosetta:OCF` + "\n"
	for _, share := range []bool{true, false} {
		mount := "#!/bin/sh\nexit 0\n"
		if !share {
			mount = "#!/bin/sh\nexit 32\n"
		}
		script, fake, root := stubbed(t, "../images/linux-worker/files/rosetta-binfmt.sh",
			map[string]string{"/proc/sys/fs/binfmt_misc": "$ROOT/binfmt_misc", "MOUNT_POINT=/mnt/rosetta": "MOUNT_POINT=$ROOT/mnt/rosetta"},
			map[string]string{
				"mountpoint": "#!/bin/sh\nexit 1\n",
				"mount":      mount,
				"modprobe":   "#!/bin/sh\nexit 0\n",
			})
		if share {
			writeFile(t, root, "mnt/rosetta/rosetta", "#!/bin/sh\n")
		}
		if err := os.MkdirAll(filepath.Join(root, "binfmt_misc"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("share=%v: rosetta-binfmt.sh failed: %v\n%s", share, err, out)
		}
		got, err := os.ReadFile(filepath.Join(root, "binfmt_misc", "register"))
		switch {
		case share && err != nil:
			t.Fatalf("with the share, nothing was registered: %v", err)
		case share && string(got) != strings.ReplaceAll(want, "$ROOT", root):
			t.Fatalf("registered\n%q\nwant\n%q", got, strings.ReplaceAll(want, "$ROOT", root))
		case !share && err == nil:
			t.Fatalf("without the share, it still registered %q", got)
		}
	}
}

// The macOS image build accepts its Nomad only when a raw_exec job ran to completion on it and
// printed the marker, not because an agent process started.
func TestVerifyNomad_AcceptsOnlyAJobThatRanAndPrintedTheMarker(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	for _, tc := range []struct {
		name, log string
		pass      bool
	}{
		{"marker printed", "GROVE_IMAGE_NOMAD_OK\n", true},
		{"other output", "something else\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script, fake, _ := stubbed(t, "../images/macos-worker/scripts/verify-nomad.sh",
				map[string]string{
					"export PATH=/usr/local/bin:/opt/homebrew/bin:/opt/homebrew/sbin:/usr/bin:/bin:/usr/sbin:/sbin": "export PATH=$ROOT/fake:$PATH",
					"mktemp -d /tmp/grove-nomad-acceptance.XXXXXX":                                                    "mktemp -d $ROOT/acceptance.XXXXXX",
				},
				map[string]string{
					"sudo":   "#!/bin/sh\n[ \"$1\" = -n ] && shift\nexec \"$@\"\n",
					"sysctl": "#!/bin/sh\necho 4\n",
					"sleep":  "#!/bin/sh\nexit 0\n",
					"curl": "#!/bin/sh\nfor a; do url=$a; done\ncase $url in\n" +
						"*/v1/nodes) echo '[{\"Status\":\"ready\"}]' ;;\n" +
						"*/allocations) echo '[{\"ID\":\"a1\"}]' ;;\n" +
						"*/v1/allocation/a1) echo '{\"ClientStatus\":\"complete\",\"TaskStates\":{\"check\":{\"Events\":[{\"Type\":\"Terminated\",\"ExitCode\":0}]}}}' ;;\n" +
						"*) exit 22 ;;\nesac\n",
					"nomad": "#!/bin/sh\ncase \"$1 $2\" in\n\"agent -dev\") exit 0 ;;\n\"alloc logs\") printf '" +
						strings.ReplaceAll(tc.log, "\n", `\n`) + "' ;;\nesac\nexit 0\n",
				})
			cmd := exec.Command("bash", script)
			cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			passed := err == nil && strings.Contains(string(out), "GROVE_IMAGE_NOMAD_ACCEPTANCE_PASSED")
			if passed != tc.pass {
				t.Fatalf("accepted = %v, want %v (err %v):\n%s", passed, tc.pass, err, out)
			}
		})
	}
}
