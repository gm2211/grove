package cli

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/scripts"
)

// `grove setup --remote <host>`: set up another machine on the tailnet from this one. Today that
// is a Windows PC with an NVIDIA card, made a GPU node (docs/GPU.md). Tailscale SSH has no Windows
// server, so this goes through Windows' own OpenSSH server, on the PC's tailnet address only. The
// password, if ssh asks for one, is typed into ssh's own prompt and never stored; with a key on
// this Mac, setup authorizes it on the PC so later runs ask for nothing.

var (
	setupRemote     string
	setupRemoteUser string
)

var _ = addSetupFlagHook(func(c *cobra.Command) {
	c.Flags().StringVar(&setupRemote, "remote", "", "set up another machine on your tailnet from here (a Windows PC with an NVIDIA card becomes a GPU node): its Tailscale name or address")
	c.Flags().StringVar(&setupRemoteUser, "remote-user", "", "the account to log in to on --remote (default: this account's name)")
})

func addSetupFlagHook(f func(*cobra.Command)) bool {
	setupFlagHooks = append(setupFlagHooks, f)
	return true
}

// remoteWindowsSSHLine is the one thing to run on the PC itself, once, from an administrator
// PowerShell, when its OpenSSH server is off: install and start it, and let only tailnet
// addresses reach it.
const remoteWindowsSSHLine = `Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0; Set-Service sshd -StartupType Automatic; Start-Service sshd; Set-NetFirewallRule -Name OpenSSH-Server-In-TCP -RemoteAddress 100.64.0.0/10`

type remotePeer struct {
	Name, IP, OS string
}

// findRemotePeer picks the online peer named host: its MagicDNS name, short name, host name or
// tailnet address.
// remoteStatus is the part of `tailscale status --json` --remote reads.
type remoteStatus struct {
	Peer map[string]struct {
		DNSName      string   `json:"DNSName"`
		HostName     string   `json:"HostName"`
		OS           string   `json:"OS"`
		TailscaleIPs []string `json:"TailscaleIPs"`
		Online       bool     `json:"Online"`
	} `json:"Peer"`
}

func findRemotePeer(st *remoteStatus, host string) (remotePeer, error) {
	want := strings.ToLower(strings.TrimSuffix(host, "."))
	var hits []remotePeer
	for _, p := range st.Peer {
		dns := strings.ToLower(strings.TrimSuffix(p.DNSName, "."))
		short := strings.SplitN(dns, ".", 2)[0]
		match := want == dns || want == short || strings.EqualFold(want, p.HostName)
		var v4 string
		for _, ip := range p.TailscaleIPs {
			if ip == want {
				match = true
			}
			if v4 == "" && net.ParseIP(ip) != nil && !strings.Contains(ip, ":") {
				v4 = ip
			}
		}
		if match && v4 != "" {
			name := short
			if name == "" {
				name = strings.ToLower(p.HostName)
			}
			hits = append(hits, remotePeer{Name: name, IP: v4, OS: strings.ToLower(p.OS)})
			if !p.Online {
				return remotePeer{}, fmt.Errorf("%s is offline on your tailnet; wake it, then run this again", name)
			}
		}
	}
	switch len(hits) {
	case 0:
		return remotePeer{}, fmt.Errorf("no machine called %q on your tailnet (`tailscale status` lists them)", host)
	case 1:
		return hits[0], nil
	default:
		return remotePeer{}, fmt.Errorf("%q names %d machines on your tailnet; use its full MagicDNS name or address", host, len(hits))
	}
}

func portOpen(ctx context.Context, ip string, port int) bool {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, fmt.Sprint(port)))
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// waitPort waits until ip:port answers (open) or stops answering (!open).
func waitPort(ctx context.Context, ip string, port int, open bool, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if portOpen(ctx, ip, port) == open {
			return true
		}
		if sleepCtx(ctx, 5*time.Second) != nil {
			return false
		}
	}
	return false
}

// encodedCommand is PowerShell's -EncodedCommand form of script (base64 of UTF-16LE), which needs
// no quoting through ssh or cmd.exe.
func encodedCommand(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// psQuote is a PowerShell single-quoted string.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

type remoteSSH struct {
	target string
	opts   []string
}

func newRemoteSSH(peer remotePeer, account string) (*remoteSSH, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &remoteSSH{
		target: account + "@" + peer.IP,
		opts: []string{
			// Over the tailnet the address is the peer WireGuard authenticated, so trusting the host
			// key on first use names the right machine.
			"-o", "StrictHostKeyChecking=accept-new",
			"-o", "ServerAliveInterval=30",
			// One login for every step: the first connection is shared by the rest.
			"-o", "ControlMaster=auto",
			"-o", "ControlPath=" + filepath.Join(dir, "grove-%C"),
			"-o", "ControlPersist=120",
		},
	}, nil
}

// powershell runs script on the PC (an administrator session), stdin to it, each output line to
// line. It returns the remote exit code.
func (r *remoteSSH) powershell(ctx context.Context, script string, stdin io.Reader, line func(string)) (int, error) {
	args := append(append([]string{}, r.opts...), r.target, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", encodedCommand(script))
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = stdin
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line(strings.TrimRight(sc.Text(), "\r"))
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

// psAuthorizeKey adds the public key on stdin to the PC's administrators_authorized_keys (the
// file Windows' sshd reads for an administrator), once.
const psAuthorizeKey = `$k = [Console]::In.ReadToEnd().Trim()
if ($k -notmatch '^(ssh-ed25519|ecdsa-sha2-nistp256|ssh-rsa) [A-Za-z0-9+/=]+') { exit 2 }
$f = Join-Path $env:ProgramData 'ssh\administrators_authorized_keys'
$have = @(); if (Test-Path $f) { $have = @(Get-Content $f) }
if ($have -notcontains $k) {
  Add-Content -Path $f -Value $k
  & icacls.exe $f /inheritance:r /grant 'Administrators:F' /grant 'SYSTEM:F' | Out-Null
}
`

// psUploadScript writes stdin to C:\ProgramData\grove\install-windows.ps1, in a folder only
// Administrators and SYSTEM may change.
const psUploadScript = `$d = Join-Path $env:ProgramData 'grove'
New-Item -ItemType Directory -Force -Path $d | Out-Null
& icacls.exe $d /inheritance:r /grant:r '*S-1-5-32-544:(OI)(CI)F' '*S-1-5-18:(OI)(CI)F' | Out-Null
[IO.File]::WriteAllText((Join-Path $d 'install-windows.ps1'), [Console]::In.ReadToEnd())
`

func runSetupRemote(cmd *cobra.Command) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	bin, err := install.FindTailscale(nil, nil)
	if err != nil {
		return err
	}
	raw, _, err := install.ExecRunner{}.Run(ctx, bin, "status", "--json")
	if err != nil {
		return fmt.Errorf("tailscale status: %w", err)
	}
	st := &remoteStatus{}
	if err := json.Unmarshal([]byte(raw), st); err != nil {
		return fmt.Errorf("tailscale status: %w", err)
	}
	peer, err := findRemotePeer(st, setupRemote)
	if err != nil {
		return err
	}
	if peer.OS != "" && peer.OS != "windows" {
		return fmt.Errorf("%s runs %s; --remote sets up Windows PCs (on a Mac run `grove setup` there, on Linux `grove gpu-node setup`)", peer.Name, peer.OS)
	}
	account := setupRemoteUser
	if account == "" {
		u, err := user.Current()
		if err != nil {
			return err
		}
		account = u.Username
	}
	fmt.Fprintf(out, "Setting up %s (%s) as a GPU node, logging in as %s.\n", peer.Name, peer.IP, account)

	if !portOpen(ctx, peer.IP, 22) {
		fmt.Fprintf(out, "\n%s has no SSH server on. Once, at the PC, in PowerShell opened as administrator, paste:\n\n  %s\n\nWaiting for it (up to 30 minutes)...\n", peer.Name, remoteWindowsSSHLine)
		if !waitPort(ctx, peer.IP, 22, true, 30*time.Minute) {
			return fmt.Errorf("%s's SSH server did not come up; run this again once it is on", peer.Name)
		}
	}
	ssh, err := newRemoteSSH(peer, account)
	if err != nil {
		return err
	}
	if key := localPublicKey(); key != "" {
		if code, err := ssh.powershell(ctx, psAuthorizeKey, strings.NewReader(key+"\n"), func(string) {}); err != nil || code != 0 {
			return remoteLoginError(peer, account, err, code)
		}
	}

	server := strings.TrimRight(setupServer, "/")
	var approve func(ctx context.Context, code string) error
	if cfg, _, err := config.Load(); err == nil {
		if tok, err := config.ResolveOperatorToken(cfg); err == nil && tok != "" && cfg.Server.URL != "" {
			approve = remoteApprover(strings.TrimRight(cfg.Server.URL, "/"), tok, peer, out)
		}
	}

	for attempt := 0; attempt < 3; attempt++ {
		if code, err := ssh.powershell(ctx, psUploadScript, strings.NewReader(scripts.InstallWindows), func(string) {}); err != nil || code != 0 {
			return remoteLoginError(peer, account, err, code)
		}
		run := "$GroveRemote = $true\n"
		if server != "" {
			run += "$GroveServer = " + psQuote(server) + "\n"
		}
		run += "& (Join-Path $env:ProgramData 'grove\\install-windows.ps1')\nexit $LASTEXITCODE\n"
		approved := false
		code, err := ssh.powershell(ctx, run, nil, func(line string) {
			if c, ok := strings.CutPrefix(strings.TrimSpace(line), gpuNodeJoinCodePrefix); ok {
				if approve == nil {
					fmt.Fprintf(out, "==> approve it on the grove Map (Pending joins): code %s\n", c)
					return
				}
				if err := approve(ctx, c); err != nil {
					fmt.Fprintf(out, "==> could not approve it from here (%v); approve code %s on the grove Map\n", err, c)
					return
				}
				approved = true
				return
			}
			fmt.Fprintln(out, line)
		})
		if err != nil {
			return err
		}
		switch code {
		case 0:
			if approved {
				fmt.Fprintf(out, "\n%s is a GPU node. `grove compute` shows its GPU within a minute.\n", peer.Name)
			}
			fmt.Fprintf(out, "It stays up while you are logged in on %s (nothing stores your password), so log in there after a reboot.\n", peer.Name)
			return nil
		case 3010:
			fmt.Fprintf(out, "\nWaiting for %s to reboot...\n", peer.Name)
			waitPort(ctx, peer.IP, 22, false, 3*time.Minute)
			if !waitPort(ctx, peer.IP, 22, true, 20*time.Minute) {
				return fmt.Errorf("%s did not come back after its reboot; run this again once it is up", peer.Name)
			}
			continue
		default:
			return fmt.Errorf("the setup on %s failed (exit %d); run this again to retry", peer.Name, code)
		}
	}
	return fmt.Errorf("%s still asks for a reboot after three; check Windows Update there", peer.Name)
}

func remoteLoginError(peer remotePeer, account string, err error, code int) error {
	if err != nil {
		return fmt.Errorf("ssh to %s: %w", peer.Name, err)
	}
	if code == 255 {
		return fmt.Errorf("could not log in to %s as %s: pass --remote-user with your Windows account name (an administrator)", peer.Name, account)
	}
	return fmt.Errorf("%s answered exit %d; is %s an administrator there?", peer.Name, code, account)
}

// localPublicKey is this account's SSH public key, if it has one.
func localPublicKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, n := range []string{"id_ed25519.pub", "id_ecdsa.pub", "id_rsa.pub"} {
		if b, err := os.ReadFile(filepath.Join(home, ".ssh", n)); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

// remoteApprover approves a GPU node's join with the operator token, only when the pending
// request with that code is a GPU node join from the peer's own tailnet address.
func remoteApprover(server, token string, peer remotePeer, out io.Writer) func(context.Context, string) error {
	return func(ctx context.Context, code string) error {
		auth := map[string]string{"Authorization": "Bearer " + token}
		var pending []struct {
			Code      string `json:"code"`
			Name      string `json:"name"`
			TailnetIP string `json:"tailnetIp"`
			GPUNode   bool   `json:"gpuNode"`
		}
		if err := joinCall(ctx, http.MethodGet, server+"/api/v1/join/pending", auth, nil, http.StatusOK, &pending); err != nil {
			return err
		}
		for _, p := range pending {
			if p.Code != code {
				continue
			}
			if !p.GPUNode || p.TailnetIP != peer.IP {
				return fmt.Errorf("request %s is from %s, not a GPU node join from %s", code, p.TailnetIP, peer.IP)
			}
			if err := joinCall(ctx, http.MethodPost, server+"/api/v1/join/approve/"+url.PathEscape(code), auth, nil, http.StatusOK, nil); err != nil {
				return err
			}
			fmt.Fprintf(out, "==> approved %s (%s) from here\n", p.Name, p.TailnetIP)
			return nil
		}
		return errors.New("no pending request with that code")
	}
}
