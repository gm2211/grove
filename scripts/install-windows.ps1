# grove GPU node for Windows: run your NVIDIA card's CUDA jobs for grove.
#
# From an administrator PowerShell, one line:
#
#   irm https://raw.githubusercontent.com/gm2211/grove/main/scripts/install-windows.ps1 | iex
#
# It makes a WSL2 distro named "grove" (Ubuntu 24.04, checksum-verified) that runs, as root inside
# it, Docker with the NVIDIA runtime, a Nomad client in the fleet's cuda pool and `grove gpu-node
# run`; finds your grove control plane on your tailnet; and asks it to approve this PC. You then
# press Approve on the grove Map. See docs/GPU.md "Windows and Linux GPU nodes".
#
# What it changes on Windows, and nothing else:
#   - installs WSL if it is missing (one reboot; setup carries on by itself when you log back in);
#   - sets networkingMode=mirrored in %UserProfile%\.wslconfig (WSL then shares this PC's network,
#     Tailscale included, which is how the node reaches the control plane), and restarts WSL;
#   - a scheduled task "grove GPU node" that keeps the distro running while you are logged in. It
#     stores no password: the cost is that after a reboot the node is offline until you log in;
#   - turns off sleep on AC power (powercfg standby-timeout-ac 0), so jobs aren't cut off.
#
# The distro can't reach Windows: no drive mounts and no Windows interop (/etc/wsl.conf).
#
# Or from a Mac on the same tailnet: `grove setup --remote <this PC>` runs this over the PC's
# built-in OpenSSH server and approves the join itself.
#
# Options (set as variables before the line, e.g. $GroveServer = 'http://100.64.0.1:6130'):
#   $GroveServer     the control plane's join URL (default: found on your tailnet)
#   $GroveName       this node's name (default: this PC's Tailscale name)
#   $GroveUninstall  $true removes the distro and the scheduled task
#   $GroveRemote     $true when `grove setup --remote` runs it: no logon resume task, and a reboot
#                    exits 3010 for the Mac to wait out and run it again

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$Distro = 'grove'
$ScriptUrl = 'https://raw.githubusercontent.com/gm2211/grove/main/scripts/install-windows.ps1'
$InstallSh = 'https://raw.githubusercontent.com/gm2211/grove/main/scripts/install.sh'
$RootfsBase = 'https://cloud-images.ubuntu.com/wsl/releases/24.04/current'
$RootfsFile = 'ubuntu-noble-wsl-amd64-wsl.rootfs.tar.gz'
$Home_ = Join-Path $env:ProgramData 'grove'
$TaskName = 'grove GPU node'
$ResumeTask = 'grove GPU node setup (resume)'

# Write-Host on purpose: this runs as `irm | iex` and from functions whose output is their result
# (Write-WslConfig's), so progress must go to the console, never to the pipeline.
function Say {
  [Diagnostics.CodeAnalysis.SuppressMessageAttribute('PSAvoidUsingWriteHost', '', Justification = 'Console progress, kept out of function results')]
  param($msg)
  Write-Host "==> $msg" -ForegroundColor Cyan
}
function Die {
  [Diagnostics.CodeAnalysis.SuppressMessageAttribute('PSAvoidUsingWriteHost', '', Justification = 'Console error before throwing')]
  param($msg)
  Write-Host "error: $msg" -ForegroundColor Red
  throw $msg
}

function Test-Admin {
  $id = [Security.Principal.WindowsIdentity]::GetCurrent()
  (New-Object Security.Principal.WindowsPrincipal $id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Invoke-Wsl {
  param([Parameter(ValueFromRemainingArguments = $true)] [string[]] $WslArgs)
  & wsl.exe @WslArgs
  if ($LASTEXITCODE -ne 0) { Die "wsl.exe $($WslArgs -join ' ') failed (exit $LASTEXITCODE)" }
}

# wsl.exe prints UTF-16; this reads its distro list as plain names.
function Get-WslDistro {
  $old = [Console]::OutputEncoding
  try {
    [Console]::OutputEncoding = [Text.Encoding]::Unicode
    $out = & wsl.exe --list --quiet 2>$null
  } finally { [Console]::OutputEncoding = $old }
  if ($LASTEXITCODE -ne 0) { return @() }
  @($out | ForEach-Object { $_.Trim([char]0, ' ') } | Where-Object { $_ })
}

function Get-Tailscale {
  $ts = Get-Command tailscale.exe -ErrorAction SilentlyContinue
  if ($ts) { return $ts.Source }
  $p = Join-Path $env:ProgramFiles 'Tailscale\tailscale.exe'
  if (Test-Path $p) { return $p }
  Die 'Tailscale is not installed on this PC; install it from https://tailscale.com/download/windows and sign in to your tailnet'
}

# The grove control plane's join URL: the one peer on the tailnet that answers grove's healthz on
# port 6130 and knows GPU nodes.
function Find-Grove($status) {
  $found = @()
  foreach ($peer in $status.Peer.PSObject.Properties.Value) {
    if (-not $peer.Online) { continue }
    foreach ($ip in $peer.TailscaleIPs) {
      if ($ip -notmatch '^\d+\.\d+\.\d+\.\d+$') { continue }
      $base = "http://${ip}:6130"
      try {
        $h = Invoke-RestMethod -Uri "$base/api/v1/healthz" -TimeoutSec 2
        if ($h.orchard -or $h.nomad) {
          if ($h.features -notcontains 'gpu-node') {
            Say "$($peer.HostName) runs a grove that predates GPU nodes; it updates itself within the hour"
            continue
          }
          $found += [pscustomobject]@{ Url = $base; Name = $peer.HostName }
        }
      } catch { Write-Verbose "no grove answers at $($base): $_" }
    }
  }
  if ($found.Count -eq 0) { Die 'found no grove control plane on your tailnet (is it online? set $GroveServer to its join URL)' }
  if ($found.Count -gt 1) { Say "several control planes answer; using $($found[0].Name) (set `$GroveServer to choose)" }
  $found[0].Url
}

function Write-WslConfig {
  $path = Join-Path $env:UserProfile '.wslconfig'
  $lines = @()
  if (Test-Path $path) { $lines = @(Get-Content $path) }
  $out = New-Object System.Collections.Generic.List[string]
  $section = ''
  $inWsl2 = $false
  $done = $false
  foreach ($line in $lines) {
    if ($line -match '^\s*\[(.+)\]\s*$') {
      if ($inWsl2 -and -not $done) { $out.Add('networkingMode=mirrored'); $done = $true }
      $section = $Matches[1].Trim().ToLower()
      $inWsl2 = ($section -eq 'wsl2')
      $out.Add($line)
      continue
    }
    if ($inWsl2 -and $line -match '^\s*networkingMode\s*=') {
      if (-not $done) { $out.Add('networkingMode=mirrored'); $done = $true }
      continue
    }
    $out.Add($line)
  }
  if (-not $done) {
    if (-not $inWsl2) { $out.Add('[wsl2]') }
    $out.Add('networkingMode=mirrored')
  }
  $new = ($out -join "`r`n") + "`r`n"
  $old = ''
  if (Test-Path $path) { $old = [IO.File]::ReadAllText($path) }
  if ($new -ne $old) {
    [IO.File]::WriteAllText($path, $new)
    return $true
  }
  $false
}

function Register-KeepAlive {
  $user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
  $conhost = Join-Path $env:SystemRoot 'System32\conhost.exe'
  $action = New-ScheduledTaskAction -Execute $conhost -Argument "--headless wsl.exe -d $Distro -u root --exec /bin/sleep infinity"
  $trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
  # Interactive: runs only while you are logged on, so no password is stored anywhere.
  $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
  $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -StartWhenAvailable
  Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force | Out-Null
  # Starts now only if you are logged in at the PC; otherwise at your next logon.
  try { Start-ScheduledTask -TaskName $TaskName } catch { Write-Verbose "not started now, so it starts at the next logon: $_" }
}

# C:\ProgramData\grove holds a script that runs elevated: only Administrators and SYSTEM may
# change it (ProgramData lets any user create files in a new folder by default).
function Initialize-GroveHome {
  New-Item -ItemType Directory -Force -Path $Home_ | Out-Null
  & icacls.exe $Home_ /inheritance:r /grant:r '*S-1-5-32-544:(OI)(CI)F' '*S-1-5-18:(OI)(CI)F' | Out-Null
}

function Register-Resume {
  Initialize-GroveHome
  $saved = Join-Path $Home_ 'install-windows.ps1'
  Invoke-WebRequest -UseBasicParsing -Uri $ScriptUrl -OutFile $saved
  $user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
  $vars = ''
  if ($GroveServer) { $vars += "`$GroveServer='$GroveServer'; " }
  if ($GroveName) { $vars += "`$GroveName='$GroveName'; " }
  $cmd = "$vars& '$saved'; Unregister-ScheduledTask -TaskName '$ResumeTask' -Confirm:`$false"
  $action = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument "-NoProfile -ExecutionPolicy Bypass -NoExit -Command `"$cmd`""
  $trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
  $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Highest
  Register-ScheduledTask -TaskName $ResumeTask -Action $action -Trigger $trigger -Principal $principal -Force | Out-Null
}

function Uninstall-GroveNode {
  Say 'removing the grove GPU node'
  Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue
  if ((Get-WslDistro) -contains $Distro) { Invoke-Wsl --unregister $Distro }
  Say 'done. The control plane forgets the node when you revoke it on the Map (Access).'
}

function Install-GroveNode {
  if (-not (Test-Admin)) { Die 'run this from PowerShell opened as administrator (right-click, Run as administrator)' }
  if ($GroveUninstall) { Uninstall-GroveNode; return }

  $build = [Environment]::OSVersion.Version.Build
  if ($build -lt 22621) { Die "Windows build ${build}: a GPU node needs Windows 11 22H2 or later (WSL's mirrored networking)" }
  $smi = Join-Path $env:SystemRoot 'System32\nvidia-smi.exe'
  if (-not (Test-Path $smi)) { Die 'no NVIDIA driver: install the GeForce or Studio driver from https://www.nvidia.com/Download/index.aspx, then run this again' }
  $gpu = (& $smi --query-gpu=name,memory.total --format=csv,noheader) -join '; '
  Say "GPU: $gpu"

  $tsExe = Get-Tailscale
  $status = (& $tsExe status --json) | ConvertFrom-Json
  if ($status.BackendState -ne 'Running') { Die 'Tailscale is not connected; sign in to your tailnet, then run this again' }
  $server = $GroveServer
  if (-not $server) { $server = Find-Grove $status }
  $name = $GroveName
  if (-not $name) { $name = ($status.Self.DNSName -split '\.')[0] }
  if (-not $name) { $name = $env:COMPUTERNAME.ToLower() }
  if ($name -notmatch '^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$') { Die "node name '$name' is not a plain name; set `$GroveName" }
  Say "control plane: $server, this node: $name"

  & wsl.exe --status *> $null
  if ($LASTEXITCODE -ne 0) {
    Say 'installing WSL (Windows needs one reboot for it)'
    & wsl.exe --install --no-distribution
    if ($GroveRemote) {
      Say 'rebooting in 10 seconds to finish installing WSL; the Mac carries on when the PC is back'
      & shutdown.exe /r /t 10 /c 'grove: rebooting to finish installing WSL'
      exit 3010
    }
    Register-Resume
    Say 'rebooting in 60 seconds; setup carries on by itself when you log back in (cancel with: shutdown /a)'
    & shutdown.exe /r /t 60 /c 'grove: rebooting to finish installing WSL; setup resumes when you log in'
    return
  }
  & wsl.exe --update *> $null

  $restartWsl = Write-WslConfig
  if ($restartWsl) { Say 'set networkingMode=mirrored in .wslconfig' }

  if ((Get-WslDistro) -notcontains $Distro) {
    Say 'downloading Ubuntu 24.04 for WSL (verified against Canonical''s SHA256SUMS)'
    Initialize-GroveHome
    $dir = Join-Path $Home_ 'wsl'
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    $tar = Join-Path $Home_ $RootfsFile
    Invoke-WebRequest -UseBasicParsing -Uri "$RootfsBase/$RootfsFile" -OutFile $tar
    # Windows PowerShell 5.1 returns .Content as bytes for a non-text content type (SHA256SUMS is
    # served as application/octet-stream), which matched no line and refused every download.
    $sums = [Text.Encoding]::UTF8.GetString((Invoke-WebRequest -UseBasicParsing -Uri "$RootfsBase/SHA256SUMS").RawContentStream.ToArray())
    $want = ($sums -split "`n" | Where-Object { $_ -match "\s\*?$([regex]::Escape($RootfsFile))\s*$" } | ForEach-Object { ($_ -split '\s+')[0] }) | Select-Object -First 1
    $got = (Get-FileHash -Algorithm SHA256 $tar).Hash.ToLower()
    if (-not $want -or $got -ne $want.ToLower()) { Remove-Item $tar; Die "Ubuntu image checksum mismatch (got $got, want $want)" }
    Invoke-Wsl -WslArgs '--import', $Distro, $dir, $tar, '--version', '2'
    Remove-Item $tar
  }

  # No Windows drives, no Windows programs, systemd on: the distro is a sealed Linux machine.
  $wslConf = "[boot]`nsystemd=true`n`n[automount]`nenabled=false`nmountFsTab=false`n`n[interop]`nenabled=false`nappendWindowsPath=false`n`n[user]`ndefault=root`n`n[network]`nhostname=$name`n"
  $wslConf | & wsl.exe -d $Distro -u root -- sh -c 'cat > /etc/wsl.conf.new && mv /etc/wsl.conf.new /etc/wsl.conf'
  if ($LASTEXITCODE -ne 0) { Die 'could not write /etc/wsl.conf in the grove distro' }
  if ($restartWsl) { & wsl.exe --shutdown } else { & wsl.exe --terminate $Distro }

  Register-KeepAlive
  Say "keep-alive: scheduled task '$TaskName' (runs while you are logged in; no password stored)"
  & powercfg.exe /change standby-timeout-ac 0
  Say 'sleep on AC power turned off'

  Say 'installing grove, Docker, the NVIDIA container toolkit and Nomad in the distro'
  $boot = "set -e; curl -fsSL --proto '=https' --tlsv1.2 '$InstallSh' | sh; exec /usr/local/bin/grove gpu-node setup --server '$server' --name '$name'"
  & wsl.exe -d $Distro -u root -- sh -c $boot
  if ($LASTEXITCODE -ne 0) { Die "the GPU node setup inside WSL failed (exit $LASTEXITCODE); run this again to retry" }
  Say 'done'
}

Install-GroveNode
