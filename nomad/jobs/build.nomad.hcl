## Parameterized "build" job template — rendered by the grove server (package nomadjobs) with a
## struct carrying at least {Kind: "build", Pool: "linux"|"macos", CPU, Memory}.
## See README.md for the full dispatch contract and docs/JOBS.md for how internal/dispatch maps a
## JobRequest onto `nomad job dispatch`.
##
## build: clones repo@ref, runs the dispatched script, and exits with the script's exit code.
## ./artifacts/** is collected by the control plane, which alone writes its artifact store: on a
## sealed pool `grove sandbox run` copies it out of the VM; on a shared pool `grove serve` reads it
## out of the finished allocation's directory through Nomad (internal/dispatch/shared_artifacts.go).

job "grove-{{.Kind}}-{{.Pool}}{{if .Xcode}}-xcode{{end}}{{if .GPUMinMiB}}-gpu{{.GPUMinMiB}}{{end}}" {
  datacenters = ["dc1"]
  type        = "batch"

  parameterized {
    payload       = "required"
    meta_required = ["requester"]
    meta_optional = ["repo", "ref", "env_json", "timeout_seconds", "grove_meta_json", "artifact_prefix", "image", "task_image", "retry_lost", "toolchain_json", "toolchain_hash"]
  }

  # Node-meta constraint. ${meta.pool} is set on the client node itself (client.hcl's
  # grove-meta.hcl, written by the fleet startup script) — a node attribute, not a runtime env
  # var, so it's usable in constraints (runtime env vars like ${NOMAD_META_x} are not: they don't
  # exist until after placement — see developer.hashicorp.com/nomad/docs/reference/runtime-variable-interpolation).
{{if not (and .Machines .NodePool)}}  constraint {
    attribute = "${meta.pool}"
    value     = "{{.Pool}}"
  }
{{end}}{{if .Xcode}}
  # The Xcode variant (JobRequest.Xcode): only VMs that have the Mac's Xcode shared into them, which
  # the fleet startup script says with meta.xcode (internal/fleet/scripts.go nomadMetaScriptFor).
  constraint {
    attribute = "${meta.xcode}"
    value     = "true"
  }
{{end}}{{if .NodePool}}
  # The pool's VMs register in a node pool of its name, which their introduction tokens bind
  # them to (see internal/fleet's enrol.go): unlike meta.pool, which a node sets for itself, a VM
  # can't claim another pool's node pool, so it is never handed that pool's jobs.
  node_pool = "{{.NodePool}}"
{{end}}
  # grove owns retries at the JobRequest level (see internal/dispatch); Nomad must not also retry.
  reschedule {
    attempts = 0
  }

  group "main" {
    restart {
      attempts = 0
    }

    # reschedule { attempts = 0 } does not cover a lost allocation: when its node goes down, Nomad
    # places a replacement anyway, outside grove's budget and quarantine (seen on Nomad 2.0.7).
    # This keeps a lost VM's allocation "unknown" instead, with no replacement, so grove alone
    # decides whether the job runs again (internal/dispatch reschedule.go). lost_after only bounds
    # how long Nomad waits if grove is gone that long; grove's own grace is a minute.
    disconnect {
      lost_after = "24h"
      replace    = false
    }

    # source: a prestart task that fetches the job's inputs before "main" starts, so the
    # private-repo credential never enters the environment, files or process tree of the
    # caller's script. Only this task declares dispatch_payload, so only it receives the
    # payload (see internal/dispatch's payload.go: a "grove-payload/1" header line, the clone
    # token or an empty line, then the caller's script; "grove-payload/2" adds a line holding the
    # job's named secrets, which it hands to "main" in a file only main's user can read). It
    # writes the script and the checkout into the shared alloc dir (alloc/data/grove), deletes
    # the payload, and always exits 0:
    # its log and exit code are replayed by run.sh, so a failed clone still shows up in the
    # job's own logs and exit status rather than in a task grove never reads.
    task "source" {
      lifecycle {
        hook    = "prestart"
        sidecar = false
      }

      # The node's credential broker, for a clone whose credential is a placeholder (see
      # source.sh); like run.sh, source.sh checks both before using them.
      env {
        GROVE_BROKER    = "${meta.grove_broker}"
        GROVE_BROKER_CA = "${meta.grove_broker_ca}"
      }

{{if .MacOS}}
      driver = "raw_exec"

      config {
        command = "/bin/bash"
        args    = ["${NOMAD_TASK_DIR}/source.sh"]
      }
{{else}}
      driver = "docker"

      config {
        image   = "{{.RunnerImage}}"
        command = "/bin/bash"
        args    = ["${NOMAD_TASK_DIR}/source.sh"]

        # Public resolvers, never the VM's own: a shared VM's resolver is its host Mac, and the
        # egress fence lets a container reach no private address at all.
        dns_servers = ["1.1.1.1", "8.8.8.8"]
      }
{{end}}

      dispatch_payload {
        file = "request"
      }

      template {
        data        = <<-EOF
        #!/bin/bash
        set -uo pipefail
        umask 077

        # Nomad writes the payload world-readable; close this task's directory before reading it.
        chmod 0700 "$NOMAD_TASK_DIR" 2>/dev/null || true

        req="$NOMAD_TASK_DIR/request"
        state="$NOMAD_ALLOC_DIR/data/grove"
{{if .MacOS}}
        # This job's state directory, and in it the job's own home (see run.sh), must be new and
        # this task's: every job in this VM runs as the same user, so one found already there
        # could be another job's doing.
        mkdir -p "$NOMAD_ALLOC_DIR/data"
        if ! mkdir "$state" || ! mkdir "$state/home"; then
          echo "grove: this allocation's state directory already exists; refusing to run a job in it" >&2
          exit 1
        fi
{{else}}
        mkdir -p "$state"
{{end}}
        log="$state/source.log"
        : > "$log"
{{if .MacOS}}
        # grove:jobs begin
        # Which jobs are running in this VM, kept by root for root: one record per allocation in a
        # directory only root can use, holding the time after which that job cannot still be
        # running. Every macOS job's root tasks keep it (the one before "main" adds the record,
        # "cleanup" removes it), so they can tell an idle VM, where every process of the job user
        # is something an earlier job left behind, from one where another job is still running
        # as that same user and must not be touched. See docs/JOBS.md "Jobs sharing a macOS VM".
        grove_jobs=/private/var/run/grove-jobs
        grove_job_id="$${NOMAD_ALLOC_ID:-}"
        case "$grove_job_id" in
          "" | *[!A-Za-z0-9-]*) grove_job_id="" ;;
        esac
        grove_job_secs="$${NOMAD_META_timeout_seconds:-3600}"
        case "$grove_job_secs" in
          "" | *[!0-9]*) grove_job_secs=3600 ;;
          ??????????*) grove_job_secs=999999999 ;;
        esac
        # Takes the directory's lock (a mkdir, which is atomic). A lock held for 30 seconds is
        # taken over: every holder is done in well under one, so its holder died.
        grove_jobs_lock() {
          local tries=0 total=0
          [ -n "$grove_job_id" ] || return 1
          mkdir -p "$grove_jobs" 2>/dev/null || return 1
          if [ -L "$grove_jobs" ] || [ ! -O "$grove_jobs" ]; then
            return 1
          fi
          chmod 0700 "$grove_jobs" 2>/dev/null || return 1
          until mkdir "$grove_jobs/.lock" 2>/dev/null; do
            tries=$((tries + 1))
            total=$((total + 1))
            [ "$total" -lt 450 ] || return 1
            if [ "$tries" -ge 150 ]; then
              rmdir "$grove_jobs/.lock" 2>/dev/null || true
              tries=0
            fi
            sleep 0.2
          done
        }
        grove_jobs_unlock() {
          rmdir "$grove_jobs/.lock" 2>/dev/null || true
        }
        # Records that this job may still be running for the next $1 seconds.
        grove_jobs_mark() {
          printf '%s\n' "$(( $(date +%s) + $1 ))" > "$grove_jobs/.new.$grove_job_id" &&
            mv -f "$grove_jobs/.new.$grove_job_id" "$grove_jobs/$grove_job_id"
        }
        # Prints how many other jobs may still be running here, dropping the records of those
        # that cannot be (their time is up: the VM or its Nomad client died under them).
        grove_jobs_others() {
          local now f at n=0
          now="$(date +%s)"
          for f in "$grove_jobs"/*; do
            [ -f "$f" ] || continue
            [ "$f" != "$grove_jobs/$grove_job_id" ] || continue
            at="$(cat "$f" 2>/dev/null || true)"
            case "$at" in
              "" | *[!0-9]*) at=0 ;;
            esac
            if [ "$at" -lt "$now" ]; then
              rm -f "$f"
              continue
            fi
            n=$((n + 1))
          done
          printf '%s\n' "$n"
        }
        # With no other job running here, kills every process of the job user: whatever an
        # earlier job left behind. With one running it does nothing, since the two can't be told
        # apart. Call it holding the lock, so no job starts in between.
        grove_jobs_sweep() {
          local round=0
          [ "$(grove_jobs_others)" = 0 ] || return 0
          while [ "$round" -lt 5 ] && pgrep -U _grovejob >/dev/null 2>&1; do
            pkill -KILL -U _grovejob >/dev/null 2>&1 || true
            round=$((round + 1))
            sleep 0.2
          done
        }
        # grove:jobs end

        # Before anything of this job runs as the job user: clear out what earlier jobs left
        # running, if the VM is otherwise idle, and record this job. The record's time allows for
        # the clone and a toolchain install; finish() resets it just before "main" starts.
        grove_job_marked=""
        if grove_jobs_lock; then
          grove_jobs_sweep
          if grove_jobs_mark $((grove_job_secs + 7200)); then
            grove_job_marked=1
          fi
          grove_jobs_unlock
        fi
        if [ -z "$grove_job_marked" ]; then
          echo "grove: could not record this job in $grove_jobs; processes other jobs left behind were not cleaned up" >> "$log"
        fi
{{end}}

        tokdir=""
        secrets=""
        finish() {
          rm -f "$req"
          [ -z "$tokdir" ] || rm -rf "$tokdir"
          # The job's named secrets reach "main" through a file only its user can read, written
          # here, last (after the clone and any toolchain install), and only for a job that will
          # run: never through dispatch meta, which every task sees. run.sh exports them and
          # deletes the file before the caller's script starts. Created exclusively, so nothing
          # left at that name is written through.
          if [ "$1" = 0 ] && [ -n "$secrets" ]; then
            rm -f "$state/secrets"
            if ! (set -C; printf '%s\n' "$secrets" > "$state/secrets") || ! chmod 0400 "$state/secrets"; then
              echo "grove: could not hand the job its secrets" >> "$log"
              rm -f "$state/secrets"
              set -- 1
            fi
          fi
          secrets=""
{{if .MacOS}}
          # "main" runs as the unprivileged job user (see its `user`); hand it the inputs and
          # its home.
          chown -R _grovejob "$state" 2>/dev/null || true
          # "main" starts next: it ends within its timeout, or ten minutes after a cancel.
          [ -z "$grove_job_marked" ] || grove_jobs_mark $((grove_job_secs + 900)) || true
{{end}}
          printf '%s\n' "$1" > "$state/source.exit"
          chmod 0644 "$state/source.exit" "$log" 2>/dev/null || true
          exit 0
        }

        # The payload (internal/dispatch payload.go) is "grove-payload/1", the clone token or an
        # empty line, then the script; or, for a job with named secrets, "grove-payload/2", the
        # token line, one line holding the secrets (base64 of a JSON object of name to value),
        # then the script. Token and secrets stay in this shell's own variables, never exported,
        # so nothing this task runs inherits them.
        token=""
        case "$(head -n 1 "$req")" in
          grove-payload/2)
            token="$(sed -n 2p "$req")"
            secrets="$(sed -n 3p "$req")"
            tail -n +4 "$req" > "$state/script.sh"
            ;;
          grove-payload/1)
            token="$(sed -n 2p "$req")"
            tail -n +3 "$req" > "$state/script.sh"
            ;;
          *)
            cp "$req" "$state/script.sh"
            ;;
        esac
        rm -f "$req"
        grove_b64d() { printf '%s' "$1" | base64 --decode 2>/dev/null || printf '%s' "$1" | base64 -d; }
{{if .MacOS}}
        # A job whose environment names a native toolchain (dispatch meta toolchain_json, with its
        # hash) gets it installed here, once the clone token is gone. The installer is root-owned
        # and runs as its own unprivileged user (_grovetool, fenced off home networks like the job
        # user), from /, never in the checkout; it re-checks the spec against the hash, builds or
        # reuses a read-only directory under /private/var/grove-toolchains, and prints it. sudo
        # drops the environment, so nothing of this task's reaches it. "main" only gets the
        # finished directory on its PATH (run.sh).
        install_toolchain() {
          [ -n "$${NOMAD_META_toolchain_json:-}" ] || return 0
          local tc_dir
          if ! tc_dir="$(cd / && printf '%s' "$NOMAD_META_toolchain_json" | sudo -n -H -u _grovetool /usr/local/libexec/grove-toolchain "$${NOMAD_META_toolchain_hash:-}" 2>> "$log")" || [ -z "$tc_dir" ]; then
            echo "grove: installing the job's toolchain failed" >> "$log"
            finish 70
          fi
          printf '%s\n' "$tc_dir" > "$state/toolchain.dir"
        }
{{end}}
        repo="$${NOMAD_META_repo:-}"
        ref="$${NOMAD_META_ref:-HEAD}"
        if [ -z "$repo" ]; then
{{if .MacOS}}
          install_toolchain
{{end}}
          finish 0
        fi

        # A token the caller put in its own env still works for the clone, as before; the armed
        # control-plane token (from the payload) takes precedence.
        if [ -z "$token" ] && [ -n "$${NOMAD_META_env_json:-}" ]; then
          token="$(printf '%s' "$NOMAD_META_env_json" | jq -r '.GH_TOKEN // .GIT_TOKEN // empty')"
        fi
        # So does a named secret called GH_TOKEN or GIT_TOKEN, as it did when secrets were part
        # of env_json.
        if [ -z "$token" ] && [ -n "$secrets" ]; then
          token="$(grove_b64d "$secrets" 2>/dev/null | jq -r '.GH_TOKEN // .GIT_TOKEN // empty' 2>/dev/null | head -n 1 || true)"
        fi

        case "$repo" in
          https://*) ;;
          *) echo "grove: repo must be an https:// URL" >> "$log"; finish 2 ;;
        esac
        case "$ref" in
          -*) echo "grove: ref must not start with '-'" >> "$log"; finish 2 ;;
        esac

        # The clone credential is offered only to the repository's own host: the helper below is
        # set for https://<host>, so git never asks it about a submodule, redirect or alternate on
        # another host. A URL whose host isn't a plain name (userinfo, brackets, anything else)
        # gets no credential at all.
        host="$${repo#https://}"
        host="$${host%%/*}"
        host_re='^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]+)?$'
        if [ -n "$token" ] && ! [[ "$host" =~ $host_re ]]; then
          echo "grove: the repo URL's host is not a plain host name, so the clone credential cannot be scoped to it" >> "$log"
          finish 2
        fi

        # A shared pool's job never holds the armed clone credential: its payload carries a
        # placeholder (gph1_...), which the worker's credential broker swaps for the real token on
        # the way to the repository's host, as it does for the job's own credentials. Such a clone
        # goes through the broker, trusting its CA, and fails closed on a VM that has none.
        grove_broker="$${GROVE_BROKER:-}"
        grove_broker_ca="$${GROVE_BROKER_CA:-}"
        unset GROVE_BROKER GROVE_BROKER_CA
        via_broker=""
        case "$token" in
          gph1_*)
            case "$grove_broker" in
              http://*:3128) ;;
              *) grove_broker="" ;;
            esac
            case "$grove_broker_ca" in
              "" | *[!A-Za-z0-9+/=]*) grove_broker="" ;;
            esac
            if [ -z "$grove_broker" ]; then
              echo "grove: the clone credential is held by this worker's credential broker, but this VM has none, so the repository can't be cloned with it" >> "$log"
              finish 128
            fi
            via_broker=1
            ;;
        esac

        # The token reaches git only through this process's environment and an inline credential
        # helper: never argv (visible to every user in `ps`), never a config file, never the
        # checkout's .git/config.
        export GROVE_CLONE_TOKEN="$token"
        export GIT_TERMINAL_PROMPT=0
        helper='!f() { test "$1" = get || exit 0; echo username=x-access-token; printf "password=%s\n" "$GROVE_CLONE_TOKEN"; }; f'
{{if .MacOS}}
        # git runs as its own unprivileged user, which the guest's firewall keeps off home networks
        # like the job user (root, which this task runs as, can't be fenced: the VM's Nomad client
        # is root too). sudo drops the environment, so the token reaches git's credential helper
        # through a file only that user can read, never argv; finish() removes it.
        # From /, since this task's own directory is closed to that user.
        as_src() { (cd / && sudo -n -H -u _grovesrc env HOME=/var/empty GIT_TERMINAL_PROMPT=0 "$@"); }
        chown _grovesrc "$state"
        if [ -n "$token" ]; then
          # Not under root's own $TMPDIR (/var/folders/zz/…/T, mode 0700): _grovesrc could not get
          # through it to read the token, and every private clone failed with "Permission denied".
          grove_srctmp=/private/var/tmp
          tokdir="$(mktemp -d "$grove_srctmp/grove-src.XXXXXX")"
          printf '%s' "$token" > "$tokdir/token"
          chmod 0400 "$tokdir/token"
          chown -R _grovesrc "$tokdir"
          helper='!f() { test "$1" = get || exit 0; echo username=x-access-token; printf "password=%s\n" "$(cat '"$tokdir"'/token)"; }; f'
        fi
{{else}}
        as_src() { "$@"; }
{{end}}
        auth=(-c credential.helper=)
        if [ -n "$token" ]; then
          auth+=(-c "credential.https://$host.helper=$helper")
        fi
        if [ -n "$via_broker" ]; then
          # The system's roots (for any other host git is sent to, tunnelled untouched) plus the
          # broker's CA, which is name-constrained to the hosts it swaps credentials for. In the
          # token's directory on macOS, the one place this task's git user can read.
          grove_bundle="$${tokdir:-$NOMAD_TASK_DIR}/broker-ca.pem"
          : > "$grove_bundle"
          for grove_roots in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
            if [ -s "$grove_roots" ]; then
              cat "$grove_roots" > "$grove_bundle"
              break
            fi
          done
          {
            echo "-----BEGIN CERTIFICATE-----"
            printf '%s\n' "$grove_broker_ca" | fold -w 64
            echo "-----END CERTIFICATE-----"
          } >> "$grove_bundle"
          chmod 0444 "$grove_bundle"
{{if .MacOS}}
          chown _grovesrc "$grove_bundle"
{{end}}
          auth+=(-c "http.proxy=$grove_broker" -c "http.sslCAInfo=$grove_bundle")
        fi

        work="$state/work"
        if ! as_src git "$${auth[@]}" clone --depth 50 -- "$repo" "$work" >> "$log" 2>&1; then
          finish 128
        fi
        # A shallow clone has only the default branch: fetch another branch, or a commit on no
        # branch it has (a pull request's head), before checking it out.
        if [ "$ref" != HEAD ] && ! as_src git -C "$work" rev-parse --verify --quiet "$ref^{commit}" > /dev/null 2>&1; then
          case "$ref" in
            *[!0-9a-f]*) spec="+refs/heads/$ref:refs/heads/$ref" ;;
            *) spec="$ref" ;;
          esac
          as_src git "$${auth[@]}" -C "$work" fetch --quiet --depth 50 origin "$spec" >> "$log" 2>&1 || true
        fi
        if ! as_src git -C "$work" checkout "$ref" -- >> "$log" 2>&1; then
          finish 1
        fi
        unset GROVE_CLONE_TOKEN
        cp "$state/script.sh" "$work/script.sh"
{{if .MacOS}}
        # The clone is done: the token's file and variable go before any toolchain code runs.
        [ -z "$tokdir" ] || rm -rf "$tokdir"
        tokdir=""
        token=""
        install_toolchain
{{end}}
        finish 0
        EOF
        destination = "local/source.sh"
        perms       = "0700"
      }

      resources {
        cpu    = {{if .CPU}}{{.CPU}}{{else}}2000{{end}}
        memory = {{if .Memory}}{{.Memory}}{{else}}4096{{end}}
      }
    }

    task "main" {
      # The node's credential broker, if its startup script found one (internal/fleet's
      # brokerScript); run.sh checks both before using them. Unset node meta stays a literal
      # "${meta...}", which run.sh rejects.
      env {
        GROVE_BROKER    = "${meta.grove_broker}"
        GROVE_BROKER_CA = "${meta.grove_broker_ca}"
      }

{{if .MacOS}}
      # macOS guests have no container runtime; jobs run as native processes.
      driver = "raw_exec"

      # Never root: the caller's script runs as the unprivileged job user the fleet startup
      # script creates, so it cannot read the "source" task's files or the VM's Nomad and
      # Tailscale configuration. It is NOT kept apart from other jobs in this VM: they all run
      # as this one user, so a job running at the same time can read and change this one's
      # files and processes. What a job that has ended leaves behind is dealt with: each job
      # gets its own home (run.sh), and the root tasks around "main" kill leftover processes
      # (grove:jobs in "source", and "cleanup"). See docs/JOBS.md "Jobs sharing a macOS VM".
      user = "_grovejob"

      config {
        command = "/bin/bash"
        args    = ["${NOMAD_TASK_DIR}/run.sh"]
      }
{{else}}
      driver = "docker"

      # Root in the container whatever the image's USER says: run.sh reads task files only root
      # owns, as it does in the runner image.
      user = "root"

      config {
        # The image comes from dispatch meta, which only grove sets: the pool's runner image, or
        # the digest-pinned environment image the pool's fleet.yaml allows (internal/dispatch
        # taskImage). grove ALWAYS sets task_image on a build dispatch; with it missing the
        # interpolation stays empty and the task fails to start rather than guessing an image.
        image = "${NOMAD_META_task_image}"
        # An environment image's own ENTRYPOINT must not run in place of run.sh, so the entrypoint
        # is bash and there is no `command` (the docker driver would put it after the entrypoint).
        # A large image may take a while to pull on a fresh VM.
        entrypoint         = ["/bin/bash"]
        args               = ["${NOMAD_TASK_DIR}/run.sh"{{if eq .GPU "cuda"}}, "${NVIDIA_VISIBLE_DEVICES}"{{end}}]
        image_pull_timeout = "15m"

        # Public resolvers, never the VM's own: a shared VM's resolver is its host Mac, and the
        # egress fence lets a container reach no private address at all.
{{if eq .GPU "cuda"}}
        # The GPU node's docker plugin allows exactly runc and nvidia. On Linux the NVIDIA runtime
        # hands the container only the GPU Nomad assigned; under WSL2 it hands over every card, so
        # run.sh also holds the job to its own (grove:gpu).
        runtime = "nvidia"
{{end}}        dns_servers = ["1.1.1.1", "8.8.8.8"]
        # Never the VM's docker socket: it would give the job root on the guest, past the fence
        # that keeps jobs off home networks.
      }
{{end}}

      # run.sh: checks the "source" task's result, applies env_json, runs script.sh in the
      # checkout under `timeout`, uploads artifacts, and propagates script.sh's exit code as the
      # task's exit code. Plain bash only,
      # no consul-template directives, since env is available natively via NOMAD_META_* and
      # NOMAD_TASK_DIR, which Nomad injects into every task regardless of driver.
      template {
        data        = <<-EOF
        #!/bin/bash
        set -euo pipefail

        if ! command -v jq >/dev/null 2>&1; then
          echo "grove: this job's image has no jq; a job environment image needs /bin/bash, coreutils and jq" >&2
          exit 127
        fi
        state="$NOMAD_ALLOC_DIR/data/grove"
        T="$${NOMAD_META_timeout_seconds:-3600}"

        # The "source" prestart task fetched this job's inputs (see above). Replay its log and
        # stop on its failure, so a failed clone reads in the job's logs and exit code exactly as
        # it did when run.sh cloned inline.
        if [ ! -f "$state/source.exit" ]; then
          echo "grove: the source step did not finish" >&2
          exit 1
        fi
        cat "$state/source.log" >&2 || true
        source_code="$(cat "$state/source.exit")"
        if [ "$source_code" != 0 ]; then
          exit "$source_code"
        fi
        script_src="$state/script.sh"
{{if .MacOS}}
        # This task runs as the unprivileged job user (see `user` above). Its home is this job's
        # alone: an empty directory in the allocation that the root task before this one made
        # and handed over (mode 0700), never the account's own home, which every job in this VM
        # would share, so no dotfile, PATH shim or tool configuration of an earlier job is
        # there. "cleanup" deletes it. The temp directory is this task's own too.
        export HOME="$state/home" USER=_grovejob LOGNAME=_grovejob
        # Xcode finds its folders through CoreFoundation, which takes the account's home from the
        # password database, not $HOME. Without this every job built into one shared DerivedData.
        export CFFIXED_USER_HOME="$HOME"
        if [ -L "$HOME" ] || [ ! -d "$HOME" ] || [ ! -O "$HOME" ]; then
          echo "grove: this job has no home directory of its own" >&2
          exit 1
        fi
        export TMPDIR="$(dirname "$NOMAD_TASK_DIR")/tmp"

        # The job's native toolchain, if its environment named one: the read-only directory the
        # source task installed (see there). Its paths go first on PATH, only if they lie inside
        # it. The job user can run it but not write it; cargo's own state is the job's.
        if [ -n "$${NOMAD_META_toolchain_hash:-}" ]; then
          tc_root=/private/var/grove-toolchains
          tc_dir="$(cat "$state/toolchain.dir" 2>/dev/null || true)"
          case "$tc_dir" in
            "$tc_root"/mise-*) ;;
            *) echo "grove: the toolchain step left no toolchain directory" >&2; exit 70 ;;
          esac
          case "$tc_dir" in
            *..* | *[!A-Za-z0-9._/+-]*) echo "grove: refusing a malformed toolchain directory" >&2; exit 70 ;;
          esac
          if [ ! -f "$tc_dir/.complete" ] || [ ! -f "$tc_dir/paths" ]; then
            echo "grove: the toolchain in $tc_dir is not complete" >&2
            exit 70
          fi
          tc_path=""
          while IFS= read -r tc_bin; do
            case "$tc_bin" in
              *..* | *[!A-Za-z0-9._/+-]*) echo "grove: refusing a malformed toolchain path" >&2; exit 70 ;;
              "$tc_dir"/*) ;;
              *) echo "grove: refusing a toolchain path outside $tc_dir" >&2; exit 70 ;;
            esac
            tc_path="$tc_path$tc_bin:"
          done < "$tc_dir/paths"
          export PATH="$tc_path$PATH"
          export RUSTUP_HOME="$tc_dir/rustup" RUSTUP_AUTO_INSTALL=0 CARGO_HOME="$HOME/.cargo-grove" GROVE_TOOLCHAIN_DIR="$tc_dir"
          unset RUSTUP_TOOLCHAIN
          mkdir -p "$CARGO_HOME"
          # Tells the installer's eviction this entry is in use.
          tc_marker="$tc_root/.use/$(basename "$tc_dir").$${NOMAD_ALLOC_ID:-0}"
          touch "$tc_marker" 2>/dev/null || true
          trap 'rm -f "$tc_marker"' EXIT
        fi
{{end}}
        if [ -n "$${NOMAD_META_env_json:-}" ]; then
          eval "$(printf '%s' "$NOMAD_META_env_json" | jq -r 'to_entries[] | select(.key | test("^[A-Za-z_][A-Za-z0-9_]*$")) | "export " + .key + "=" + (.value|tostring|@sh)')"
        fi

        # The job's named secrets (internal/secrets). They travel in the dispatch payload, which
        # only the "source" task receives, never in dispatch meta; "source" left them in a file
        # only this task's user can read. Export them and delete the file before the caller's
        # script runs. A file that can't be read or deleted fails the job.
        if [ -e "$state/secrets" ] || [ -L "$state/secrets" ]; then
          grove_b64d() { printf '%s' "$1" | base64 --decode 2>/dev/null || printf '%s' "$1" | base64 -d; }
          if ! grove_line="$(cat "$state/secrets")" || [ -z "$grove_line" ] ||
            ! grove_secrets="$(grove_b64d "$grove_line" | jq -r 'to_entries[] | select(.key | test("^[A-Za-z_][A-Za-z0-9_]*$")) | "export " + .key + "=" + (.value|tostring|@sh)')" ||
            ! rm -f "$state/secrets"; then
            echo "grove: could not read this job's secrets" >&2
            exit 1
          fi
          eval "$grove_secrets"
          unset grove_line grove_secrets
        fi

        # grove:broker begin
        # The worker's credential broker (internal/broker), which this VM's startup script found on
        # its gateway and whose CA it checked: the node advertises both as meta (see env below).
        # Every HTTP(S) request the job makes goes through it, and the CA it adds to the job's trust
        # is name-constrained to the hosts whose placeholders it swaps for real credentials.
        grove_broker="$${GROVE_BROKER:-}"
        grove_broker_ca="$${GROVE_BROKER_CA:-}"
        unset GROVE_BROKER GROVE_BROKER_CA
        case "$grove_broker" in
          http://*:3128) ;;
          *) grove_broker="" ;;
        esac
        case "$grove_broker_ca" in
          "" | *[!A-Za-z0-9+/=]*) grove_broker="" ;;
        esac
        if [ -n "$grove_broker" ]; then
          grove_bundle="$(mktemp "$${TMPDIR:-/tmp}/grove-ca.XXXXXX")"
          for grove_roots in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
            if [ -s "$grove_roots" ]; then
              cat "$grove_roots" > "$grove_bundle"
              break
            fi
          done
          {
            echo "-----BEGIN CERTIFICATE-----"
            printf '%s\n' "$grove_broker_ca" | fold -w 64
            echo "-----END CERTIFICATE-----"
          } >> "$grove_bundle"
          chmod 0644 "$grove_bundle"
          export HTTPS_PROXY="$grove_broker" HTTP_PROXY="$grove_broker" https_proxy="$grove_broker" http_proxy="$grove_broker"
          # Loopback never goes through the broker: a job's own local servers (a test's HTTP
          # stand-in) must answer, and the broker dials only public addresses. Nothing else is exempt.
          export NO_PROXY="localhost,127.0.0.1,::1" no_proxy="localhost,127.0.0.1,::1"
          export SSL_CERT_FILE="$grove_bundle" CURL_CA_BUNDLE="$grove_bundle" GIT_SSL_CAINFO="$grove_bundle"
          export REQUESTS_CA_BUNDLE="$grove_bundle" NODE_EXTRA_CA_CERTS="$grove_bundle"
        elif case "$(env)" in *gph1_*) true ;; *) false ;; esac; then
          echo "grove: this job's environment holds credential placeholders (gph1_...), but this VM has no credential broker, so calls that need them will fail" >&2
        fi
        # grove:broker end

        if [ -n "$${NOMAD_META_repo:-}" ]; then
          cd "$state/work"
          script_src="$PWD/script.sh"
        fi

        # Portable timeout: macOS raw_exec hosts have no GNU coreutils `timeout(1)`. Prefer the
        # real `timeout` when present (Linux/docker runner image); otherwise run the command in
        # the background under a watchdog that SIGTERMs (then SIGKILLs, after a 10s grace) it
        # once $T elapses. Either way, forward SIGTERM/SIGINT (Nomad's kill_timeout) to the child
        # so a cancel actually reaches it, and return 124 on a timeout to preserve the existing
        # TimedOut contract (internal/dispatch maps 124 -> Job.TimedOut). See docs/JOBS.md.
        run_with_timeout() {
          local dur="$1"; shift
          local pid code watchdog marker
          if command -v timeout >/dev/null 2>&1; then
            timeout "$dur" "$@" &
            pid=$!
            trap 'kill -TERM "$pid" 2>/dev/null' TERM INT
            code=0
            wait "$pid" || code=$?
            trap - TERM INT
            return $code
          fi
          # set -m (job control) makes `&` put "$@" in its own process group, so the watchdog
          # below can kill -TERM/-KILL "-$pid" (the whole group, i.e. "$@" AND any grandchildren
          # it forks, e.g. a `sleep` at the end of a dispatched script.sh) instead of only the
          # immediate child — without it, SIGTERM only reaches the immediate child and any
          # grandchild is orphaned and keeps running for its full, unbounded duration.
          set -m
          "$@" &
          pid=$!
          set +m
          marker="$(mktemp)"
          rm -f "$marker"
          # The grace-period loop below (poll + `ps`, not a blind `sleep 10`) is required, not
          # just nicer: on macOS's bash 3.2, a bare `sleep "$dur"` here followed directly by
          # `kill -TERM "-$pid"` can leave the main flow's `wait "$pid"` below stuck indefinitely
          # (a SIGCHLD-notification race between this watchdog subprocess and run.sh's own
          # blocking wait for its child) even though the kill itself lands and the target dies
          # right away. Forking `ps` here reliably un-sticks it. See docs/JOBS.md.
          (
            # Killing this subshell can leave the sleep behind: it must not hold the output open.
            sleep "$dur" >/dev/null 2>&1
            : > "$marker" 2>/dev/null
            kill -TERM "-$pid" 2>/dev/null
            grace=0
            while [ "$grace" -lt 10 ]; do
              stat="$(ps -o stat= -p "$pid" 2>/dev/null)"
              case "$stat" in
                ""|*Z*) break ;;
              esac
              sleep 1
              grace=$((grace + 1))
            done
            kill -KILL "-$pid" 2>/dev/null
          ) &
          watchdog=$!
          trap 'kill -TERM "-$pid" 2>/dev/null; kill -TERM "$watchdog" 2>/dev/null' TERM INT
          code=0
          wait "$pid" || code=$?
          trap - TERM INT
          kill "$watchdog" 2>/dev/null
          wait "$watchdog" 2>/dev/null || true
          if [ -f "$marker" ]; then
            rm -f "$marker"
            return 124
          fi
          rm -f "$marker"
          return $code
        }

        set +e
        # No job can reach the VM's docker daemon; the image is NOMAD_META_task_image (see above).
{{if eq .GPU "cuda"}}
        # grove:gpu begin
        # Under WSL2 every card comes through the one /dev/dxg, and the NVIDIA runtime blanks
        # NVIDIA_VISIBLE_DEVICES ("void"), so without this two jobs could share a card. Nomad fills
        # in the assigned GPU's id as this script's argument; CUDA takes it as is. Set last, so the
        # job's own env can't undo it by accident (a script that sets it itself still can).
        case "$${1:-}" in
          GPU-*|MIG-*) export CUDA_VISIBLE_DEVICES="$1" ;;
          *) echo "grove: Nomad named no GPU for this job" >&2; exit 70 ;;
        esac
        # grove:gpu end
{{end}}        run_with_timeout "$T" bash -eo pipefail "$script_src"
        code=$?
{{if not .MacOS}}
        # The job's checkout and build output go now, all but ./artifacts, which the control plane
        # reads after this. Nomad keeps an ended job's log only as long as it keeps this directory,
        # and gigabytes of leftovers fill the VM's disk until it deletes both. (On macOS a root task
        # after this one does it.)
        if [ -n "$${NOMAD_META_repo:-}" ] && [ -n "$NOMAD_ALLOC_DIR" ]; then
          (
            shopt -s dotglob nullglob
            for left in "$state/work"/*; do
              [ "$left" = "$state/work/artifacts" ] || rm -rf -- "$left"
            done
          ) 2>/dev/null
        fi
{{end}}        set -e

        # No artifact upload here: the artifact store is a directory on the control plane that
        # only the control plane writes. It reads ./artifacts/** out of this allocation's
        # directory once the job ends; a shared-pool VM has no credential that could write to it.

        exit $code
        EOF
        destination = "local/run.sh"
        perms       = "0755"
      }

      # CPU/Memory come from fleet.yaml pools[].jobCPU/jobMemory (dispatch.PoolConfig,
      # defaulting to 500 MHz / 1024 MiB — see docs/JOBS.md "Per-job resource sizing"),
      # falling back to this template's own 2000/4096 only when the caller didn't supply
      # pool sizing at all. A dispatch-time JobRequest.Resources hint is validated against
      # these pool defaults but not applied here — Nomad has no per-dispatch resources
      # override for a parameterized job.
      resources {
        cpu    = {{if .CPU}}{{.CPU}}{{else}}2000{{end}}
        memory = {{if .Memory}}{{.Memory}}{{else}}4096{{end}}
{{if eq .GPU "cuda"}}
        # A cuda pool's job gets one whole NVIDIA GPU (the nomad-device-nvidia plugin on the
        # GPU node); Nomad places it only where one is free.
        device "nvidia/gpu" {
          count = 1
{{if .GPUMinMiB}}          constraint {
            attribute = "${device.attr.memory}"
            operator  = ">="
            value     = "{{.GPUMinMiB}} MiB"
          }
{{end}}        }
{{end}}      }
    }
{{if .MacOS}}
    # cleanup: a root task that runs once "main" has ended, however it ended. Every job in this
    # VM runs as the same user in a VM that is reused, so what a job leaves running could read
    # the next job's environment (its secrets, its credential placeholders). Nomad kills the
    # task's own process group; this deals with what left that group. See docs/JOBS.md "Jobs
    # sharing a macOS VM" for what it can and cannot do.
    task "cleanup" {
      lifecycle {
        hook = "poststop"
      }

      driver = "raw_exec"

      config {
        command = "/bin/bash"
        args    = ["${NOMAD_TASK_DIR}/cleanup.sh"]
      }

      template {
        data        = <<-EOF
        #!/bin/bash
        set -uo pipefail
        umask 077

        # grove:jobs begin
        # Which jobs are running in this VM, kept by root for root: one record per allocation in a
        # directory only root can use, holding the time after which that job cannot still be
        # running. Every macOS job's root tasks keep it (the one before "main" adds the record,
        # "cleanup" removes it), so they can tell an idle VM, where every process of the job user
        # is something an earlier job left behind, from one where another job is still running
        # as that same user and must not be touched. See docs/JOBS.md "Jobs sharing a macOS VM".
        grove_jobs=/private/var/run/grove-jobs
        grove_job_id="$${NOMAD_ALLOC_ID:-}"
        case "$grove_job_id" in
          "" | *[!A-Za-z0-9-]*) grove_job_id="" ;;
        esac
        grove_job_secs="$${NOMAD_META_timeout_seconds:-3600}"
        case "$grove_job_secs" in
          "" | *[!0-9]*) grove_job_secs=3600 ;;
          ??????????*) grove_job_secs=999999999 ;;
        esac
        # Takes the directory's lock (a mkdir, which is atomic). A lock held for 30 seconds is
        # taken over: every holder is done in well under one, so its holder died.
        grove_jobs_lock() {
          local tries=0 total=0
          [ -n "$grove_job_id" ] || return 1
          mkdir -p "$grove_jobs" 2>/dev/null || return 1
          if [ -L "$grove_jobs" ] || [ ! -O "$grove_jobs" ]; then
            return 1
          fi
          chmod 0700 "$grove_jobs" 2>/dev/null || return 1
          until mkdir "$grove_jobs/.lock" 2>/dev/null; do
            tries=$((tries + 1))
            total=$((total + 1))
            [ "$total" -lt 450 ] || return 1
            if [ "$tries" -ge 150 ]; then
              rmdir "$grove_jobs/.lock" 2>/dev/null || true
              tries=0
            fi
            sleep 0.2
          done
        }
        grove_jobs_unlock() {
          rmdir "$grove_jobs/.lock" 2>/dev/null || true
        }
        # Records that this job may still be running for the next $1 seconds.
        grove_jobs_mark() {
          printf '%s\n' "$(( $(date +%s) + $1 ))" > "$grove_jobs/.new.$grove_job_id" &&
            mv -f "$grove_jobs/.new.$grove_job_id" "$grove_jobs/$grove_job_id"
        }
        # Prints how many other jobs may still be running here, dropping the records of those
        # that cannot be (their time is up: the VM or its Nomad client died under them).
        grove_jobs_others() {
          local now f at n=0
          now="$(date +%s)"
          for f in "$grove_jobs"/*; do
            [ -f "$f" ] || continue
            [ "$f" != "$grove_jobs/$grove_job_id" ] || continue
            at="$(cat "$f" 2>/dev/null || true)"
            case "$at" in
              "" | *[!0-9]*) at=0 ;;
            esac
            if [ "$at" -lt "$now" ]; then
              rm -f "$f"
              continue
            fi
            n=$((n + 1))
          done
          printf '%s\n' "$n"
        }
        # With no other job running here, kills every process of the job user: whatever an
        # earlier job left behind. With one running it does nothing, since the two can't be told
        # apart. Call it holding the lock, so no job starts in between.
        grove_jobs_sweep() {
          local round=0
          [ "$(grove_jobs_others)" = 0 ] || return 0
          while [ "$round" -lt 5 ] && pgrep -U _grovejob >/dev/null 2>&1; do
            pkill -KILL -U _grovejob >/dev/null 2>&1 || true
            round=$((round + 1))
            sleep 0.2
          done
        }
        # grove:jobs end

        # 1. This job's own leftovers, even while other jobs are running: the job user's processes
        # that still carry this allocation's id in their environment, which every process the job
        # started inherited. A process that dropped its environment is not found this way; step 2
        # gets it once the VM is idle.
        job_uid="$(id -u _grovejob 2>/dev/null || true)"
        if [ -n "$grove_job_id" ] && [ -n "$job_uid" ]; then
          round=0
          while [ "$round" -lt 3 ]; do
            pids="$(ps -x -ww -E -U _grovejob -o pid=,uid=,command= 2>/dev/null |
              awk -v uid="$job_uid" -v want="NOMAD_ALLOC_ID=$grove_job_id" '$2 == uid { for (i = 3; i <= NF; i++) if ($i == want) { print $1; break } }')"
            [ -n "$pids" ] || break
            echo "grove: killing processes this job left behind:" $pids
            kill -KILL $pids 2>/dev/null || true
            round=$((round + 1))
            sleep 0.2
          done
        fi

        # 2. If no other job is running in this VM, kill everything still running as the job user.
        # This job's record stays, for 15 minutes at most, until steps 3 and 4 are done: they
        # delete as the job user, and a job starting without seeing the record would kill them.
        if grove_jobs_lock; then
          grove_jobs_mark 900 || true
          grove_jobs_sweep
          grove_jobs_unlock
        else
          echo "grove: could not use $grove_jobs; leftover processes of the job user were not swept" >&2
        fi

        # 3. The job's home, with whatever it wrote there (tool logins, caches). Deleted as the
        # job user, from /, so nothing the job put in its place can point root anywhere.
        if [ -n "$${NOMAD_ALLOC_DIR:-}" ]; then
          (cd / && sudo -n -u _grovejob /bin/rm -rf -- "$NOMAD_ALLOC_DIR/data/grove/home") || true
          # 4. The same for its checkout, build output and temp files, all but ./artifacts, which the
          # control plane reads after this. Nomad keeps an ended job's log only as long as it keeps
          # this directory, and gigabytes of leftovers fill the VM's disk until it deletes both.
          grove_work="$NOMAD_ALLOC_DIR/data/grove/work"
          (cd / && sudo -n -u _grovejob /usr/bin/find "$grove_work" "$(dirname "$NOMAD_ALLOC_DIR")/main/tmp" -mindepth 1 -maxdepth 1 ! -path "$grove_work/artifacts" -exec /bin/rm -rf -- {} +) 2>/dev/null || true
        fi

        # 5. This job is over: drop its record, and sweep again if that leaves the VM idle.
        if grove_jobs_lock; then
          rm -f "$grove_jobs/$grove_job_id"
          grove_jobs_sweep
          grove_jobs_unlock
        fi
        exit 0
        EOF
        destination = "local/cleanup.sh"
        perms       = "0700"
      }

      resources {
        cpu    = {{if .CPU}}{{.CPU}}{{else}}2000{{end}}
        memory = {{if .Memory}}{{.Memory}}{{else}}4096{{end}}
      }
    }
{{end}}
  }
}
