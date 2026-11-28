param(
  [string]$Name = "",
  [Alias('GodCode','AuthCode')][string]$Token = "",
  [Alias('AuthCodeFile')][string]$TokenFile = $env:REACH_AUTH_CODE_FILE,
  [Alias('User')][string]$TargetUser = "",
  [string]$ApiUrl = $(if ($env:REACH_API_URL) { $env:REACH_API_URL } else { "https://tunnels.your-domain.example" }),
  [ValidateSet('auto','direct','websocket')][string]$Transport = $(if ($env:REACH_TRANSPORT) { $env:REACH_TRANSPORT } else { "auto" }),
  [string]$Version = $(if ($env:REACH_AGENT_VERSION) { $env:REACH_AGENT_VERSION } else { "0.1.0-alpha" }),
  [switch]$Yes,
  # Install Windows OpenSSH Server if missing, or enable it if it is set to
  # Disabled/Manual. It listens on all interfaces; Reach only needs
  # loopback, so this is opt-in (daybreak P1-5, round 3 P1-D).
  [switch]$InstallOpenSSH,
  [switch]$Repair,
  [switch]$UpdateAgent,
  [switch]$Uninstall,
  [switch]$Reinstall
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

# Agent hashes pinned at publish time by scripts/deploy-jason.sh from the
# Minisign-verified release manifest. Windows PowerShell 5.1 has no Ed25519
# verifier, so this pin (not the same-origin checksums.txt) is what a fresh
# install trusts (daybreak P1-5). An empty pin refuses to install unless
# REACH_ALLOW_UNVERIFIED=1 is set.
$ReachPinnedVersion = ''
$ReachPinnedSha256s = ''

function Log([string]$Message) { Write-Host "[reach] $Message" -ForegroundColor Cyan }
function Warn([string]$Message) { Write-Warning "[reach] $Message" }
function Die([string]$Message) { Write-Error "[reach] $Message"; exit 1 }

function Test-ReachAdmin {
  $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
  $principal = New-Object Security.Principal.WindowsPrincipal($identity)
  return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-ReachAgentAsset {
  try {
    $arch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()
  } catch {
    $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
  }
  if ($env:PROCESSOR_ARCHITEW6432 -and $arch -match '^(X86|x86)$') { $arch = $env:PROCESSOR_ARCHITEW6432 }
  switch -Regex ($arch) {
    '^(X64|AMD64)$' { return 'reach-agent_windows_amd64.exe' }
    '^(Arm64|ARM64)$' { return 'reach-agent_windows_arm64.exe' }
    default { Die "Unsupported Windows architecture: $arch" }
  }
}

function Ensure-ReachWindowsCapability([string]$Name, [string]$Label) {
  $cap = Get-WindowsCapability -Online -Name $Name -ErrorAction SilentlyContinue
  if (-not $cap) {
    Die "$Label Windows capability is not available on this OS. Reach Windows targets require Windows 10/Server build 1809+ or a manually installed OpenSSH."
  }
  if ($cap.State -ne 'Installed') {
    Log "Installing $Label optional feature (may require Windows Update / Features on Demand access)"
    Add-WindowsCapability -Online -Name $Name | Out-Null
  }
}

function Add-ReachOpenSSHPath {
  $candidates = @(
    (Join-Path $env:WINDIR 'System32\OpenSSH'),
    (Join-Path $env:WINDIR 'Sysnative\OpenSSH')
  )
  foreach ($openSshDir in $candidates) {
    if ((Test-Path -LiteralPath $openSshDir) -and (($env:Path -split ';') -notcontains $openSshDir)) {
      $env:Path = $env:Path + ';' + $openSshDir
    }
  }
}

# Test-ReachOpenSSHPolicy: read-only check of the host sshd policy. Returns
# an error message when a system install would be refused, or '' when it
# may proceed. Changes nothing, so it can run before any uninstall
# (astra R3-09).
function Test-ReachOpenSSHPolicy {
  $svc = Get-Service -Name sshd -ErrorAction SilentlyContinue
  if (-not $svc) {
    if (-not $InstallOpenSSH) {
      return "Windows OpenSSH Server is not installed. Installing it opens port 22 on all interfaces. Rerun with -InstallOpenSSH if you accept that (and firewall port 22), or run setup.ps1 without Administrator to use Reach's loopback-only built-in SSH server."
    }
    return ''
  }
  $mode = (Get-CimInstance Win32_Service -Filter "Name='sshd'").StartMode
  if ($mode -ne 'Auto' -and -not $InstallOpenSSH) {
    return "Windows OpenSSH Server is installed but its StartupType is $mode. Reach will not enable it (it listens on all interfaces). Rerun with -InstallOpenSSH to enable it, or run setup.ps1 without Administrator to use Reach's loopback-only built-in SSH server."
  }
  return ''
}

function Ensure-ReachOpenSSHServer {
  Log "Checking Windows OpenSSH Client/Server"
  Add-ReachOpenSSHPath
  if (-not (Get-Command ssh-keygen.exe -ErrorAction SilentlyContinue)) {
    Ensure-ReachWindowsCapability 'OpenSSH.Client~~~~0.0.1.0' 'OpenSSH.Client'
  }
  $svc = Get-Service -Name sshd -ErrorAction SilentlyContinue
  if (-not $svc) {
    if (-not $InstallOpenSSH) {
      Die "Windows OpenSSH Server is not installed. Installing it opens port 22 on all interfaces. Rerun with -InstallOpenSSH if you accept that (and firewall port 22), or run setup.ps1 without Administrator to use Reach's loopback-only built-in SSH server."
    }
    Warn "Installing Windows OpenSSH Server; it listens on all interfaces. Restrict port 22 in Windows Firewall if this PC should not accept SSH from the network."
    Ensure-ReachWindowsCapability 'OpenSSH.Server~~~~0.0.1.0' 'OpenSSH.Server'
    $svc = Get-Service -Name sshd -ErrorAction SilentlyContinue
  }
  if (-not $svc) { Die "sshd service was not found after OpenSSH Server installation" }
  Add-ReachOpenSSHPath

  # Same policy as reach-agent (cmd/reach-agent/sshd_policy.go, daybreak
  # round 3 P1-D): a Disabled or Manual sshd is the administrator's choice
  # and is only changed with -InstallOpenSSH.
  $mode = (Get-CimInstance Win32_Service -Filter "Name='sshd'").StartMode
  if ($mode -ne 'Auto') {
    if (-not $InstallOpenSSH) {
      Die "Windows OpenSSH Server is installed but its StartupType is $mode. Reach will not enable it (it listens on all interfaces). Rerun with -InstallOpenSSH to enable it, or run setup.ps1 without Administrator to use Reach's loopback-only built-in SSH server."
    }
    Warn "Setting Windows OpenSSH Server (StartupType $mode) to Automatic because -InstallOpenSSH was given; it listens on all interfaces."
    Set-Service -Name sshd -StartupType Automatic
  }
  if ((Get-Service -Name sshd).Status -ne 'Running') {
    Start-Service -Name sshd
  }

  $deadline = (Get-Date).AddSeconds(15)
  while ((Get-Date) -lt $deadline) {
    $tcp = Test-NetConnection -ComputerName 127.0.0.1 -Port 22 -WarningAction SilentlyContinue
    if ($tcp.TcpTestSucceeded) { return }
    Start-Sleep -Milliseconds 500
  }
  Die "OpenSSH Server did not begin listening on 127.0.0.1:22"
}

function Get-ReachChecksum([string]$ChecksumsPath, [string]$Asset) {
  foreach ($line in Get-Content -LiteralPath $ChecksumsPath) {
    $parts = $line -split '\s+'
    if ($parts.Count -ge 2 -and ($parts[-1].TrimStart('*') -eq $Asset)) {
      return $parts[0].ToLowerInvariant()
    }
  }
  Die "No checksum found for $Asset"
}

# Streams the download with a byte ceiling and a timeout, refuses redirects,
# and checks the URL before every request (daybreak P3-4). Invoke-WebRequest
# -OutFile had no size limit and followed redirects.
function Invoke-ReachDownload([string]$Url, [string]$OutFile, [long]$MaxBytes = 134217728) {
  if (-not (Test-ReachApiUrl $Url)) { Die "refusing to download from $Url" }
  Log "Downloading $Url"
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
  $req = [Net.HttpWebRequest]::Create($Url)
  $req.AllowAutoRedirect = $false
  $req.Timeout = 60000
  $req.ReadWriteTimeout = 60000
  $resp = $null
  try {
    $resp = $req.GetResponse()
    if ([int]$resp.StatusCode -ne 200) { Die "download $Url returned HTTP $([int]$resp.StatusCode)" }
    if ($resp.ContentLength -gt $MaxBytes) { Die "download $Url is larger than $MaxBytes bytes" }
    $in = $resp.GetResponseStream()
    $out = [IO.File]::Open($OutFile, [IO.FileMode]::Create, [IO.FileAccess]::Write, [IO.FileShare]::None)
    try {
      $buf = New-Object byte[] 65536
      [long]$total = 0
      while (($n = $in.Read($buf, 0, $buf.Length)) -gt 0) {
        $total += $n
        if ($total -gt $MaxBytes) { Die "download $Url exceeded $MaxBytes bytes" }
        $out.Write($buf, 0, $n)
      }
    } finally {
      $out.Close()
      $in.Close()
    }
  } finally {
    if ($resp) { $resp.Close() }
  }
}

# Test-ReachApiUrl parses the URL and compares the host exactly, so
# http://localhost.evil.example and userinfo tricks are rejected (astra P2-11).
function Test-ReachApiUrl([string]$Url) {
  $uri = $null
  if (-not [Uri]::TryCreate($Url, [UriKind]::Absolute, [ref]$uri)) { return $false }
  if ($uri.UserInfo) { return $false }
  if ($uri.Scheme -eq 'https') { return [bool]$uri.Host }
  if ($uri.Scheme -eq 'http') { return @('127.0.0.1', 'localhost', '[::1]') -contains $uri.Host.ToLowerInvariant() }
  return $false
}

function Get-ReachPinnedHash([string]$Asset) {
  if (-not $ReachPinnedSha256s -or $ReachPinnedVersion -ne $Version) { return $null }
  foreach ($pin in ($ReachPinnedSha256s -split '\s+')) {
    $parts = $pin -split '=', 2
    if ($parts.Count -eq 2 -and $parts[0] -eq $Asset) { return $parts[1].ToLowerInvariant() }
  }
  return $null
}

function Save-ReachAgentCandidate([string]$Destination) {
  if (-not (Test-ReachApiUrl $ApiUrl)) { Die "API URL must be https:// (plain http only for exactly 127.0.0.1 or localhost): $ApiUrl" }
  $asset = Get-ReachAgentAsset
  $baseUrl = ($ApiUrl.TrimEnd('/')) + "/downloads/reach-agent/v$Version"
  $dir = Split-Path -Parent $Destination
  if (-not $dir) { $dir = '.' }
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  Invoke-ReachDownload "$baseUrl/$asset" $Destination
  $actual = (Get-FileHash -LiteralPath $Destination -Algorithm SHA256).Hash.ToLowerInvariant()
  $pinned = Get-ReachPinnedHash $asset
  if ($pinned) {
    if ($actual -ne $pinned) { Die "reach-agent checksum does not match the hash pinned from the signed release manifest" }
    Log "Verified reach-agent against the hash pinned from the signed release manifest"
    return
  }
  if ($env:REACH_ALLOW_UNVERIFIED -ne '1') {
    Die "setup.ps1 has no pinned hash for $asset version $Version; refusing to run an unverified binary. Set REACH_ALLOW_UNVERIFIED=1 only if you trust this server."
  }
  Warn "REACH_ALLOW_UNVERIFIED=1: checking only the same-origin checksums.txt"
  $checksums = Join-Path $dir 'checksums.txt'
  Invoke-ReachDownload "$baseUrl/checksums.txt" $checksums 65536
  $expected = Get-ReachChecksum $checksums $asset
  if ($actual -ne $expected) { Die "reach-agent checksum mismatch: got $actual expected $expected" }
}

if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) {
  Die "setup.ps1 supports Windows only"
}
if ($PSVersionTable.PSVersion.Major -lt 5 -or ($PSVersionTable.PSVersion.Major -eq 5 -and $PSVersionTable.PSVersion.Minor -lt 1)) {
  Die "PowerShell 5.1 or later is required"
}
if ([Environment]::OSVersion.Version.Build -lt 17763) {
  Die "Windows 10 / Windows Server build 1809 (17763) or later is required for built-in OpenSSH Server"
}
# Not elevated -> per-user install: files under %LOCALAPPDATA%\Reach, no
# OpenSSH Server (reach-agent serves SSH itself on loopback), logon task.
$UserMode = -not (Test-ReachAdmin)
$InstallMode = if ($UserMode) { 'user' } else { 'system' }

if (-not $TargetUser) { $TargetUser = $env:USERNAME }
if (-not $TargetUser) { Die "Could not determine target user; pass -TargetUser" }
if (-not $Token -and $TokenFile -and (Test-Path -LiteralPath $TokenFile)) {
  $Token = (Get-Content -LiteralPath $TokenFile -Raw).Trim()
}
if ($Token) { Warn "auth codes passed to setup.ps1 may be visible in process history; prefer -TokenFile for shared machines." }

if ($UserMode) {
  $LocalAppDataRoot = if ($env:LOCALAPPDATA) { $env:LOCALAPPDATA } else { Join-Path $env:USERPROFILE 'AppData\Local' }
  $InstallDir = Join-Path $LocalAppDataRoot 'Reach'
  $ProgramDataDir = $InstallDir
  $DataDir = Join-Path $InstallDir 'data'
  Log "Not running as Administrator: per-user install in $InstallDir"
} else {
  $ProgramFilesRoot = if ($env:ProgramW6432) { $env:ProgramW6432 } elseif ($env:ProgramFiles) { $env:ProgramFiles } else { 'C:\Program Files' }
  $ProgramDataRoot = if ($env:ProgramData) { $env:ProgramData } else { 'C:\ProgramData' }
  $InstallDir = Join-Path $ProgramFilesRoot 'Reach'
  $ProgramDataDir = Join-Path $ProgramDataRoot 'Reach'
  $DataDir = $ProgramDataDir
}
$AgentPath = Join-Path $InstallDir 'reach-agent.exe'

# Windows enrollment is paused (Stage 5 publishes Linux/macOS agents only;
# the Windows agent's authorized_keys handling has not been verified on a
# real Windows host). Refuse install, reinstall and update before anything
# is removed, so an existing Windows agent keeps running. Uninstall and
# repair still work with the agent that is already installed.
if (-not $Uninstall -and -not ($Repair -and -not $UpdateAgent)) {
  Die "Windows install, reinstall and agent update are paused on this Reach hub; the installed agent (if any) was left untouched. Use -Repair or -Uninstall, or ask the operator."
}

# A reinstall must not remove the working agent and then refuse to install
# the new one: check the sshd policy first (astra R3-09).
if ($Reinstall -and -not $UserMode) {
  $policyError = Test-ReachOpenSSHPolicy
  if ($policyError) { Die "Reinstall refused before removing anything: $policyError" }
}

if ($Uninstall -or $Reinstall) {
  Log "Uninstalling existing Reach Windows agent"
  $agentUninstallFailed = $false
  $needsFallbackUninstall = $false
  $installEnvPath = Join-Path $ProgramDataDir 'install.env'
  if (Test-Path -LiteralPath $AgentPath) {
    try {
      & $AgentPath uninstall --mode $InstallMode --yes --config-dir $ProgramDataDir --data-dir $DataDir --agent-path $AgentPath
      if ($LASTEXITCODE -ne 0) { $needsFallbackUninstall = $true }
    } catch {
      $needsFallbackUninstall = $true
      Warn "reach-agent uninstall returned: $_"
    }
  } elseif (Test-Path -LiteralPath $installEnvPath) {
    $needsFallbackUninstall = $true
    Warn "installed reach-agent binary is missing but install metadata exists; using cleanup fallback"
  }
  if ($needsFallbackUninstall) {
    Warn "installed reach-agent could not uninstall itself; downloading current agent for cleanup fallback"
    $fallbackTmp = Join-Path ([IO.Path]::GetTempPath()) ("reach-uninstall-" + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Force -Path $fallbackTmp | Out-Null
    try {
      $fallbackAgent = Join-Path $fallbackTmp 'reach-agent.exe'
      Save-ReachAgentCandidate $fallbackAgent
      & $fallbackAgent uninstall --mode $InstallMode --yes --config-dir $ProgramDataDir --data-dir $DataDir --agent-path $AgentPath
      if ($LASTEXITCODE -ne 0) { $agentUninstallFailed = $true }
    } finally {
      Remove-Item -LiteralPath $fallbackTmp -Recurse -Force -ErrorAction SilentlyContinue
    }
  }
  try {
    if ($UserMode) {
      $task = Get-ScheduledTask -TaskName 'reach-agent-user' -ErrorAction SilentlyContinue
      if ($task) {
        Stop-ScheduledTask -TaskName 'reach-agent-user' -ErrorAction SilentlyContinue
        Unregister-ScheduledTask -TaskName 'reach-agent-user' -Confirm:$false
      }
    } else {
      $task = Get-ScheduledTask -TaskPath '\Reach\' -TaskName 'reach-agent' -ErrorAction SilentlyContinue
      if ($task) {
        Stop-ScheduledTask -TaskPath '\Reach\' -TaskName 'reach-agent' -ErrorAction SilentlyContinue
        Unregister-ScheduledTask -TaskPath '\Reach\' -TaskName 'reach-agent' -Confirm:$false
      }
    }
  } catch { Warn "Task Scheduler cleanup returned: $_" }
  if ($agentUninstallFailed) {
    Die "reach-agent uninstall failed; preserving $ProgramDataDir so authorized_keys cleanup can be retried"
  }
  Remove-Item -LiteralPath $AgentPath -Force -ErrorAction SilentlyContinue
  Remove-Item -LiteralPath $ProgramDataDir -Recurse -Force -ErrorAction SilentlyContinue
  if ($Uninstall) { Log "Reach uninstall complete"; exit 0 }
}

if ($Repair -and -not $UpdateAgent) {
  if (-not (Test-Path -LiteralPath $AgentPath)) { Die "$AgentPath is missing; rerun setup.ps1 install" }
  $cfg = Join-Path $ProgramDataDir 'agent.yaml'
  & $AgentPath check --config $cfg
  if ($UserMode) {
    Start-Process -FilePath $AgentPath -ArgumentList @('run', '--config', ('"' + $cfg + '"')) -WindowStyle Hidden
    Log "Repair requested; reach-agent started in the background."
  } else {
    Start-ScheduledTask -TaskPath '\Reach\' -TaskName 'reach-agent'
    Log "Repair requested; reach-agent scheduled task started."
  }
  exit 0
}
if ($Repair -and $UpdateAgent) {
  Die "Windows self-update is not supported yet; use -Reinstall to replace the agent binary."
}

$tmp = Join-Path ([IO.Path]::GetTempPath()) ("reach-setup-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path $tmp | Out-Null
try {
  $candidate = Join-Path $tmp 'reach-agent.exe'
  Save-ReachAgentCandidate $candidate

  if (-not $UserMode) { Ensure-ReachOpenSSHServer }

  Log "Installing reach-agent to $AgentPath"
  New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
  New-Item -ItemType Directory -Force -Path $ProgramDataDir | Out-Null
  Copy-Item -LiteralPath $candidate -Destination $AgentPath -Force

  $installArgs = @('install', '--mode', $InstallMode, '--agent-path', $AgentPath, '--api-url', $ApiUrl, '--transport', $Transport, '--target-user', $TargetUser)
  if ($UserMode) { $installArgs += @('--config-dir', $ProgramDataDir, '--data-dir', $DataDir) }
  if ($Name) { $installArgs += @('--name', $Name) }
  if ($Token) { $installArgs += @('--token', $Token) }
  if ($Yes) { $installArgs += '--yes' }
  if ($InstallOpenSSH) { $installArgs += '--install-openssh' }

  Log "Handing off to reach-agent install"
  & $AgentPath @installArgs
  exit $LASTEXITCODE
} finally {
  Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
}
