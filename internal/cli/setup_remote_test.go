package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf16"
)

func remoteStatusFixture(t *testing.T) *remoteStatus {
	t.Helper()
	var st remoteStatus
	raw := `{"Peer":{
	  "a":{"DNSName":"g-windows.tail4bb5af.ts.net.","HostName":"DESKTOP-R7OITPF","OS":"windows","TailscaleIPs":["100.94.84.31","fd7a::1"],"Online":true},
	  "b":{"DNSName":"studio.tail4bb5af.ts.net.","HostName":"Studio","OS":"macOS","TailscaleIPs":["100.64.0.2"],"Online":true},
	  "c":{"DNSName":"old-pc.tail4bb5af.ts.net.","HostName":"old","OS":"windows","TailscaleIPs":["100.64.0.9"],"Online":false}}}`
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	return &st
}

func TestFindRemotePeer(t *testing.T) {
	st := remoteStatusFixture(t)
	for _, q := range []string{"g-windows", "g-windows.tail4bb5af.ts.net", "desktop-r7oitpf", "100.94.84.31"} {
		p, err := findRemotePeer(st, q)
		if err != nil || p.IP != "100.94.84.31" || p.Name != "g-windows" || p.OS != "windows" {
			t.Errorf("%s: %+v %v", q, p, err)
		}
	}
	if _, err := findRemotePeer(st, "nope"); err == nil {
		t.Error("unknown host found")
	}
	if _, err := findRemotePeer(st, "old-pc"); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("offline: %v", err)
	}
}

func TestEncodedCommandIsUTF16LEBase64(t *testing.T) {
	src := "$GroveServer = 'http://x'\nexit 0 # ü"
	b, err := base64.StdEncoding.DecodeString(encodedCommand(src))
	if err != nil || len(b)%2 != 0 {
		t.Fatal(err)
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	if got := string(utf16.Decode(u)); got != src {
		t.Fatalf("round trip %q", got)
	}
	if psQuote("it's") != "'it''s'" {
		t.Fatal("psQuote")
	}
}

// The Mac approves only a GPU node join that came from the PC's own tailnet address.
func TestRemoteApproverChecksTheRequest(t *testing.T) {
	approved := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer op" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/join/pending":
			w.Write([]byte(`[{"code":"GOOD1234","name":"g-windows","tailnetIp":"100.94.84.31","gpuNode":true},
			  {"code":"EVIL1234","name":"g-windows","tailnetIp":"100.64.0.66","gpuNode":true},
			  {"code":"MAC12345","name":"g-windows","tailnetIp":"100.94.84.31"}]`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/join/approve/"):
			approved = strings.TrimPrefix(r.URL.Path, "/api/v1/join/approve/")
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	var out bytes.Buffer
	approve := remoteApprover(srv.URL, "op", remotePeer{Name: "g-windows", IP: "100.94.84.31"}, &out)
	for _, bad := range []string{"EVIL1234", "MAC12345", "NONE0000"} {
		if err := approve(context.Background(), bad); err == nil || approved != "" {
			t.Fatalf("%s approved (%v)", bad, err)
		}
	}
	if err := approve(context.Background(), "GOOD1234"); err != nil || approved != "GOOD1234" {
		t.Fatalf("good: %v %q", err, approved)
	}
}
