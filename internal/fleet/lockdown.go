package fleet

import _ "embed"

// Use the same PAM policy in Packer and when initializing legacy guests.
//
//go:embed macos_pam.sh
var macosPAMInstall string

// MacOSPAMCheck is read-only. Isolated guests must arrive preprovisioned.
const MacOSPAMCheck = `# --- the job user can't become admin ---
grove_pam_line='auth       required       pam_group.so no_warn group=admin ruser # grove'
for grove_pam in /etc/pam.d/su /etc/pam.d/login; do
  [ -f "$grove_pam" ] || exit 1
  if ! awk -v gate="$grove_pam_line" '
    $1 == "auth" && $3 != "pam_rootok.so" { found = ($0 == gate); exit }
    END { exit !found }
  ' "$grove_pam"; then
    echo "grove: could not gate $grove_pam to the admin group" >&2
    exit 1
  fi
done
`

// macosLockdownScript closes the ways a process of the job user could become admin on a macOS
// guest without root, besides knowing admin's password (which is the VM's own random one, see
// guestpassword.go). It runs on every macOS guest, shared or sealed, before any job can start:
//
//   - su and login authenticate only a caller already in the admin group (pam_group on the
//     requesting user, ruser), so the job user can't su or login to admin even with the password.
//     A caller that is root still passes su through pam_rootok, and sudo, which Orchard and grove
//     use as admin, has its own PAM file and is untouched.
//   - system.privilege.admin, the right behind GUI-style privilege prompts (osascript's "with
//     administrator privileges", AuthorizationExecuteWithPrivileges), is denied outright: written
//     as a class=deny rule on stdin and read back (macOS 26 dropped the rule named "deny" the
//     old shorthand copied, which made the script exit 1 and the VM boot-loop). sudo doesn't go
//     through authorization rights.
//
// SSH to admin is closed by the pf anchor (macosSSHBlockRule). Every step is idempotent, since the
// script runs at every boot, and a failed one stops the script before Nomad takes work.
var macosLockdownScript = macosPAMInstall + macosAuthorizationScript

const macosAuthorizationScript = `# The right is written as a rule of class deny: macOS 26 no longer has the built-in rule named
# "deny" that the shorthand (authorizationdb write <right> deny) copied, and answers NO (-60005).
grove_priv security authorizationdb write system.privilege.admin >/dev/null 2>&1 <<'GROVE_AUTHZ_DENY' || true
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>class</key>
	<string>deny</string>
	<key>comment</key>
	<string>grove: nothing in a job VM may ask for administrator privileges</string>
</dict>
</plist>
GROVE_AUTHZ_DENY
# Believe only what reads back.
if ! grove_priv security authorizationdb read system.privilege.admin 2>/dev/null | tr -d '[:space:]' | grep -qF '<key>class</key><string>deny</string>'; then
  echo "grove: could not deny the system.privilege.admin right" >&2
  exit 1
fi
`
