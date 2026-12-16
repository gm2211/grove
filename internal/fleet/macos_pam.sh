# --- the job user can't become admin ---
grove_pam_line='auth       required       pam_group.so no_warn group=admin ruser # grove'
for grove_pam in /etc/pam.d/su /etc/pam.d/login; do
  [ -f "$grove_pam" ] || exit 1
  if ! grep -qxF "$grove_pam_line" "$grove_pam"; then
    grove_pam_new=$(awk -v line="$grove_pam_line" '
      !done && /^auth[[:space:]]/ && !/pam_rootok/ { print line; done = 1 }
      { print }
      END { if (!done) print line }
    ' "$grove_pam")
    printf '%s\n' "$grove_pam_new" | grove_priv tee "$grove_pam.grove" >/dev/null
    grove_priv chmod 0444 "$grove_pam.grove"
    grove_priv mv -f "$grove_pam.grove" "$grove_pam"
  fi
  if ! awk -v gate="$grove_pam_line" '
    $1 == "auth" && $3 != "pam_rootok.so" { found = ($0 == gate); exit }
    END { exit !found }
  ' "$grove_pam"; then
    echo "grove: could not gate $grove_pam to the admin group" >&2
    exit 1
  fi
done
