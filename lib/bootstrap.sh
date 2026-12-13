#!/usr/bin/env bash
# CloudRig Ubuntu LTS GPU VM Bootstrap Script
# Installs full NVIDIA desktop/graphics drivers (Vulkan + OpenGL + NVENC),
# disables NVIDIA DRM KMS for reliable headless X11 capture, configures a
# high-ceiling virtual DFP-0 framebuffer with dynamic per-session CVT/xrandr
# switching via Sunshine global_prep_cmd, configures LightDM autologin + PulseAudio,
# installs Tailscale + Sunshine (packet_size=1024 for Tailscale 1280 MTU) + Steam,
# mounts persistent games disk, and installs a 3-signal idle + max-session watchdog.
set -euo pipefail

LOG="/var/log/cloudrig-bootstrap.log"
exec > >(tee -a "$LOG") 2>&1

echo "[cloudrig] Bootstrap started at $(date -u +%FT%TZ)"

TS_AUTH_KEY="${CLOUDRIG_TS_AUTH_KEY:-}"
TS_HOSTNAME="${CLOUDRIG_TS_HOSTNAME:-cloudrig-box}"
IDLE_MIN="${CLOUDRIG_IDLE_MIN:-15}"
MAX_SESSION_HOURS="${CLOUDRIG_MAX_SESSION_HOURS:-6}"
SUNSHINE_USER="${CLOUDRIG_SUNSHINE_USER:-cloudrig}"
SUNSHINE_PASS="${CLOUDRIG_SUNSHINE_PASS:-cloudrig-pass}"

# Sanitize boot-time fallback resolution and FPS (strict integer bounds)
RAW_GAME_RES="${CLOUDRIG_GAME_RES:-1920x1080}"
if [[ "$RAW_GAME_RES" =~ ^([1-9][0-9]{2,3})[xX]([1-9][0-9]{2,3})$ ]]; then
  FALLBACK_W="${BASH_REMATCH[1]}"
  FALLBACK_H="${BASH_REMATCH[2]}"
  if (( FALLBACK_W < 640 || FALLBACK_W > 7680 || FALLBACK_H < 480 || FALLBACK_H > 4320 )); then
    FALLBACK_W=1920
    FALLBACK_H=1080
  fi
else
  FALLBACK_W=1920
  FALLBACK_H=1080
fi
FALLBACK_RES="${FALLBACK_W}x${FALLBACK_H}"

RAW_GAME_FPS="${CLOUDRIG_GAME_FPS:-60}"
if [[ "$RAW_GAME_FPS" =~ ^[1-9][0-9]*$ ]] && (( RAW_GAME_FPS >= 24 && RAW_GAME_FPS <= 240 )); then
  FALLBACK_FPS="$RAW_GAME_FPS"
else
  FALLBACK_FPS=60
fi

# High-ceiling Virtual framebuffer covering 16:9, 16:10, 4K, and 21:9 ultrawide
VIRTUAL_W=5120
VIRTUAL_H=2160
if (( FALLBACK_W > VIRTUAL_W )); then VIRTUAL_W="$FALLBACK_W"; fi
if (( FALLBACK_H > VIRTUAL_H )); then VIRTUAL_H="$FALLBACK_H"; fi

export DEBIAN_FRONTEND=noninteractive

# 1. Install Tailscale FIRST so private VPN & SSH come online within ~1 minute
echo "[cloudrig] [1/8] Installing Tailscale VPN..."
apt-get update -y
apt-get install -y --no-install-recommends curl wget ca-certificates gnupg lsb-release jq
if ! command -v tailscale >/dev/null 2>&1; then
  curl -fsSL https://tailscale.com/install.sh | sh
fi
if [ -n "$TS_AUTH_KEY" ]; then
  if ! tailscale up --authkey="$TS_AUTH_KEY" --hostname="$TS_HOSTNAME" --ssh --force-reauth; then
    echo "[cloudrig] [WARN] tailscale up failed — verify TAILSCALE_AUTH_KEY is reusable and not expired"
  fi
else
  echo "[cloudrig] [WARN] CLOUDRIG_TS_AUTH_KEY is empty — skipping Tailscale auto-join"
fi

# 2. Desktop, audio, and system packages
echo "[cloudrig] [2/8] Installing desktop, audio, and system packages..."
dpkg --add-architecture i386 || true
apt-get install -y --no-install-recommends \
  xorg x11-xserver-utils xfce4 xfce4-goodies lightdm pulseaudio dbus-x11 \
  ubuntu-drivers-common pciutils xdotool libvulkan1 vulkan-tools

# 2. Create gaming user if missing
echo "[cloudrig] [2/8] Configuring gamer user..."
if ! id -u gamer >/dev/null 2>&1; then
  useradd -m -s /bin/bash -G sudo,video,audio,render,input gamer
  echo "gamer ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/gamer
fi

# 3. Mount persistent secondary games disk if attached (/dev/disk/by-id/google-cloudrig-games)
echo "[cloudrig] [3/8] Checking for persistent games disk..."
GAMES_DEV=""
for candidate in /dev/disk/by-id/google-cloudrig-games /dev/sdb /dev/nvme1n1; do
  if [ -b "$candidate" ]; then
    GAMES_DEV="$candidate"
    break
  fi
done
if [ -n "$GAMES_DEV" ]; then
  if ! blkid "$GAMES_DEV" >/dev/null 2>&1; then
    echo "[cloudrig] Formatting new persistent games disk $GAMES_DEV as ext4..."
    mkfs.ext4 -F "$GAMES_DEV"
  fi
  mkdir -p /home/gamer/Games
  mount -o defaults,noatime "$GAMES_DEV" /home/gamer/Games || true
  # Online-expand ext4 filesystem if the persistent GCP disk was upgraded to a larger size
  resize2fs "$GAMES_DEV" >/dev/null 2>&1 || true
  chown -R gamer:gamer /home/gamer/Games
  if ! grep -q "/home/gamer/Games" /etc/fstab; then
    echo "$GAMES_DEV /home/gamer/Games ext4 defaults,noatime,nofail 0 2" >> /etc/fstab
  fi
  echo "[cloudrig] Persistent games disk mounted at /home/gamer/Games"
fi

# 4. Install full desktop/graphics NVIDIA driver + headless Xorg virtual DFP-0 (1920x1080)
echo "[cloudrig] [4/8] Configuring NVIDIA desktop driver and headless virtual display..."
NEED_REBOOT=0
if lspci | grep -qi nvidia; then
  if ! command -v nvidia-smi >/dev/null 2>&1; then
    echo "[cloudrig] Installing full NVIDIA desktop graphics driver (nvidia-driver-550)..."
    apt-get install -y nvidia-driver-550 libnvidia-gl-550:i386 || apt-get install -y nvidia-driver-550
    NEED_REBOOT=1
  fi

  # Disable NVIDIA DRM KMS so headless X11 screen capture stays reliable across sessions
  mkdir -p /etc/modprobe.d
  cat << 'KMS_EOF' > /etc/modprobe.d/nvidia-no-kms.conf
options nvidia-drm modeset=0
KMS_EOF
  update-initramfs -u || true

  # Detect NVIDIA PCI BusID in Xorg format (PCI:bus:dev:func)
  RAW_BUS=$(lspci -D | grep -iE 'VGA|3D' | grep -i nvidia | head -n1 | awk '{print $1}' || true)
  XORG_BUS=""
  if [ -n "$RAW_BUS" ]; then
    BUS_HEX=$(echo "$RAW_BUS" | cut -d: -f2)
    DEV_HEX=$(echo "$RAW_BUS" | cut -d: -f3 | cut -d. -f1)
    FUNC_DEC=$(echo "$RAW_BUS" | cut -d. -f2)
    XORG_BUS="PCI:$((16#$BUS_HEX)):$((16#$DEV_HEX)):$FUNC_DEC"
  fi

  # Configure virtual DFP-0 with a high-ceiling Virtual framebuffer and wide
  # refresh range (30-240 Hz) so Sunshine can dynamically switch modes via
  # cvt + xrandr per client session while preserving a safe fallback mode.
  if [ "$FALLBACK_RES" = "1920x1080" ]; then
    XORG_MODES='"1920x1080"'
  else
    XORG_MODES="\"${FALLBACK_RES}\" \"1920x1080\""
  fi
  mkdir -p /etc/X11
  cat << XORG_EOF > /etc/X11/xorg.conf
Section "ServerLayout"
    Identifier     "Layout0"
    Screen      0  "Screen0" 0 0
EndSection

Section "Monitor"
    Identifier     "Monitor0"
    HorizSync       28.0 - 550.0
    VertRefresh     30.0 - 240.0
    Option         "DPMS" "false"
EndSection

Section "Device"
    Identifier     "Device0"
    Driver         "nvidia"
    VendorName     "NVIDIA Corporation"
    ${XORG_BUS:+BusID          "$XORG_BUS"}
    Option         "AllowEmptyInitialConfiguration" "true"
    Option         "UseDisplayDevice" "None"
    Option         "ConnectedMonitor" "DFP-0"
    Option         "ModeValidation" "AllowNonEdidModes, NoMaxPClkCheck, NoEdidMaxPClkCheck"
EndSection

Section "Screen"
    Identifier     "Screen0"
    Device         "Device0"
    Monitor        "Monitor0"
    DefaultDepth    24
    SubSection     "Display"
        Depth       24
        Virtual     ${VIRTUAL_W} ${VIRTUAL_H}
        Modes      ${XORG_MODES}
    EndSubSection
EndSection
XORG_EOF
fi

# Configure LightDM autologin for gamer on :0
mkdir -p /etc/lightdm/lightdm.conf.d
cat << 'LDM_EOF' > /etc/lightdm/lightdm.conf.d/50-cloudrig-autologin.conf
[Seat:*]
autologin-user=gamer
autologin-user-timeout=0
user-session=xfce
LDM_EOF
systemctl enable lightdm || true

# 5. Re-verify Tailscale connection before installing Sunshine
echo "[cloudrig] [5/8] Verifying Tailscale VPN connection..."
if [ -n "$TS_AUTH_KEY" ] && ! tailscale status >/dev/null 2>&1; then
  tailscale up --authkey="$TS_AUTH_KEY" --hostname="$TS_HOSTNAME" --ssh --force-reauth || echo "[cloudrig] [WARN] Tailscale still offline"
fi

# 6. Install Sunshine (Moonlight host) + Tailscale-tuned config + systemd service
echo "[cloudrig] [6/8] Installing Sunshine streaming server..."
if ! command -v sunshine >/dev/null 2>&1; then
  SUNSHINE_DEB="/tmp/sunshine.deb"
  curl -fsSL -L "https://github.com/LizardByte/Sunshine/releases/latest/download/sunshine-ubuntu-22.04-amd64.deb" -o "$SUNSHINE_DEB" || true
  if [ -s "$SUNSHINE_DEB" ]; then
    apt-get install -y "$SUNSHINE_DEB" || apt-get -f install -y
    rm -f "$SUNSHINE_DEB"
  fi
fi

if command -v sunshine >/dev/null 2>&1; then
  # Persist fallback display settings and install Sunshine global_prep_cmd hook
  # for dynamic per-session CVT/xrandr mode switching on DFP-0.
  cat << DISPCONF_EOF > /etc/cloudrig-display.conf
FALLBACK_WIDTH=${FALLBACK_W}
FALLBACK_HEIGHT=${FALLBACK_H}
FALLBACK_FPS=${FALLBACK_FPS}
DISPLAY_OUTPUT=DFP-0
DISPCONF_EOF

  cat << 'DISPSWITCH_EOF' > /usr/local/bin/cloudrig-display-switch.sh
#!/usr/bin/env bash
# CloudRig dynamic per-session display switcher for Sunshine global_prep_cmd.
# Reads SUNSHINE_CLIENT_WIDTH, SUNSHINE_CLIENT_HEIGHT, and SUNSHINE_CLIENT_FPS,
# creates a CVT modeline via cvt + xrandr, and switches DFP-0 on stream start
# while restoring the configured fallback mode on stream end or error.
set -u

export DISPLAY="${DISPLAY:-:0}"
export XAUTHORITY="${XAUTHORITY:-/home/gamer/.Xauthority}"

if [[ -r /etc/cloudrig-display.conf ]]; then
  # shellcheck disable=SC1091
  . /etc/cloudrig-display.conf
fi

FALLBACK_WIDTH="${FALLBACK_WIDTH:-1920}"
FALLBACK_HEIGHT="${FALLBACK_HEIGHT:-1080}"
FALLBACK_FPS="${FALLBACK_FPS:-60}"
DISPLAY_OUTPUT="${DISPLAY_OUTPUT:-DFP-0}"

log_msg() {
  local level="$1"
  shift
  local msg="[cloudrig-display] [$level] $*"
  echo "$msg" >&2
  logger -t cloudrig-display "$msg" 2>/dev/null || true
}

resolve_output() {
  local out="$DISPLAY_OUTPUT"
  if xrandr --query 2>/dev/null | grep -q "^${out} connected"; then
    echo "$out"
    return 0
  fi
  local first
  first=$(xrandr --query 2>/dev/null | awk '/ connected/{print $1; exit}')
  echo "${first:-$out}"
}

sanitize_int_range() {
  local raw="$1" min="$2" max="$3"
  raw="${raw%%.*}"
  if [[ "$raw" =~ ^[1-9][0-9]*$ ]] && (( raw >= min && raw <= max )); then
    echo "$raw"
    return 0
  fi
  return 1
}

apply_mode() {
  local w="$1" h="$2" fps="$3"
  local output
  output=$(resolve_output)

  if ! w=$(sanitize_int_range "$w" 640 7680); then
    log_msg WARN "Invalid width requested: ${1:-empty}"
    return 1
  fi
  if ! h=$(sanitize_int_range "$h" 480 4320); then
    log_msg WARN "Invalid height requested: ${2:-empty}"
    return 1
  fi
  if ! fps=$(sanitize_int_range "$fps" 24 240); then
    log_msg WARN "Invalid FPS requested: ${3:-empty}"
    return 1
  fi

  local modeline timings mode_name
  modeline=$(cvt "$w" "$h" "$fps" 2>/dev/null | sed -n 's/^[[:space:]]*Modeline[[:space:]]\+//p' | head -n1)
  if [[ -z "$modeline" ]]; then
    log_msg WARN "cvt failed to generate modeline for ${w}x${h}@${fps}"
    return 1
  fi

  # Strip the quoted modeline name from cvt output and keep strictly safe timing tokens.
  read -r _ timings <<< "$modeline"
  if [[ -z "$timings" || ! "$timings" =~ ^[0-9.[:space:]+a-zA-Z-]+$ ]]; then
    log_msg WARN "Unexpected cvt timing tokens for ${w}x${h}@${fps}"
    return 1
  fi

  mode_name="cloudrig_${w}x${h}_${fps}"
  # shellcheck disable=SC2086
  xrandr --newmode "$mode_name" $timings 2>/dev/null || true
  xrandr --addmode "$output" "$mode_name" 2>/dev/null || true

  if xrandr --output "$output" --mode "$mode_name" 2>/dev/null; then
    log_msg INFO "Switched ${output} to ${w}x${h}@${fps}Hz (${mode_name})"
    return 0
  fi
  if xrandr --output "$output" --mode "${w}x${h}" --rate "$fps" 2>/dev/null; then
    log_msg INFO "Switched ${output} to existing mode ${w}x${h}@${fps}Hz"
    return 0
  fi

  log_msg WARN "xrandr rejected mode ${w}x${h}@${fps}Hz on ${output}"
  return 1
}

restore_fallback() {
  if apply_mode "$FALLBACK_WIDTH" "$FALLBACK_HEIGHT" "$FALLBACK_FPS"; then
    return 0
  fi
  local output
  output=$(resolve_output)
  xrandr --output "$output" --mode "1920x1080" 2>/dev/null || true
  log_msg WARN "Restored last-resort 1920x1080 mode on ${output}"
  return 0
}

action="${1:-start}"
case "$action" in
  start)
    req_w="${SUNSHINE_CLIENT_WIDTH:-}"
    req_h="${SUNSHINE_CLIENT_HEIGHT:-}"
    req_fps="${SUNSHINE_CLIENT_FPS:-$FALLBACK_FPS}"
    if ! apply_mode "$req_w" "$req_h" "$req_fps"; then
      log_msg WARN "Falling back to ${FALLBACK_WIDTH}x${FALLBACK_HEIGHT}@${FALLBACK_FPS}Hz so Sunshine continues streaming"
      restore_fallback
    fi
    exit 0
    ;;
  stop)
    restore_fallback
    exit 0
    ;;
  *)
    log_msg WARN "Unknown action: ${action}"
    exit 0
    ;;
esac
DISPSWITCH_EOF
  chmod +x /usr/local/bin/cloudrig-display-switch.sh

  # Tune Sunshine for Tailscale's 1280-byte MTU (packet_size=1024 prevents UDP fragmentation stutter)
  # and register global_prep_cmd for dynamic per-session display switching.
  mkdir -p /home/gamer/.config/sunshine
  cat << 'SUNCONF_EOF' > /home/gamer/.config/sunshine/sunshine.conf
capture = x11
encoder = nvenc
packet_size = 1024
origin_web_ui_allowed = wan
csrf_allowed_origins = *
global_prep_cmd = [{"do":"/usr/local/bin/cloudrig-display-switch.sh start","undo":"/usr/local/bin/cloudrig-display-switch.sh stop","elevated":"false"}]
SUNCONF_EOF
  chown -R gamer:gamer /home/gamer/.config/sunshine

  su - gamer -c "sunshine --creds '${SUNSHINE_USER}' '${SUNSHINE_PASS}'" || true
  GAMER_UID=$(id -u gamer)
  cat << SUN_EOF > /etc/systemd/system/cloudrig-sunshine.service
[Unit]
Description=CloudRig Sunshine Game Streaming Host
After=display-manager.service network-online.target tailscaled.service
Wants=network-online.target

[Service]
Type=simple
User=gamer
Group=gamer
Environment=DISPLAY=:0
Environment=XAUTHORITY=/home/gamer/.Xauthority
Environment=PULSE_RUNTIME_PATH=/run/user/${GAMER_UID}/pulse
ExecStartPre=/bin/sleep 3
ExecStart=/usr/bin/sunshine
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
SUN_EOF
  systemctl daemon-reload
  systemctl enable cloudrig-sunshine.service
fi

# 7. Install Steam
echo "[cloudrig] [7/8] Installing Steam..."
if ! command -v steam >/dev/null 2>&1; then
  echo steam steam/question select "I AGREE" | debconf-set-selections
  echo steam steam/license note '' | debconf-set-selections
  apt-get install -y steam-installer || true
fi

# 8. Install 3-signal idle + max-session auto-stop watchdog (streaming, downloads, Steam unpacking)
echo "[cloudrig] [8/8] Installing 3-signal idle & session cost watchdog..."
cat << CONF_EOF > /etc/cloudrig-watchdog.conf
IDLE_LIMIT=${IDLE_MIN}
MAX_SESSION_HOURS=${MAX_SESSION_HOURS}
BOOT_GRACE=20
CONF_EOF

cat << 'WATCHDOG_EOF' > /usr/local/bin/cloudrig-idle-watchdog.sh
#!/usr/bin/env bash
# CloudRig Layer-2 on-host dead-man's switch.
# Checks 3 busy signals before counting an idle minute:
#   1. Streaming   -> outbound bytes on tailscale0 >= 200 KB/min
#   2. Downloading -> inbound bytes on default WAN NIC >= 10 MB/min
#   3. Installing  -> Steam appmanifest StateFlags & 1024 with recent file writes
set -euo pipefail

if [[ -r /etc/cloudrig-watchdog.conf ]]; then
  . /etc/cloudrig-watchdog.conf
fi

IFACE="${IFACE:-tailscale0}"
IDLE_LIMIT="${IDLE_LIMIT:-15}"
MAX_SESSION_HOURS="${MAX_SESSION_HOURS:-6}"
THRESHOLD="${THRESHOLD:-204800}"         # 200 KB/min outbound streaming
RX_THRESHOLD="${RX_THRESHOLD:-10485760}" # 10 MB/min inbound game download
BOOT_GRACE="${BOOT_GRACE:-20}"           # minutes after boot before idle counter arms
STEAM_QUIET="${STEAM_QUIET:-10}"         # minutes since last file write for active Steam install
STATE="/var/lib/cloudrig-watchdog"

mkdir -p "$STATE"

# Hard max-session cap (protects against runaway sessions)
uptime_sec=$(awk '{print int($1)}' /proc/uptime)
uptime_min=$(( uptime_sec / 60 ))
if (( MAX_SESSION_HOURS > 0 && uptime_sec >= MAX_SESSION_HOURS * 3600 )); then
  logger -t cloudrig-watchdog "Max session limit (${MAX_SESSION_HOURS}h) reached. Powering off."
  /sbin/shutdown -h now "cloudrig max session cap"
  exit 0
fi

# Boot grace window: reset persisted idle counter so wake-up never shuts down immediately
if (( uptime_min < BOOT_GRACE )); then
  echo 0 > "$STATE/idle" 2>/dev/null || true
  exit 0
fi

# Disable idle auto-stop if IDLE_LIMIT is 0
if (( IDLE_LIMIT <= 0 )); then
  exit 0
fi

steam_libs() {
  {
    echo /home/gamer/Games
    echo /home/gamer/.local/share/Steam
    for v in /home/*/.local/share/Steam/config/libraryfolders.vdf; do
      [[ -f $v ]] && sed -n 's/.*"path"[[:space:]]*"\(.*\)".*/\1/p' "$v"
    done
    for v in /home/*/.local/share/Steam; do
      [[ -d $v ]] && echo "$v"
    done
  } | awk '!seen[$0]++'
}

steam_working() {
  local lib f flags
  for lib in $(steam_libs); do
    for f in "$lib"/steamapps/appmanifest_*.acf; do
      [[ -f $f ]] || continue
      flags=$(sed -n 's/.*"StateFlags"[[:space:]]*"\([0-9]*\)".*/\1/p' "$f" | head -n 1)
      (( ${flags:-0} & 1024 )) || continue
      if [[ -n $(find "$lib/steamapps/downloading" "$lib/steamapps/common" -mmin "-$STEAM_QUIET" -print -quit 2>/dev/null) ]]; then
        return 0
      fi
    done
  done
  return 1
}

counter() {
  local f="/sys/class/net/$1/statistics/$2_bytes"
  [[ -r $f ]] && cat "$f" || echo 0
}

delta_since() {
  local key=$1 now=$2 prev d
  prev=$(cat "$STATE/$key" 2>/dev/null || echo "$now")
  echo "$now" > "$STATE/$key"
  d=$(( now - prev ))
  (( d < 0 )) && d=0
  echo "$d"
}

WAN=$(ip route show default 2>/dev/null | awk '{print $5; exit}')
WAN="${WAN:-eth0}"

tx_delta=$(delta_since tx "$(counter "$IFACE" tx)")
rx_delta=$(delta_since rx "$(counter "$WAN" rx)")

streaming=0;   (( tx_delta >= THRESHOLD ))    && streaming=1
downloading=0; (( rx_delta >= RX_THRESHOLD )) && downloading=1
installing=0;  steam_working && installing=1

idle=$(cat "$STATE/idle" 2>/dev/null || echo 0)
if (( streaming || downloading || installing )); then
  idle=0
else
  idle=$(( idle + 1 ))
fi
echo "$idle" > "$STATE/idle"

logger -t cloudrig-watchdog \
  "tx=${tx_delta}B rx=${rx_delta}B streaming=${streaming} downloading=${downloading} installing=${installing} idle=${idle}/${IDLE_LIMIT}"

if (( idle >= IDLE_LIMIT )); then
  logger -t cloudrig-watchdog "Idle limit (${IDLE_LIMIT}m) reached with no stream, download, or Steam install. Powering off."
  /sbin/shutdown -h now "cloudrig idle watchdog"
fi
WATCHDOG_EOF
chmod +x /usr/local/bin/cloudrig-idle-watchdog.sh

cat << 'SVC_EOF' > /etc/systemd/system/cloudrig-watchdog.service
[Unit]
Description=CloudRig 3-Signal Idle & Session Cost Watchdog

[Service]
Type=oneshot
ExecStart=/usr/local/bin/cloudrig-idle-watchdog.sh
SVC_EOF

cat << 'TMR_EOF' > /etc/systemd/system/cloudrig-watchdog.timer
[Unit]
Description=Run CloudRig Idle Watchdog every minute

[Timer]
OnBootSec=2min
OnUnitActiveSec=1min
Unit=cloudrig-watchdog.service

[Install]
WantedBy=timers.target
TMR_EOF

systemctl daemon-reload
systemctl enable --now cloudrig-watchdog.timer

touch /var/run/cloudrig-ready
echo "[cloudrig] Bootstrap complete at $(date -u +%FT%TZ)"

if [ "$NEED_REBOOT" -eq 1 ]; then
  echo "[cloudrig] Rebooting once to activate freshly installed NVIDIA driver..."
  /sbin/reboot
else
  systemctl restart lightdm || true
  systemctl restart cloudrig-sunshine.service || true
fi
