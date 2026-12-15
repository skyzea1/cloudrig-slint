# CloudRig One-Time Windows 11 / Windows Server Image Baker Script
# Run this as Administrator inside your cloud Windows VM ONCE before saving
# it as a private Custom Image (GCP) or AMI (AWS).
#
# Usage (PowerShell as Administrator):
#   powershell -ExecutionPolicy Bypass -File .\windows-bootstrap.ps1 -TailscaleAuthKey "tskey-auth-..."

param(
    [string]$TailscaleAuthKey = "",
    [string]$TailscaleHostname = "cloudrig-box",
    [string]$SunshineUser = "cloudrig",
    [string]$SunshinePass = "",
    [int]$IdleMin = 15,
    [int]$MaxSessionHours = 6
)

$ErrorActionPreference = "Stop"
if ([string]::IsNullOrWhiteSpace($SunshinePass)) {
    throw "SunshinePass is required. Pass -SunshinePass '<strong-password>'."
}
Write-Host "=== CloudRig Windows Cloud Gaming Image Setup ===" -ForegroundColor Cyan

# 1. Install Tailscale
Write-Host "`n[1/5] Installing Tailscale..." -ForegroundColor Yellow
if (-not (Test-Path "C:\Program Files\Tailscale\tailscale.exe")) {
    winget install --id Tailscale.Tailscale -e --accept-source-agreements --accept-package-agreements
}
Set-Service -Name "Tailscale" -StartupType Automatic -ErrorAction SilentlyContinue
Start-Service -Name "Tailscale" -ErrorAction SilentlyContinue
if ($TailscaleAuthKey -ne "") {
    $tsKeyFile = Join-Path $env:SystemRoot ("Temp\cloudrig-tskey-" + [guid]::NewGuid().ToString('N') + ".tmp")
    try {
        New-Item -ItemType File -Path $tsKeyFile -Force | Out-Null
        icacls $tsKeyFile /inheritance:r /grant:r "*S-1-5-18:F" "*S-1-5-32-544:F" | Out-Null
        [System.IO.File]::WriteAllText($tsKeyFile, $TailscaleAuthKey, (New-Object System.Text.UTF8Encoding($false)))
        & "C:\Program Files\Tailscale\tailscale.exe" up "--authkey=file:$tsKeyFile" --hostname="$TailscaleHostname" --unattended
    } finally {
        Remove-Item -LiteralPath $tsKeyFile -Force -ErrorAction SilentlyContinue
    }
}

# 2. Install Sunshine (Moonlight Host)
Write-Host "`n[2/5] Installing Sunshine Game Streaming Host..." -ForegroundColor Yellow
if (-not (Test-Path "C:\Program Files\Sunshine\sunshine.exe")) {
    winget install --id LizardByte.Sunshine -e --accept-source-agreements --accept-package-agreements
}
if (-not (Test-Path "C:\Program Files\Sunshine\sunshine.exe")) {
    throw "Sunshine binary missing after installation at C:\Program Files\Sunshine\sunshine.exe"
}
$sunConfDir = "C:\Program Files\Sunshine\config"
New-Item -ItemType Directory -Force -Path $sunConfDir | Out-Null
$sunConfPath = Join-Path $sunConfDir "sunshine.conf"
if (-not (Test-Path $sunConfPath)) {
    Set-Content -Path $sunConfPath -Value @(
        "origin_web_ui_allowed = lan",
        "packet_size = 1024",
        "adapter_name = NVIDIA"
    ) -Encoding Ascii
}
& "C:\Program Files\Sunshine\sunshine.exe" --creds $SunshineUser $SunshinePass *>$null
if ($LASTEXITCODE -ne 0) {
    throw "Sunshine credential configuration failed with exit code $LASTEXITCODE"
}
Set-Service -Name "SunshineService" -StartupType Automatic -ErrorAction SilentlyContinue
Restart-Service -Name "SunshineService" -ErrorAction SilentlyContinue

# 3. Allow Sunshine ports through Windows Firewall (scoped to Tailscale CGNAT IPv4/IPv6 + RFC 1918 private LAN)
Write-Host "`n[3/5] Configuring Windows Firewall for Sunshine/Moonlight..." -ForegroundColor Yellow
New-NetFirewallRule -DisplayName "CloudRig Sunshine TCP" -Direction Inbound -Protocol TCP -LocalPort 47984,47989,47990,48010 -RemoteAddress 100.64.0.0/10,fd7a:115c:a1e0::/48,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16 -Action Allow -ErrorAction SilentlyContinue | Out-Null
New-NetFirewallRule -DisplayName "CloudRig Sunshine UDP" -Direction Inbound -Protocol UDP -LocalPort 47998,47999,48000,48002,48010 -RemoteAddress 100.64.0.0/10,fd7a:115c:a1e0::/48,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16 -Action Allow -ErrorAction SilentlyContinue | Out-Null

# 4. Install 3-signal Layer 2 idle & max-session watchdog Scheduled Task
Write-Host "`n[4/5] Installing CloudRig 3-Signal Idle & Session Watchdog..." -ForegroundColor Yellow
$crDir = "C:\ProgramData\CloudRig"
New-Item -ItemType Directory -Force -Path $crDir | Out-Null
$watchdogCfg = @{
    IDLE_LIMIT = $IdleMin
    MAX_SESSION_HOURS = $MaxSessionHours
    BOOT_GRACE = 20
} | ConvertTo-Json -Compress
Set-Content -Path (Join-Path $crDir "watchdog.json") -Value $watchdogCfg -Encoding UTF8

$watchdogScript = @'
# CloudRig Layer-2 Windows on-host dead-man's switch.
# Checks 3 busy signals before counting an idle minute:
#   1. Streaming   -> outbound bytes on Tailscale adapter >= 200 KB/min
#   2. Downloading -> inbound bytes on default WAN NIC >= 10 MB/min
#   3. Installing  -> Steam appmanifest StateFlags & 1024 with recent file writes
$ErrorActionPreference = 'Continue'

$crDir = 'C:\ProgramData\CloudRig'
$confPath = Join-Path $crDir 'watchdog.json'
$stateDir = Join-Path $crDir 'watchdog'
$logPath = Join-Path $crDir 'watchdog.log'
New-Item -ItemType Directory -Force -Path $stateDir | Out-Null

$idleLimit = 15
$maxSessionHours = 6
$bootGrace = 20
$txThreshold = [int64]204800
$rxThreshold = [int64]10485760
$steamQuiet = 10

if (Test-Path $confPath) {
  try {
    $cfg = Get-Content -Path $confPath -Raw -ErrorAction Stop | ConvertFrom-Json
    if ($null -ne $cfg.IDLE_LIMIT) { $idleLimit = [int]$cfg.IDLE_LIMIT }
    if ($null -ne $cfg.MAX_SESSION_HOURS) { $maxSessionHours = [int]$cfg.MAX_SESSION_HOURS }
    if ($null -ne $cfg.BOOT_GRACE) { $bootGrace = [int]$cfg.BOOT_GRACE }
  } catch {}
}

function Write-WatchdogLog([string]$msg) {
  $ts = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
  Add-Content -Path $logPath -Value "$ts [cloudrig-watchdog] $msg" -Encoding UTF8 -ErrorAction SilentlyContinue
}

$uptimeSec = [int64]0
try {
  $os = Get-CimInstance -ClassName Win32_OperatingSystem -ErrorAction Stop
  $uptimeSec = [int64]((Get-Date) - $os.LastBootUpTime).TotalSeconds
} catch {
  $uptimeSec = [int64]([Environment]::TickCount64 / 1000)
}
if ($uptimeSec -lt 0) { $uptimeSec = 0 }
$uptimeMin = [math]::Floor($uptimeSec / 60)

if ($maxSessionHours -gt 0 -and $uptimeSec -ge ($maxSessionHours * 3600)) {
  Write-WatchdogLog "Max session limit (${maxSessionHours}h) reached. Powering off."
  & shutdown.exe /s /t 0 /f /d p:4:1 /c "cloudrig max session cap"
  exit 0
}

if ($uptimeMin -lt $bootGrace) {
  Set-Content -Path (Join-Path $stateDir 'idle') -Value '0' -Encoding Ascii -ErrorAction SilentlyContinue
  exit 0
}

if ($idleLimit -le 0) {
  exit 0
}

function Get-CounterDelta([string]$key, [int64]$nowVal) {
  $p = Join-Path $stateDir $key
  $prev = $nowVal
  if (Test-Path $p) {
    $raw = Get-Content -Path $p -Raw -ErrorAction SilentlyContinue
    if ($raw -and ($raw.Trim() -match '^\d+$')) { $prev = [int64]$raw.Trim() }
  }
  Set-Content -Path $p -Value $nowVal.ToString() -Encoding Ascii -ErrorAction SilentlyContinue
  $d = $nowVal - $prev
  if ($d -lt 0) { $d = 0 }
  return $d
}

$tsTx = [int64]0
$tsAdapters = Get-NetAdapter -ErrorAction SilentlyContinue | Where-Object {
  $_.Status -eq 'Up' -and ($_.Name -like '*Tailscale*' -or $_.InterfaceDescription -like '*Tailscale*')
}
foreach ($a in $tsAdapters) {
  $st = Get-NetAdapterStatistics -Name $a.Name -ErrorAction SilentlyContinue
  if ($st) { $tsTx += [int64]$st.SentBytes }
}

$wanRx = [int64]0
$wanIf = Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue |
  Sort-Object -Property @{Expression={ $_.RouteMetric + $_.InterfaceMetric }} |
  ForEach-Object { Get-NetAdapter -InterfaceIndex $_.InterfaceIndex -ErrorAction SilentlyContinue } |
  Where-Object { $_ -and $_.Status -eq 'Up' -and $_.Name -notlike '*Tailscale*' -and $_.InterfaceDescription -notlike '*Tailscale*' -and $_.Name -notlike '*Loopback*' } |
  Select-Object -First 1
if (-not $wanIf) {
  $wanIf = Get-NetAdapter -ErrorAction SilentlyContinue |
    Where-Object { $_.Status -eq 'Up' -and $_.Name -notlike '*Tailscale*' -and $_.InterfaceDescription -notlike '*Tailscale*' -and $_.Name -notlike '*Loopback*' } |
    Select-Object -First 1
}
if ($wanIf) {
  $st = Get-NetAdapterStatistics -Name $wanIf.Name -ErrorAction SilentlyContinue
  if ($st) { $wanRx = [int64]$st.ReceivedBytes }
}

function Test-SteamWorking {
  $libs = [System.Collections.Generic.HashSet[string]]::new([System.StringComparer]::OrdinalIgnoreCase)
  foreach ($base in @('C:\Program Files (x86)\Steam', 'C:\Program Files\Steam')) {
    if (Test-Path $base) { [void]$libs.Add($base) }
    foreach ($vf in @((Join-Path $base 'steamapps\libraryfolders.vdf'), (Join-Path $base 'config\libraryfolders.vdf'))) {
      if (Test-Path $vf) {
        foreach ($line in (Get-Content -Path $vf -ErrorAction SilentlyContinue)) {
          if ($line -match '"path"\s*"([^"]+)"') {
            $lp = $Matches[1] -replace '\\\\', '\'
            if (Test-Path $lp) { [void]$libs.Add($lp) }
          }
        }
      }
    }
  }
  foreach ($drv in (Get-PSDrive -PSProvider FileSystem -ErrorAction SilentlyContinue)) {
    foreach ($sub in @('SteamLibrary', 'Games')) {
      $cand = Join-Path $drv.Root $sub
      if (Test-Path (Join-Path $cand 'steamapps')) { [void]$libs.Add($cand) }
    }
  }
  $cutoff = (Get-Date).AddMinutes(-$steamQuiet)
  foreach ($lib in $libs) {
    $sa = Join-Path $lib 'steamapps'
    if (-not (Test-Path $sa)) { continue }
    $manifests = Get-ChildItem -Path $sa -Filter 'appmanifest_*.acf' -File -ErrorAction SilentlyContinue
    foreach ($mf in $manifests) {
      $content = Get-Content -Path $mf.FullName -Raw -ErrorAction SilentlyContinue
      if ($content -match '"StateFlags"\s*"(\d+)"') {
        $flags = [int64]$Matches[1]
        if (($flags -band 1024) -ne 0) {
          foreach ($dirName in @('downloading', 'common')) {
            $d = Join-Path $sa $dirName
            if (Test-Path $d) {
              $recent = Get-ChildItem -Path $d -Recurse -File -ErrorAction SilentlyContinue | Where-Object { $_.LastWriteTime -ge $cutoff } | Select-Object -First 1
              if ($recent) { return $true }
            }
          }
        }
      }
    }
  }
  return $false
}

$txDelta = Get-CounterDelta 'tx' $tsTx
$rxDelta = Get-CounterDelta 'rx' $wanRx
$streaming = if ($txDelta -ge $txThreshold) { 1 } else { 0 }
$downloading = if ($rxDelta -ge $rxThreshold) { 1 } else { 0 }
$installing = if (Test-SteamWorking) { 1 } else { 0 }

$idleFile = Join-Path $stateDir 'idle'
$idle = 0
if (Test-Path $idleFile) {
  $rawIdle = Get-Content -Path $idleFile -Raw -ErrorAction SilentlyContinue
  if ($rawIdle -and ($rawIdle.Trim() -match '^\d+$')) { $idle = [int]$rawIdle.Trim() }
}
if ($streaming -eq 1 -or $downloading -eq 1 -or $installing -eq 1) {
  $idle = 0
} else {
  $idle += 1
}
Set-Content -Path $idleFile -Value $idle.ToString() -Encoding Ascii -ErrorAction SilentlyContinue
Write-WatchdogLog "tx=${txDelta}B rx=${rxDelta}B streaming=${streaming} downloading=${downloading} installing=${installing} idle=${idle}/${idleLimit}"

if ($idle -ge $idleLimit) {
  Write-WatchdogLog "Idle limit (${idleLimit}m) reached with no stream, download, or Steam install. Powering off."
  & shutdown.exe /s /t 0 /f /d p:4:1 /c "cloudrig idle watchdog"
}
'@
Set-Content -Path (Join-Path $crDir "watchdog.ps1") -Value $watchdogScript -Encoding UTF8
schtasks /Create /TN "CloudRigWatchdog" /SC MINUTE /MO 1 /RU SYSTEM /RL HIGHEST /F /TR "powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\ProgramData\CloudRig\watchdog.ps1" | Out-Null

# 5. Next manual steps before saving your Custom Image / AMI
Write-Host "`n[5/5] Final Driver Checklist before creating your Custom Image / AMI:" -ForegroundColor Green
Write-Host "  1. Install NVIDIA GRID / vWS Gaming Driver:"
Write-Host "     - AWS EC2 (g4dn/g5/g6): Free GRID driver in S3 bucket 'ec2-windows-nvidia-drivers'"
Write-Host "       https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/install-nvidia-driver.html#nvidia-GRID-driver"
Write-Host "     - GCP (n1+T4 / g2+L4 with vWS enabled):"
Write-Host "       https://docs.cloud.google.com/compute/docs/gpus/install-grid-drivers"
Write-Host "  2. Install a Virtual Display Driver (for headless 1080p/1440p 60-120fps):"
Write-Host "     - https://github.com/VirtualDrivers/Virtual-Display-Driver/releases"
Write-Host "  3. Enable Windows Auto-Login (so Sunshine captures desktop immediately after boot)."
Write-Host "  4. Shut down the VM, save it as a GCP Custom Image or AWS AMI, and set"
Write-Host "     VM_OS_MODE=windows + your image/AMI name in CloudRig -> Cloud Config!"
