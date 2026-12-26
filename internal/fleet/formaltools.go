package fleet

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"sync"

	"github.com/gm2211/grove/images/formal-tools"
	"github.com/gm2211/grove/internal/broker"
)

// macosFormalToolsRoot is where images/formal-tools/install.sh puts Specify and its tools.
const macosFormalToolsRoot = "/opt/grove/formal"

// formalToolsSecs bounds the update at boot: the VM takes no job until it ends.
const formalToolsSecs = 10 * 60

// formalToolsArchive is the installer and its pins as a base64 tar.gz. The same grove always gives
// the same bytes (no times, a fixed order): it is part of every shared macOS VM's startup script,
// and a script that changed would rebuild the VM.
var formalToolsArchive = sync.OnceValue(func() string {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	tw := tar.NewWriter(zw)
	err := fs.WalkDir(formaltools.Files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := formaltools.Files.ReadFile(path)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(body))}); err != nil {
			return err
		}
		_, err = tw.Write(body)
		return err
	})
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		panic(fmt.Sprintf("fleet: packing the embedded formal tools: %v", err)) // embedded files, in memory
	}
	enc := base64.StdEncoding.EncodeToString(buf.Bytes())
	var b strings.Builder
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\n")
		enc = enc[76:]
	}
	b.WriteString(enc)
	return b.String()
})

// macosFormalToolsScript brings a macOS VM's Specify and its tools up to this grove's pins before
// its Nomad client takes a job. An image built with the same pins downloads nothing; after a new
// Specify, that is a few megabytes. An image that has none of the tools is left alone: fetching
// all of them, over a gigabyte, at every VM's boot is what building the image is for.
//
// It runs as root like the rest of the startup script, installs only what matches a SHA-256 pinned
// here (npm's by the lock file), and downloads through the worker's broker, trusting the broker's
// certificate for that and holding no credential. Without a broker nothing is tried. Best effort: whatever fails, or takes longer than formalToolsSecs, leaves the image's version in place.
func macosFormalToolsScript() string {
	return strings.NewReplacer(
		"@ROOT@", macosFormalToolsRoot,
		"@PORT@", strconv.Itoa(broker.Port),
		"@SECS@", strconv.Itoa(formalToolsSecs),
		"@ARCHIVE@", formalToolsArchive(),
	).Replace(macosFormalToolsTemplate)
}

const macosFormalToolsTemplate = `# --- Specify and its tools ---
if [ -d @ROOT@/specify ] && [ -n "$grove_broker_ca" ]; then
  grove_formal_dir=$(mktemp -d)
  # The broker answers for github.com and the registries with its own certificate. As for a job: the
  # system's roots, for the hosts it only tunnels, plus the broker's CA, checked above.
  {
    cat /etc/ssl/cert.pem 2>/dev/null || true
    echo "-----BEGIN CERTIFICATE-----"
    printf '%s\n' "$grove_broker_ca" | fold -w 64
    echo "-----END CERTIFICATE-----"
  } >"$grove_formal_dir/broker-ca.pem"
  base64 -d <<'GROVE_FORMAL_TOOLS' | tar -xzf - -C "$grove_formal_dir" || true
@ARCHIVE@
GROVE_FORMAL_TOOLS
  # perl's alarm stands in for timeout(1), which macOS lacks; setpgrp makes it reach the downloads.
  if ! grove_priv env HOME=/var/root PATH=/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin \
      https_proxy="http://$grove_gateway:@PORT@" HTTPS_PROXY="http://$grove_gateway:@PORT@" \
      CURL_CA_BUNDLE="$grove_formal_dir/broker-ca.pem" SSL_CERT_FILE="$grove_formal_dir/broker-ca.pem" \
      NODE_EXTRA_CA_CERTS="$grove_formal_dir/broker-ca.pem" \
      perl -e 'setpgrp; $SIG{ALRM} = sub { $SIG{TERM} = "IGNORE"; kill TERM => -$$; exit 124 }; alarm shift; exit(system(@ARGV) ? 1 : 0)' \
      @SECS@ /bin/bash "$grove_formal_dir/install.sh" all >&2; then
    echo "grove: could not update Specify and its tools; this VM keeps the ones in its image" >&2
  fi
  grove_priv rm -rf "$grove_formal_dir"
fi
`
