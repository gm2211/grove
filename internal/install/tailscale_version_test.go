package install

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInspectTailscale_ReadsVariantVersionAndAutoUpdate(t *testing.T) {
	for name, c := range map[string]struct {
		exists map[string]bool
		id     string
		cli    string
		status string
		want   TailscaleInfo
	}{
		"standalone (the MacBook)": {
			exists: map[string]bool{TailscaleAppStoreBundle: true}, id: "io.tailscale.ipn.macsys\n", cli: tailscaleStandaloneBinary,
			status: `{"Version":"1.106.4-t88274021a-g0d21e28df","BackendState":"Running","Self":{"DNSName":"g-macbook-m5.tail1234.ts.net."},"ClientVersion":{"LatestVersion":"1.106.5"}}`,
			want:   TailscaleInfo{Variant: TailscaleStandalone, Version: "1.106.4", Node: "g-macbook-m5.tail1234.ts.net", BackendState: "Running", AutoUpdate: "on", ControlLatest: "1.106.5"},
		},
		"homebrew (the Studio)": {
			exists: map[string]bool{"/Library/LaunchDaemons/" + TailscaleHomebrewLabel + ".plist": true}, cli: "/opt/homebrew/bin/tailscale",
			status: `{"Version":"1.106.4-t495fc46e0","BackendState":"Running","Self":{"DNSName":"studio.tail1234.ts.net."},"ClientVersion":{"RunningLatest":true}}`,
			want:   TailscaleInfo{Variant: TailscaleHomebrew, Version: "1.106.4", Node: "studio.tail1234.ts.net", BackendState: "Running", AutoUpdate: "on"},
		},
		"app store": {
			exists: map[string]bool{TailscaleAppStoreBundle: true, tailscaleAppMASReceipt: true}, cli: "/usr/local/bin/tailscale",
			status: `{"Version":"1.106.4-x","BackendState":"Running","Self":{"DNSName":"m.ts.net."}}`,
			want:   TailscaleInfo{Variant: TailscaleAppStore, Version: "1.106.4", Node: "m.ts.net", BackendState: "Running", AutoUpdate: "on"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewFakeRunner()
			r.Script("/usr/bin/plutil -extract CFBundleIdentifier raw -o - "+tailscaleAppInfoPlist, FakeResult{Stdout: c.id})
			r.Script("/usr/bin/plutil -extract CFBundleShortVersionString raw -o - "+tailscaleAppInfoPlist, FakeResult{Stdout: "1.106.4\n"})
			r.Script(c.cli+" status --json --peers=false", FakeResult{Stdout: c.status})
			r.Script(c.cli+" debug prefs", FakeResult{Stdout: `{"AutoUpdate":{"Check":true,"Apply":true}}`})
			ti := tailscaleInspect{goos: "darwin", exists: func(p string) bool { return c.exists[p] }, cli: func() (string, error) { return c.cli, nil }}
			got, err := ti.inspect(context.Background(), r)
			if err != nil || got != c.want {
				t.Fatalf("inspect = %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
}

func TestLatestTailscale_ReadsTheIndexAndRefusesJunk(t *testing.T) {
	body := `{"Version":"1.106.5","MacZipsVersion":"1.106.5","TarballsVersion":"1.106.5"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	old := tailscalePkgsJSON
	defer func() { tailscalePkgsJSON = old }()
	tailscalePkgsJSON = srv.URL + "/?os="
	if v, err := LatestTailscale(context.Background(), "darwin"); err != nil || v != "1.106.5" {
		t.Fatalf("latest = %q, %v", v, err)
	}
	body = `{"Version":"1.106.5/../../evil"}`
	if _, err := LatestTailscale(context.Background(), "darwin"); err == nil {
		t.Fatal("accepted a version that is not a release")
	}
}

func TestTailscaleShortVersion(t *testing.T) {
	for in, want := range map[string]string{"1.106.4-t88274021a-g0d21e28df": "1.106.4", "1.106.4": "1.106.4", "": "", "garbage": ""} {
		if got := TailscaleShortVersion(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
