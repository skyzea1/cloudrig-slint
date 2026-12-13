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
    [string]$SunshinePass = ""
)

$ErrorActionPreference = "Stop"
if ([string]::IsNullOrWhiteSpace($SunshinePass)) {
    throw "SunshinePass is required. Pass -SunshinePass '<strong-password>'."
}
Write-Host "=== CloudRig Windows Cloud Gaming Image Setup ===" -ForegroundColor Cyan

# 1. Install Tailscale
Write-Host "`n[1/4] Installing Tailscale..." -ForegroundColor Yellow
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
Write-Host "`n[2/4] Installing Sunshine Game Streaming Host..." -ForegroundColor Yellow
if (-not (Test-Path "C:\Program Files\Sunshine\sunshine.exe")) {
    winget install --id LizardByte.Sunshine -e --accept-source-agreements --accept-package-agreements
}
if (Test-Path "C:\Program Files\Sunshine\sunshine.exe") {
    & "C:\Program Files\Sunshine\sunshine.exe" --creds $SunshineUser $SunshinePass
    Set-Service -Name "SunshineService" -StartupType Automatic -ErrorAction SilentlyContinue
    Start-Service -Name "SunshineService" -ErrorAction SilentlyContinue
}

# 3. Allow Sunshine ports through Windows Firewall (scoped to Tailscale CGNAT IPv4/IPv6 + RFC 1918 private LAN)
Write-Host "`n[3/4] Configuring Windows Firewall for Sunshine/Moonlight..." -ForegroundColor Yellow
New-NetFirewallRule -DisplayName "CloudRig Sunshine TCP" -Direction Inbound -Protocol TCP -LocalPort 47984,47989,47990,48010 -RemoteAddress 100.64.0.0/10,fd7a:115c:a1e0::/48,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16 -Action Allow -ErrorAction SilentlyContinue | Out-Null
New-NetFirewallRule -DisplayName "CloudRig Sunshine UDP" -Direction Inbound -Protocol UDP -LocalPort 47998,47999,48000,48002,48010 -RemoteAddress 100.64.0.0/10,fd7a:115c:a1e0::/48,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16 -Action Allow -ErrorAction SilentlyContinue | Out-Null

# 4. Next manual steps before saving your Custom Image / AMI
Write-Host "`n[4/4] Final Driver Checklist before creating your Custom Image / AMI:" -ForegroundColor Green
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
