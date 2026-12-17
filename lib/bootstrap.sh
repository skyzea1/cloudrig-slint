#!/usr/bin/env bash
# CloudRig Ubuntu LTS GPU VM Bootstrap Script (NVIDIA + X11/DFP-0 + Sunshine + Tailscale + Steam + Watchdog)
set -Eeuo pipefail

LOG="/var/log/cloudrig-bootstrap.log"
(umask 077 && touch "$LOG")
if getent group gamer >/dev/null 2>&1; then
  chown root:gamer "$LOG" && chmod 0640 "$LOG"
else
  chmod 0600 "$LOG"
fi
exec > >(tee -a "$LOG") 2>&1

READY_FILE="/var/lib/cloudrig/cloudrig-ready"
FAILED_FILE="/var/lib/cloudrig/cloudrig-failed"
WATCHDOG_CONF="${CLOUDRIG_WATCHDOG_CONF:-/etc/cloudrig-watchdog.conf}"
mount_games_disk() {
  local dev="" fs_type="" pt_type="" uuid=""
  local root_src root_disk resolved pkname model_file nvme_dev model
  root_src=$(findmnt -no SOURCE / 2>/dev/null || true)
  root_disk=""
  if [ -n "$root_src" ]; then
    resolved=$(readlink -f "$root_src" 2>/dev/null || echo "$root_src")
    pkname=$(lsblk -no PKNAME "$resolved" 2>/dev/null | head -n1 || true)
    root_disk="${pkname:-$(basename "$resolved")}"
  fi
  for candidate in /dev/disk/by-id/google-cloudrig-games /dev/sdb; do
    if [ -b "$candidate" ]; then
      resolved=$(readlink -f "$candidate" 2>/dev/null || echo "$candidate")
      if [ -z "$root_disk" ] || [ "$(basename "$resolved")" != "$root_disk" ]; then
        dev="$candidate"
        break
      fi
    fi
  done
  if [ -z "$dev" ]; then
    for model_file in /sys/block/nvme*/device/model; do
      [ -r "$model_file" ] || continue
      nvme_dev=$(basename "$(dirname "$(dirname "$model_file")")")
      if [ -n "$root_disk" ] && [ "$nvme_dev" = "$root_disk" ]; then
        continue
      fi
      model=$(sed 's/^[[:space:]]*//;s/[[:space:]]*$//' "$model_file" 2>/dev/null || true)
      if [ "$model" = "Amazon Elastic Block Store" ] && [ -b "/dev/$nvme_dev" ]; then
        dev="/dev/$nvme_dev"
        break
      fi
    done
  fi
  [ -n "$dev" ] || return 0
  fs_type=$(blkid -o value -s TYPE "$dev" 2>/dev/null || true)
  pt_type=$(blkid -o value -s PTTYPE "$dev" 2>/dev/null || true)
  if [ -n "$pt_type" ]; then
    echo "[cloudrig] [ERROR] Games disk $dev has partition table ($pt_type); refusing to format or mount raw device." >&2
    return 1
  fi
  if [ -z "$fs_type" ]; then
    echo "[cloudrig] Formatting new persistent games disk $dev as ext4..."
    mkfs.ext4 -F "$dev"
  elif [ "$fs_type" != "ext4" ]; then
    echo "[cloudrig] [ERROR] Games disk $dev has unsupported filesystem '$fs_type' (expected ext4)." >&2
    return 1
  fi
  mkdir -p /home/gamer/Games
  if ! mountpoint -q /home/gamer/Games; then
    mount -o defaults,noatime "$dev" /home/gamer/Games
  fi
  resize2fs "$dev"
  if id -u gamer >/dev/null 2>&1; then
    chown gamer:gamer /home/gamer/Games
  fi
  uuid=$(blkid -o value -s UUID "$dev")
  if [ -z "$uuid" ]; then
    echo "[cloudrig] [ERROR] Could not read UUID for games disk $dev." >&2
    return 1
  fi
  if ! grep -q "/home/gamer/Games" /etc/fstab; then
    echo "UUID=$uuid /home/gamer/Games ext4 defaults,noatime,nofail 0 2" >> /etc/fstab
  fi
  echo "[cloudrig] Persistent games disk mounted at /home/gamer/Games (UUID=$uuid)"
}

IDLE_MIN="${CLOUDRIG_IDLE_MIN:-15}"
MAX_SESSION_HOURS="${CLOUDRIG_MAX_SESSION_HOURS:-6}"

if [[ ! "$IDLE_MIN" =~ ^[0-9]+$ ]]; then
  echo "[cloudrig] [WARN] Invalid CLOUDRIG_IDLE_MIN='$IDLE_MIN' — falling back to 15"
  IDLE_MIN=15
else
  IDLE_MIN=$((10#$IDLE_MIN))
fi

if [[ ! "$MAX_SESSION_HOURS" =~ ^[0-9]+$ ]]; then
  echo "[cloudrig] [WARN] Invalid CLOUDRIG_MAX_SESSION_HOURS='$MAX_SESSION_HOURS' — falling back to 6"
  MAX_SESSION_HOURS=6
else
  MAX_SESSION_HOURS=$((10#$MAX_SESSION_HOURS))
fi

# Always refresh Layer 2 watchdog limits on boot, even when bootstrap already completed.
if [ -w "$(dirname "$WATCHDOG_CONF")" ] || [ -w "$WATCHDOG_CONF" ]; then
  cat << CONF_EOF > "$WATCHDOG_CONF"
IDLE_LIMIT='${IDLE_MIN}'
MAX_SESSION_HOURS='${MAX_SESSION_HOURS}'
BOOT_GRACE='20'
CONF_EOF
fi

if [ -f "$READY_FILE" ]; then
  mount_games_disk
  echo "[cloudrig] Bootstrap already completed ($READY_FILE exists) — watchdog config refreshed, skipping full bootstrap."
  exit 0
fi

echo "[cloudrig] Bootstrap started at $(date -u +%FT%TZ)"

TS_AUTH_KEY="${CLOUDRIG_TS_AUTH_KEY:-}"
TS_HOSTNAME="${CLOUDRIG_TS_HOSTNAME:-cloudrig-box}"
SUNSHINE_USER="${CLOUDRIG_SUNSHINE_USER:-cloudrig}"
SUNSHINE_PASS="${CLOUDRIG_SUNSHINE_PASS:-}"
GAME_RES="${CLOUDRIG_GAME_RES:-1920x1080}"

if [[ "$GAME_RES" =~ ^([1-9][0-9]*)x([1-9][0-9]*)$ ]]; then
  GAME_RES_W="${BASH_REMATCH[1]}"
  GAME_RES_H="${BASH_REMATCH[2]}"
  GAME_RES="${GAME_RES_W}x${GAME_RES_H}"
else
  echo "[cloudrig] [WARN] Invalid CLOUDRIG_GAME_RES='$GAME_RES' — falling back to 1920x1080"
  GAME_RES="1920x1080"
  GAME_RES_W=1920
  GAME_RES_H=1080
fi

FALLBACK_W=1920 FALLBACK_H=1080 FALLBACK_FPS=60
if [[ "${CLOUDRIG_GAME_RES:-}" =~ ^([1-9][0-9]{2,3})[xX]([1-9][0-9]{2,3})$ ]] && (( BASH_REMATCH[1] >= 640 && BASH_REMATCH[1] <= 7680 && BASH_REMATCH[2] >= 480 && BASH_REMATCH[2] <= 4320 )); then
  FALLBACK_W="${BASH_REMATCH[1]}" FALLBACK_H="${BASH_REMATCH[2]}"
fi
FALLBACK_RES="${FALLBACK_W}x${FALLBACK_H}"
if [[ "${CLOUDRIG_GAME_FPS:-}" =~ ^[1-9][0-9]*$ ]] && (( CLOUDRIG_GAME_FPS >= 24 && CLOUDRIG_GAME_FPS <= 240 )); then
  FALLBACK_FPS="$CLOUDRIG_GAME_FPS"
fi
VIRTUAL_W=7680
VIRTUAL_H=4320
(( FALLBACK_W > VIRTUAL_W )) && VIRTUAL_W="$FALLBACK_W"
(( FALLBACK_H > VIRTUAL_H )) && VIRTUAL_H="$FALLBACK_H"

export DEBIAN_FRONTEND=noninteractive

rm -f "$FAILED_FILE"
CURRENT_STEP="init"
CURRENT_INDEX=0
CURRENT_TOTAL=8
CURRENT_ERROR=""

emit_stage() {
  local id="$1" idx="$2" total="$3" state="$4" msg="$5"
  msg="${msg//$'\r'/ }"
  msg="${msg//$'\n'/ }"
  echo "[cloudrig:stage] id=${id} index=${idx} total=${total} state=${state} msg=${msg}"
}

begin_stage() {
  CURRENT_STEP="$1"
  CURRENT_INDEX="$2"
  CURRENT_TOTAL="$3"
  CURRENT_ERROR=""
  emit_stage "$1" "$2" "$3" "running" "$4"
}

on_bootstrap_error() {
  local rc=$?
  local line="${BASH_LINENO[0]:-0}"
  trap - ERR
  set +e
  (( rc == 0 )) && rc=1
  local step="${CURRENT_STEP:-unknown}"
  local idx="${CURRENT_INDEX:-0}"
  local total="${CURRENT_TOTAL:-8}"
  local msg="${CURRENT_ERROR:-Command failed at line ${line} (exit code ${rc})}"
  msg="${msg//$'\r'/ }"
  msg="${msg//$'\n'/ }"
  mkdir -p "$(dirname "$FAILED_FILE")"
  cat << FAIL_EOF > "$FAILED_FILE"
timestamp=$(date -u +%FT%TZ)
step=${step}
index=${idx}
total=${total}
exit_code=${rc}
error=${msg}
FAIL_EOF
  chmod 0644 "$FAILED_FILE" 2>/dev/null || true
  rm -f "$READY_FILE" /var/run/cloudrig-ready
  emit_stage "$step" "$idx" "$total" "failed" "$msg"
  echo "[cloudrig] Bootstrap failed: step=${step} exit_code=${rc} error=${msg}"
  exit "$rc"
}
trap on_bootstrap_error ERR

run_tailscale_up() {
  (
    umask 077
    key_file=$(mktemp /tmp/cloudrig-ts-authkey.XXXXXX)
    trap 'rm -f "$key_file"' EXIT INT TERM
    chmod 600 "$key_file"
    printf '%s' "$TS_AUTH_KEY" > "$key_file"
    tailscale up --authkey="file:${key_file}" --hostname="$TS_HOSTNAME" --ssh --force-reauth
  )
}

# 1. Install Tailscale FIRST so private VPN & SSH come online within ~1 minute
begin_stage "tailscale" 1 8 "Installing Tailscale VPN"
echo "[cloudrig] [1/8] Installing Tailscale VPN..."
dpkg --add-architecture i386
apt-get update -y
apt-get install -y --no-install-recommends curl wget ca-certificates gnupg lsb-release jq
if ! command -v tailscale >/dev/null 2>&1; then
  CURRENT_ERROR="Failed to install Tailscale package"
  TAILSCALE_KEYRING_URL="https://pkgs.tailscale.com/stable/ubuntu/jammy.noarmor.gpg"
  TAILSCALE_KEYRING_SHA256="3e03dacf222698c60b8e2f990b809ca1b3e104de127767864284e6c228f1fb39"
  TAILSCALE_KEYRING_TMP="$(mktemp /tmp/tailscale-keyring.XXXXXX.gpg)"
  curl -fsSL "$TAILSCALE_KEYRING_URL" -o "$TAILSCALE_KEYRING_TMP"
  if ! printf '%s  %s\n' "$TAILSCALE_KEYRING_SHA256" "$TAILSCALE_KEYRING_TMP" | sha256sum -c -; then
    CURRENT_ERROR="Tailscale APT keyring SHA-256 verification failed"
    echo "[cloudrig] [ERROR] Tailscale APT keyring SHA-256 verification failed" >&2
    rm -f "$TAILSCALE_KEYRING_TMP"
    false
  fi
  install -d -m 0755 /usr/share/keyrings
  install -m 0644 "$TAILSCALE_KEYRING_TMP" /usr/share/keyrings/tailscale-archive-keyring.gpg
  rm -f "$TAILSCALE_KEYRING_TMP"
  cat << 'TS_REPO_EOF' > /etc/apt/sources.list.d/tailscale.list
deb [signed-by=/usr/share/keyrings/tailscale-archive-keyring.gpg] https://pkgs.tailscale.com/stable/ubuntu jammy main
TS_REPO_EOF
  apt-get update -y
  apt-get install -y --no-install-recommends tailscale
  CURRENT_ERROR=""
fi
if [ -n "$TS_AUTH_KEY" ]; then
  CURRENT_ERROR="Tailscale join failed -- verify TAILSCALE_AUTH_KEY is reusable and not expired"
  run_tailscale_up
  CURRENT_ERROR=""
  emit_stage "tailscale" 1 8 "ok" "Tailscale VPN connected"
else
  echo "[cloudrig] [WARN] CLOUDRIG_TS_AUTH_KEY is empty — skipping Tailscale auto-join"
  emit_stage "tailscale" 1 8 "warn" "CLOUDRIG_TS_AUTH_KEY is empty -- skipped Tailscale auto-join"
fi

# 2. Desktop, audio, and system packages
begin_stage "desktop-audio" 2 8 "Installing desktop, audio, and system packages"
echo "[cloudrig] [2/8] Installing desktop, audio, and system packages..."
CURRENT_ERROR="Failed to install desktop and audio packages"
apt-get install -y --no-install-recommends \
  xorg x11-xserver-utils xfce4 xfce4-goodies lightdm pulseaudio dbus-x11 \
  ubuntu-drivers-common pciutils xdotool libvulkan1 vulkan-tools
emit_stage "desktop-audio" 2 8 "ok" "Desktop and audio packages installed"

# 3. Create gaming user if missing (restricted to non-root desktop/streaming groups)
begin_stage "gamer-user" 3 8 "Configuring gamer user and log permissions"
echo "[cloudrig] [3/8] Configuring gamer user..."
if ! id -u gamer >/dev/null 2>&1; then
  CURRENT_ERROR="Failed to create gamer user"
  useradd -m -s /bin/bash -G video,audio,render,input gamer
fi
# Keep bootstrap log readable by gamer over Tailscale SSH without requiring sudo
chown root:gamer "$LOG" && chmod 0640 "$LOG"
emit_stage "gamer-user" 3 8 "ok" "Gamer user and permissions configured"

begin_stage "games-disk" 4 8 "Checking for persistent games disk"
# 4. Mount persistent secondary games disk if attached (GCP google-cloudrig-games or AWS EBS)
echo "[cloudrig] [4/8] Checking for persistent games disk..."
EXPECT_GAMES_DISK="${CLOUDRIG_EXPECT_GAMES_DISK:-0}"
GAMES_DISK_TIMEOUT="${CLOUDRIG_GAMES_DISK_TIMEOUT:-90}"
GAMES_DISK_POLL_INTERVAL="${CLOUDRIG_GAMES_DISK_POLL_INTERVAL:-2}"

resolve_root_disk() {
  local root_src resolved pkname
  root_src=$(findmnt -no SOURCE / 2>/dev/null || true)
  if [ -z "$root_src" ]; then
    echo ""
    return
  fi
  resolved=$(readlink -f "$root_src" 2>/dev/null || echo "$root_src")
  pkname=$(lsblk -no PKNAME "$resolved" 2>/dev/null | head -n1 || true)
  if [ -n "$pkname" ]; then
    echo "$pkname"
  else
    basename "$resolved"
  fi
}

detect_games_disk() {
  local root_disk="$1"
  local gcp_link="/dev/disk/by-id/google-cloudrig-games"
  local resolved dev model_file model

  if [ -b "$gcp_link" ]; then
    resolved=$(readlink -f "$gcp_link" 2>/dev/null || echo "$gcp_link")
    if [ -z "$root_disk" ] || [ "$(basename "$resolved")" != "$root_disk" ]; then
      echo "$gcp_link"
      return 0
    fi
  fi

  for model_file in /sys/block/nvme*/device/model; do
    [ -r "$model_file" ] || continue
    dev=$(basename "$(dirname "$(dirname "$model_file")")")
    if [ -n "$root_disk" ] && [ "$dev" = "$root_disk" ]; then
      continue
    fi
    model=$(sed 's/^[[:space:]]*//;s/[[:space:]]*$//' "$model_file" 2>/dev/null || true)
    if [ "$model" = "Amazon Elastic Block Store" ] && [ -b "/dev/$dev" ]; then
      echo "/dev/$dev"
      return 0
    fi
  done

  return 1
}

ROOT_DISK=$(resolve_root_disk)
GAMES_DEV=""
if [ "$EXPECT_GAMES_DISK" = "1" ]; then
  if [[ ! "$GAMES_DISK_TIMEOUT" =~ ^[0-9]+$ ]]; then
    GAMES_DISK_TIMEOUT=90
  fi
  if [[ ! "$GAMES_DISK_POLL_INTERVAL" =~ ^[1-9][0-9]*$ ]]; then
    GAMES_DISK_POLL_INTERVAL=2
  fi
  games_deadline=$(( $(date +%s) + GAMES_DISK_TIMEOUT ))
  while true; do
    if GAMES_DEV=$(detect_games_disk "$ROOT_DISK"); then
      break
    fi
    if [ "$(date +%s)" -ge "$games_deadline" ]; then
      CURRENT_ERROR="Expected persistent games disk was not detected within ${GAMES_DISK_TIMEOUT}s"
      echo "[cloudrig] [ERROR] Expected persistent games disk was not detected within ${GAMES_DISK_TIMEOUT}s" >&2
      exit 1
    fi
    sleep "$GAMES_DISK_POLL_INTERVAL"
  done
else
  GAMES_DEV=$(detect_games_disk "$ROOT_DISK" || true)
fi
if [ -n "$GAMES_DEV" ]; then
  if ! blkid "$GAMES_DEV" >/dev/null 2>&1; then
    echo "[cloudrig] Formatting new persistent games disk $GAMES_DEV as ext4..."
    mkfs.ext4 -F "$GAMES_DEV"
  fi
  mkdir -p /home/gamer/Games
  if ! mountpoint -q /home/gamer/Games; then
    if ! mount -o defaults,noatime "$GAMES_DEV" /home/gamer/Games; then
      CURRENT_ERROR="Failed to mount persistent games disk $GAMES_DEV at /home/gamer/Games"
      echo "[cloudrig] [ERROR] Failed to mount persistent games disk $GAMES_DEV at /home/gamer/Games" >&2
      exit 1
    fi
  fi
  # Online-expand ext4 filesystem if the persistent disk was upgraded to a larger size
  resize2fs "$GAMES_DEV" >/dev/null 2>&1 || true
  chown -R gamer:gamer /home/gamer/Games
  GAMES_UUID=$(blkid -s UUID -o value "$GAMES_DEV" 2>/dev/null || true)
  if [ -z "$GAMES_UUID" ]; then
    CURRENT_ERROR="Failed to read filesystem UUID for persistent games disk $GAMES_DEV"
    echo "[cloudrig] [ERROR] Failed to read filesystem UUID for persistent games disk $GAMES_DEV" >&2
    exit 1
  fi
  if ! grep -q "/home/gamer/Games" /etc/fstab; then
    echo "UUID=${GAMES_UUID} /home/gamer/Games ext4 defaults,noatime,nofail 0 2" >> /etc/fstab
  fi
  echo "[cloudrig] Persistent games disk mounted at /home/gamer/Games (UUID=${GAMES_UUID})"
fi
if declare -F emit_stage >/dev/null 2>&1; then
  if [ -n "$GAMES_DEV" ]; then
    emit_stage "games-disk" 4 8 "ok" "Persistent games disk mounted at /home/gamer/Games"
  else
    emit_stage "games-disk" 4 8 "ok" "No secondary games disk attached"
  fi
fi

# 5. Install full desktop/graphics NVIDIA driver + headless Xorg virtual DFP-0 (1920x1080)
begin_stage "nvidia-display" 5 8 "Configuring NVIDIA desktop driver and headless virtual display"
echo "[cloudrig] [5/8] Configuring NVIDIA desktop driver and headless virtual display..."
NEED_REBOOT=0
if lspci | grep -qi nvidia; then
  if ! command -v nvidia-smi >/dev/null 2>&1; then
    echo "[cloudrig] Installing full NVIDIA desktop graphics driver (nvidia-driver-550)..."
    CURRENT_ERROR="NVIDIA desktop driver installation failed (nvidia-driver-550)"
    apt-get install -y nvidia-driver-550 libnvidia-gl-550:i386 || apt-get install -y nvidia-driver-550
    CURRENT_ERROR=""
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

  # Virtual DFP-0 with high-ceiling framebuffer and 24-240 Hz range for cvt+xrandr switching
  XORG_MODES='"1920x1080"'
  if [ "$FALLBACK_RES" != "1920x1080" ]; then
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
    VertRefresh     24.0 - 240.0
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
emit_stage "nvidia-display" 5 8 "ok" "NVIDIA driver and headless virtual display configured"

# 6. Install Sunshine (Moonlight host) + Tailscale-tuned config + systemd service
begin_stage "sunshine" 6 8 "Installing Sunshine streaming server"
CURRENT_STEP="sunshine-install"
echo "[cloudrig] [6/8] Installing Sunshine streaming server..."
if [ -n "${TS_AUTH_KEY:-}" ] && ! tailscale status >/dev/null 2>&1; then
  CURRENT_ERROR="Tailscale VPN went offline before Sunshine setup"
  run_tailscale_up
  CURRENT_ERROR=""
fi
unset CLOUDRIG_TS_AUTH_KEY TS_AUTH_KEY
if ! command -v sunshine >/dev/null 2>&1; then
  SUNSHINE_DEB="/tmp/sunshine.deb"
  SUNSHINE_DEB_URL="https://github.com/LizardByte/Sunshine/releases/download/v2026.914.233613/sunshine_2026.914.233613-1+ubuntu22.04_amd64.deb"
  SUNSHINE_DEB_SHA256="c7645396027b0601a09d49de89674b80b3c9ac7a3dffe0d52703738dab072f1c"
  CURRENT_ERROR="Download failed for sunshine"
  curl -fsSL "$SUNSHINE_DEB_URL" -o "$SUNSHINE_DEB"
  if [ ! -s "$SUNSHINE_DEB" ]; then
    CURRENT_ERROR="Downloaded Sunshine package is missing or empty"
    rm -f "$SUNSHINE_DEB"
    false
  fi
  if ! printf '%s  %s\n' "$SUNSHINE_DEB_SHA256" "$SUNSHINE_DEB" | sha256sum -c -; then
    CURRENT_ERROR="Sunshine .deb SHA-256 verification failed"
    echo "[cloudrig] [ERROR] Sunshine .deb SHA-256 verification failed" >&2
    rm -f "$SUNSHINE_DEB"
    false
  fi
  CURRENT_ERROR="Failed to install Sunshine package"
  apt-get install -y "$SUNSHINE_DEB"
  rm -f "$SUNSHINE_DEB"
  if ! command -v sunshine >/dev/null 2>&1; then
    CURRENT_ERROR="Sunshine binary missing after package installation"
    false
  fi
  CURRENT_ERROR=""
fi

CURRENT_STEP="sunshine-config"
command -v sunshine >/dev/null 2>&1
cat << DISPCONF_EOF > /etc/cloudrig-display.conf
FALLBACK_WIDTH=${FALLBACK_W}
FALLBACK_HEIGHT=${FALLBACK_H}
FALLBACK_FPS=${FALLBACK_FPS}
DISPLAY_OUTPUT=DFP-0
DISPCONF_EOF

cat << 'DISPSWITCH_EOF' > /usr/local/bin/cloudrig-display-switch.sh
#!/usr/bin/env bash
set -u
export DISPLAY="${DISPLAY:-:0}" XAUTHORITY="${XAUTHORITY:-/home/gamer/.Xauthority}"
[[ -r /etc/cloudrig-display.conf ]] && . /etc/cloudrig-display.conf
FW="${FALLBACK_WIDTH:-1920}" FH="${FALLBACK_HEIGHT:-1080}" FF="${FALLBACK_FPS:-60}" OUT="${DISPLAY_OUTPUT:-DFP-0}"
LOG="/tmp/cloudrig-display.log"
log(){ local m="[cloudrig-display] [$1] ${*:2}"; echo "$m" >&2; printf '%s %s\n' "$(date -u +%FT%TZ)" "$m" >> "$LOG" 2>/dev/null || true; logger -t cloudrig-display "$m" 2>/dev/null || true; }
get_out(){ local q; q=$(xrandr --query 2>&1) || { log WARN "xrandr --query failed: $q"; echo "$OUT"; return; }; grep -q "^${OUT} connected" <<< "$q" && { echo "$OUT"; return; }; local f; f=$(awk '/ connected/{print $1; exit}' <<< "$q"); echo "${f:-$OUT}"; }
chk(){ local r="${1%%.*}"; [[ "$r" =~ ^[1-9][0-9]*$ ]] && (( r >= $2 && r <= $3 )) && echo "$r"; }
apply(){
  local w h f o co ml tm m e
  o=$(get_out)
  w=$(chk "$1" 640 7680) || { log WARN "Invalid width: ${1:-}"; return 1; }
  h=$(chk "$2" 480 4320) || { log WARN "Invalid height: ${2:-}"; return 1; }
  f=$(chk "$3" 24 240) || { log WARN "Invalid FPS: ${3:-}"; return 1; }
  co=$(cvt "$w" "$h" "$f" 2>&1) || { log WARN "cvt failed for ${w}x${h}@${f}: $co"; return 1; }
  ml=$(sed -n 's/^[[:space:]]*Modeline[[:space:]]\+//p' <<< "$co" | head -n1)
  [[ -z "$ml" ]] && { log WARN "cvt produced no modeline for ${w}x${h}@${f}: $co"; return 1; }
  read -r _ tm <<< "$ml"
  [[ -z "$tm" || ! "$tm" =~ ^[0-9.[:space:]+a-zA-Z-]+$ ]] && { log WARN "Bad cvt timings"; return 1; }
  m="cloudrig_${w}x${h}_${f}"
  e=$(xrandr --newmode "$m" $tm 2>&1) || [[ "$e" == *"BadName"* || "$e" == *"already exists"* ]] || log WARN "xrandr --newmode $m failed: $e"
  e=$(xrandr --addmode "$o" "$m" 2>&1) || log WARN "xrandr --addmode $o $m failed: $e"
  e=$(xrandr --output "$o" --mode "$m" 2>&1) && { log INFO "Switched $o to ${w}x${h}@${f}Hz"; return 0; }
  log WARN "xrandr --output $o --mode $m failed: $e"
  e=$(xrandr --output "$o" --mode "${w}x${h}" --rate "$f" 2>&1) && { log INFO "Switched $o to ${w}x${h}@${f}Hz"; return 0; }
  log WARN "xrandr rejected ${w}x${h}@${f}Hz on $o: $e"; return 1
}
fallback(){ apply "$FW" "$FH" "$FF" && return 0; local o e; o=$(get_out); e=$(xrandr --output "$o" --mode 1920x1080 2>&1) && log WARN "Restored 1920x1080 on $o" || log WARN "xrandr fallback 1920x1080 on $o failed: $e"; }
case "${1:-start}" in
  start) apply "${SUNSHINE_CLIENT_WIDTH:-}" "${SUNSHINE_CLIENT_HEIGHT:-}" "${SUNSHINE_CLIENT_FPS:-$FF}" || fallback ;;
  stop) fallback ;;
  *) log WARN "Unknown action: ${1:-}" ;;
esac
exit 0
DISPSWITCH_EOF
chmod +x /usr/local/bin/cloudrig-display-switch.sh

# Tune Sunshine for Tailscale MTU + dynamic display switching
mkdir -p /home/gamer/.config/sunshine
SUNSHINE_CONF="/home/gamer/.config/sunshine/sunshine.conf"
CLOUDRIG_PREP_ENTRY='{"do":"/usr/local/bin/cloudrig-display-switch.sh start","undo":"/usr/local/bin/cloudrig-display-switch.sh stop","elevated":"false"}'
if [ ! -f /home/gamer/.config/sunshine/sunshine.conf ]; then
  cat << SUNCONF_EOF > "$SUNSHINE_CONF"
capture = x11
encoder = nvenc
packet_size = 1024
origin_web_ui_allowed = lan
global_prep_cmd = [${CLOUDRIG_PREP_ENTRY}]
SUNCONF_EOF
elif ! grep -q '/usr/local/bin/cloudrig-display-switch.sh' "$SUNSHINE_CONF"; then
  if grep -Eq '^[[:space:]]*global_prep_cmd[[:space:]]*=' "$SUNSHINE_CONF"; then
    EXISTING_PREP=$(grep -E '^[[:space:]]*global_prep_cmd[[:space:]]*=' "$SUNSHINE_CONF" | tail -n1 | sed -E 's/^[[:space:]]*global_prep_cmd[[:space:]]*=[[:space:]]*//')
    MERGED_PREP=$(printf '%s' "$EXISTING_PREP" | jq -c --argjson entry "$CLOUDRIG_PREP_ENTRY" 'if type == "array" then . + [$entry] else [$entry] end' 2>/dev/null || printf '[%s]' "$CLOUDRIG_PREP_ENTRY")
    TMP_CONF=$(mktemp "${SUNSHINE_CONF}.XXXXXX")
    grep -Ev '^[[:space:]]*global_prep_cmd[[:space:]]*=' "$SUNSHINE_CONF" > "$TMP_CONF" || true
    printf 'global_prep_cmd = %s\n' "$MERGED_PREP" >> "$TMP_CONF"
    mv "$TMP_CONF" "$SUNSHINE_CONF"
  else
    printf '\nglobal_prep_cmd = [%s]\n' "$CLOUDRIG_PREP_ENTRY" >> "$SUNSHINE_CONF"
  fi
fi
chown -R gamer:gamer /home/gamer/.config/sunshine

# Sunshine CLI only supports --creds <user> <pass> (no stdin/env mode);
# runuser avoids intermediate shell parsing/quoting issues.
if [ -n "$SUNSHINE_PASS" ]; then
  CURRENT_ERROR="Sunshine credential configuration failed"
  runuser -u gamer -- sunshine --creds "$SUNSHINE_USER" "$SUNSHINE_PASS" >/dev/null 2>&1
  CURRENT_ERROR=""
else
  echo "[cloudrig] [WARN] CLOUDRIG_SUNSHINE_PASS is empty — skipping Sunshine credential setup"
fi
unset CLOUDRIG_SUNSHINE_PASS SUNSHINE_PASS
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
emit_stage "sunshine" 6 8 "ok" "Sunshine streaming server configured"

# 7. Install Steam (optional -- non-blocking warning on failure)
begin_stage "steam" 7 8 "Installing Steam client"
CURRENT_STEP="steam"
echo "[cloudrig] [7/8] Installing Steam..."
STEAM_WARN=""
if ! command -v steam >/dev/null 2>&1; then
  echo steam steam/question select "I AGREE" | debconf-set-selections || true
  echo steam steam/license note '' | debconf-set-selections || true
  if ! apt-get install -y steam-installer; then
    STEAM_WARN="Steam install failed (optional)"
  fi
fi
if [ -n "$STEAM_WARN" ]; then
  echo "[cloudrig] [WARN] $STEAM_WARN"
  emit_stage "steam" 7 8 "warn" "$STEAM_WARN"
else
  emit_stage "steam" 7 8 "ok" "Steam client installed"
fi

# 8. Install 3-signal idle + max-session auto-stop watchdog (streaming, downloads, Steam unpacking)
begin_stage "watchdog" 8 8 "Installing 3-signal idle and session cost watchdog"
CURRENT_STEP="watchdog"
echo "[cloudrig] [8/8] Installing 3-signal idle & session cost watchdog..."
cat << 'WATCHDOG_EOF' > /usr/local/bin/cloudrig-idle-watchdog.sh
#!/usr/bin/env bash
# CloudRig Layer-2 on-host dead-man's switch.
# Checks 3 busy signals before counting an idle minute:
#   1. Streaming   -> outbound bytes on tailscale0 >= 200 KB/min
#   2. Downloading -> inbound bytes on default WAN NIC >= 10 MB/min
#   3. Installing  -> Steam appmanifest StateFlags & 1024 with recent file writes
set -euo pipefail

if [[ -r /etc/cloudrig-watchdog.conf ]]; then
  while IFS='=' read -r key val || [[ -n "$key" ]]; do
    [[ -z "$key" || "$key" == \#* ]] && continue
    val="${val%$'\r'}"
    if [[ "$val" == \'*\' ]]; then
      val="${val#\'}"
      val="${val%\'}"
    elif [[ "$val" == \"*\" ]]; then
      val="${val#\"}"
      val="${val%\"}"
    fi
    case "$key" in
      IFACE)
        if [[ "$val" =~ ^[a-zA-Z0-9._-]+$ ]]; then IFACE="$val"; fi
        ;;
      IDLE_LIMIT)
        if [[ "$val" =~ ^[0-9]+$ ]]; then IDLE_LIMIT=$((10#$val)); fi
        ;;
      MAX_SESSION_HOURS)
        if [[ "$val" =~ ^[0-9]+$ ]]; then MAX_SESSION_HOURS=$((10#$val)); fi
        ;;
      THRESHOLD)
        if [[ "$val" =~ ^[0-9]+$ ]]; then THRESHOLD=$((10#$val)); fi
        ;;
      RX_THRESHOLD)
        if [[ "$val" =~ ^[0-9]+$ ]]; then RX_THRESHOLD=$((10#$val)); fi
        ;;
      BOOT_GRACE)
        if [[ "$val" =~ ^[0-9]+$ ]]; then BOOT_GRACE=$((10#$val)); fi
        ;;
      STEAM_QUIET)
        if [[ "$val" =~ ^[0-9]+$ ]]; then STEAM_QUIET=$((10#$val)); fi
        ;;
    esac
  done < /etc/cloudrig-watchdog.conf
fi

IFACE="${IFACE:-tailscale0}"
IDLE_LIMIT="${IDLE_LIMIT:-15}"
MAX_SESSION_HOURS="${MAX_SESSION_HOURS:-6}"
THRESHOLD="${THRESHOLD:-204800}"         # 200 KB/min outbound streaming
RX_THRESHOLD="${RX_THRESHOLD:-10485760}" # 10 MB/min inbound game download
BOOT_GRACE="${BOOT_GRACE:-20}"           # minutes after boot before idle counter arms
STEAM_QUIET="${STEAM_QUIET:-10}"         # minutes since last file write for active Steam install
STATE="/var/lib/cloudrig-watchdog"

# Live-poll cloud instance metadata (GCP attribute or AWS IMDSv2 tags) with <=2s timeout.
# Any parsed value must be a non-negative integer; on timeout/error, local config remains active.
if command -v curl >/dev/null 2>&1; then
  meta_synced=0
  gcp_meta=$(curl -fsS --connect-timeout 1 --max-time 2 \
    -H "Metadata-Flavor: Google" \
    "http://169.254.169.254/computeMetadata/v1/instance/attributes/cloudrig-watchdog-config" 2>/dev/null || true)
  if [[ -n "$gcp_meta" ]]; then
    if [[ "$gcp_meta" =~ \"IDLE_LIMIT\"[[:space:]]*:[[:space:]]*([0-9]+) ]]; then
      IDLE_LIMIT=$((10#${BASH_REMATCH[1]}))
      meta_synced=1
    fi
    if [[ "$gcp_meta" =~ \"MAX_SESSION_HOURS\"[[:space:]]*:[[:space:]]*([0-9]+) ]]; then
      MAX_SESSION_HOURS=$((10#${BASH_REMATCH[1]}))
      meta_synced=1
    fi
    if [[ "$gcp_meta" =~ \"BOOT_GRACE\"[[:space:]]*:[[:space:]]*([0-9]+) ]]; then
      BOOT_GRACE=$((10#${BASH_REMATCH[1]}))
    fi
  else
    imds_tok=$(curl -fsS --connect-timeout 1 --max-time 2 \
      -X PUT "http://169.254.169.254/latest/api/token" \
      -H "X-aws-ec2-metadata-token-ttl-seconds: 60" 2>/dev/null || true)
    if [[ -n "$imds_tok" ]]; then
      aws_idle=$(curl -fsS --connect-timeout 1 --max-time 2 \
        -H "X-aws-ec2-metadata-token: $imds_tok" \
        "http://169.254.169.254/latest/meta-data/tags/instance/CloudRigIdleMin" 2>/dev/null || true)
      aws_idle="${aws_idle%$'\r'}"
      if [[ "$aws_idle" =~ ^[0-9]+$ ]]; then
        IDLE_LIMIT=$((10#$aws_idle))
        meta_synced=1
      fi
      aws_max=$(curl -fsS --connect-timeout 1 --max-time 2 \
        -H "X-aws-ec2-metadata-token: $imds_tok" \
        "http://169.254.169.254/latest/meta-data/tags/instance/CloudRigMaxSessionHours" 2>/dev/null || true)
      aws_max="${aws_max%$'\r'}"
      if [[ "$aws_max" =~ ^[0-9]+$ ]]; then
        MAX_SESSION_HOURS=$((10#$aws_max))
        meta_synced=1
      fi
    fi
  fi
  if (( meta_synced == 1 )); then
    cat << CONF_REFRESH_EOF > /etc/cloudrig-watchdog.conf 2>/dev/null || true
IDLE_LIMIT='${IDLE_LIMIT}'
MAX_SESSION_HOURS='${MAX_SESSION_HOURS}'
BOOT_GRACE='${BOOT_GRACE}'
CONF_REFRESH_EOF
  fi
fi

mkdir -p "$STATE"

notify_user() {
  local msg=$1 uid
  uid=$(id -u gamer 2>/dev/null || true)
  if [[ -n "$uid" ]] && command -v notify-send >/dev/null 2>&1; then
    timeout 3 runuser -u gamer -- env DISPLAY=:0 XAUTHORITY=/home/gamer/.Xauthority \
      DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/${uid}/bus" \
      notify-send -u critical -t 15000 "CloudRig Shutdown Warning" "$msg" >/dev/null 2>&1 || true
  fi
  wall "CloudRig: $msg" >/dev/null 2>&1 || true
}

# Hard max-session cap (protects against runaway sessions)
uptime_sec=$(awk '{print int($1)}' /proc/uptime)
uptime_min=$(( uptime_sec / 60 ))
if (( MAX_SESSION_HOURS > 0 )); then
  max_sec=$(( MAX_SESSION_HOURS * 3600 ))
  if (( uptime_sec >= max_sec )); then
    if [[ ! -f "$STATE/pending_max" ]]; then
      touch "$STATE/pending_max"
      logger -t cloudrig-watchdog "Max session limit (${MAX_SESSION_HOURS}h) reached. Scheduling shutdown in 2 minutes."
      notify_user "Max session limit (${MAX_SESSION_HOURS}h) reached. VM shutting down in 2 minutes. Save your game now!"
      /sbin/shutdown -h +2 "cloudrig max session cap"
    fi
    exit 0
  elif (( uptime_sec >= max_sec - 300 )); then
    if [[ ! -f "$STATE/warned_max" ]]; then
      touch "$STATE/warned_max"
      logger -t cloudrig-watchdog "Max session limit (${MAX_SESSION_HOURS}h) in 5 minutes."
      notify_user "Max session limit (${MAX_SESSION_HOURS}h) in 5 minutes. Save your game soon."
    fi
  else
    rm -f "$STATE/warned_max" "$STATE/pending_max"
  fi
fi

# Boot grace window: reset persisted idle counter so wake-up never shuts down immediately
if (( uptime_min < BOOT_GRACE )); then
  echo 0 > "$STATE/idle" 2>/dev/null || true
  rm -f "$STATE/warned_idle" "$STATE/pending_idle"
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
  rm -f "$STATE/warned_idle"
  if [[ -f "$STATE/pending_idle" ]]; then
    /sbin/shutdown -c >/dev/null 2>&1 || true
    rm -f "$STATE/pending_idle"
    logger -t cloudrig-watchdog "Activity resumed; cancelled pending idle shutdown."
    notify_user "Activity detected. Pending idle shutdown cancelled."
  fi
else
  idle=$(( idle + 1 ))
fi
echo "$idle" > "$STATE/idle"

logger -t cloudrig-watchdog \
  "tx=${tx_delta}B rx=${rx_delta}B streaming=${streaming} downloading=${downloading} installing=${installing} idle=${idle}/${IDLE_LIMIT}"

if (( idle >= IDLE_LIMIT )); then
  if [[ ! -f "$STATE/pending_idle" ]]; then
    touch "$STATE/pending_idle"
    logger -t cloudrig-watchdog "Idle limit (${IDLE_LIMIT}m) reached with no stream, download, or Steam install. Scheduling shutdown in 2 minutes."
    notify_user "VM idle for ${IDLE_LIMIT}m. Shutting down in 2 minutes unless activity resumes."
    /sbin/shutdown -h +2 "cloudrig idle watchdog"
  fi
elif (( IDLE_LIMIT > 2 && idle >= IDLE_LIMIT - 2 )); then
  if [[ ! -f "$STATE/warned_idle" ]]; then
    touch "$STATE/warned_idle"
    rem_min=$(( IDLE_LIMIT - idle ))
    logger -t cloudrig-watchdog "Idle warning: ${idle}/${IDLE_LIMIT}m idle. Shutdown countdown starts in ${rem_min}m unless activity resumes."
    notify_user "VM idle (${idle}/${IDLE_LIMIT}m). Shutdown countdown starts in ${rem_min} minute(s)."
  fi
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
emit_stage "watchdog" 8 8 "ok" "Idle and session watchdog installed"

CURRENT_STEP="verify-sunshine"
CURRENT_ERROR="Sunshine binary or systemd service verification failed"
command -v sunshine >/dev/null 2>&1
systemctl is-enabled cloudrig-sunshine.service >/dev/null 2>&1

trap - ERR
mkdir -p "$(dirname "$READY_FILE")"
rm -f "$FAILED_FILE"
touch "$READY_FILE"
touch /var/run/cloudrig-ready
echo "[cloudrig] Bootstrap complete at $(date -u +%FT%TZ)"

if [ "$NEED_REBOOT" -eq 1 ]; then
  echo "[cloudrig] Rebooting once to activate freshly installed NVIDIA driver..."
  /sbin/reboot
else
  systemctl restart lightdm || true
  systemctl restart cloudrig-sunshine.service || true
fi
