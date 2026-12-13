## Test job for one VM — rendered by the grove server (package nomadprobe) with {Name, NodePool,
## NodeID, RunnerImage, MacOS, Xcode}, registered, watched and purged by the control plane when a
## worker's own `grove worker verify` / `grove setup` / `grove doctor --fix` asks for it (spec S25).
##
## It is NOT one of the dispatched kinds: no payload, no meta, no env, nothing a caller chose. It
## runs one fixed command on exactly one node, the one the control plane picked from Orchard's VM
## on the requesting worker, to prove that VM can run a job at all. It is never placement.

job "{{.Name}}" {
  datacenters = ["dc1"]
  type        = "batch"
{{if .NodePool}}  node_pool   = "{{.NodePool}}"
{{end}}
  constraint {
    attribute = "${node.unique.id}"
    value     = "{{.NodeID}}"
  }

  reschedule {
    attempts  = 0
    unlimited = false
  }

  group "probe" {
    restart {
      attempts = 0
      mode     = "fail"
    }

    # A lost allocation is not replaced: the control plane purges the job either way.
    disconnect {
      lost_after = "10m"
      replace    = false
    }

    task "probe" {
{{if .MacOS}}      # macOS guests have no container runtime. Like every shell job, it runs as the
      # unprivileged job user the fleet startup script creates, never as the Nomad client's root.
      driver = "raw_exec"
      user   = "_grovejob"

      config {
{{if .Xcode}}        command = "/usr/bin/xcodebuild"
        args    = ["-version"]
{{else}}        command = "/bin/echo"
        args    = ["grove-probe-ok"]
{{end}}      }
{{else}}      driver = "docker"

      config {
        image       = "{{.RunnerImage}}"
        command     = "sh"
        args        = ["-c", "echo grove-probe-ok"]
        dns_servers = ["1.1.1.1", "8.8.8.8"]
      }
{{end}}
      resources {
        cpu    = 50
        memory = 32
      }
    }
  }
}
