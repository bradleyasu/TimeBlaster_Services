#!/usr/bin/env bash
# timeblaster-update: install a Timeblaster release from GitHub, on the Pi.
#
# For updating a Timeblaster you cannot SSH to -- one in someone else's house,
# reached through the Raspberry Pi Connect browser terminal. See
# docs/remote-updates.md for the whole process.
#
#   sudo bash timeblaster-update.sh <tag>        install a release
#   sudo bash timeblaster-update.sh --rollback   put back what the last update replaced
#
# What an install does, in order, stopping at the first problem:
#
#   1. downloads the release's files and checks every one against SHA256SUMS;
#   2. saves the programs it is about to replace under /var/backups/timeblaster;
#   3. installs timeblasterd, timeblaster-wifi and tbctl together (they must
#      always match -- an old helper once refused to start after a config
#      change, and took the power button and Wi-Fi setup with it), the boot
#      screen script, the timeblaster-diagnose report tool, and the Nano
#      firmware image, which is only staged: the
#      firmware never installs itself, it waits for the app's button;
#   4. restarts the Timeblaster's services and waits for `tbctl health` to say
#      OK. If it does not within 90 seconds, it puts the saved programs back,
#      restarts again, and says so.
#
# It changes nothing else: not the configuration, not systemd units, not media
# or settings. A release that needs those changed says so in its notes.

set -euo pipefail

REPO="bradleyasu/TimeBlaster_Services"
BIN_DIR="/usr/local/bin"
LIB_DIR="/usr/local/lib/timeblaster"
FW_DIR="/usr/local/share/timeblaster/firmware"
BACKUPS="/var/backups/timeblaster"
HEALTH_WAIT=90
KEEP_BACKUPS=3

# The programs an update replaces, and where each lives.
PROGRAMS=(timeblasterd timeblaster-wifi tbctl timeblaster-splash)

say()  { printf '\n==> %s\n' "$*"; }
fail() { printf '\nUPDATE FAILED: %s\n' "$*" >&2; exit 1; }

[[ $EUID -eq 0 ]] || fail "run it with sudo: sudo bash $0 $*"

dest_of() {
  case "$1" in
    tbdisplay.py)           echo "$LIB_DIR/tbdisplay.py" ;;
    nano-firmware.bin)      echo "$FW_DIR/nano-firmware.bin" ;;
    nano-firmware.version)  echo "$FW_DIR/nano-firmware.version" ;;
    *)                      echo "$BIN_DIR/$1" ;;
  esac
}

restart_and_check() {
  say "Restarting the Timeblaster services"
  systemctl reset-failed timeblaster-wifi timeblaster 2>/dev/null || true
  systemctl restart timeblaster-wifi timeblaster
  local waited=0
  while (( waited < HEALTH_WAIT )); do
    sleep 3; waited=$((waited + 3))
    if tbctl health 2>/dev/null | grep -qE '^status +OK'; then
      return 0
    fi
  done
  return 1
}

show_state() {
  echo
  echo "Running: timeblasterd $(timeblasterd --version 2>/dev/null | awk '{print $2}')," \
       "timeblaster-wifi $(timeblaster-wifi --version 2>/dev/null | awk '{print $2}')," \
       "tbctl $(tbctl version 2>/dev/null | head -1 | awk '{print $2}')"
  echo "Firmware staged for the app's Update button: $(cat "$FW_DIR/nano-firmware.version" 2>/dev/null || echo none)"
  echo
  tbctl health 2>&1 || true
}

restore() {
  local from="$1"
  [[ -d "$from" ]] || fail "no backup at $from"
  for f in "$from"/*; do
    [[ -e "$f" ]] || continue
    local name; name=$(basename "$f")
    [[ "$name" == "release" ]] && continue
    install -m "$( [[ "$name" == *.py || "$name" == nano-firmware.* ]] && echo 0644 || echo 0755 )" \
      "$f" "$(dest_of "$name")"
  done
}

# --- Rollback ----------------------------------------------------------------

if [[ "${1:-}" == "--rollback" ]]; then
  last=$(ls -1d "$BACKUPS"/*/ 2>/dev/null | sort | tail -1 || true)
  [[ -n "$last" ]] || fail "there is no backup to roll back to"
  say "Rolling back to $(cat "$last/release" 2>/dev/null || echo 'the version before the last update')"
  restore "$last"
  if restart_and_check; then
    say "Rolled back. The Timeblaster is healthy."
  else
    say "Rolled back, but the health check is not OK yet. Send the output below."
  fi
  show_state
  exit 0
fi

# --- Install -----------------------------------------------------------------

TAG="${1:-}"
[[ "$TAG" =~ ^[A-Za-z0-9._-]+$ ]] || fail "give the release tag, e.g. sudo bash $0 v20261221-4645e62"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cd "$WORK"
BASE="https://github.com/$REPO/releases/download/$TAG"

say "Downloading release $TAG"
curl -fsSL --retry 3 -o SHA256SUMS "$BASE/SHA256SUMS" || fail "could not download $BASE/SHA256SUMS -- check the tag and the Timeblaster's internet connection"
mapfile -t FILES < <(awk '{print $2}' SHA256SUMS | sed 's/^\*//')
for f in "${FILES[@]}"; do
  [[ "$f" =~ ^[A-Za-z0-9._-]+$ ]] || fail "unexpected file name in SHA256SUMS: $f"
  curl -fsSL --retry 3 -o "$f" "$BASE/$f" || fail "could not download $f"
done

say "Checking every file against SHA256SUMS"
sha256sum -c SHA256SUMS || fail "a file does not match its checksum; nothing was installed"
for p in timeblasterd timeblaster-wifi tbctl; do
  [[ -f "$p" ]] || fail "the release is missing $p; nothing was installed"
done

say "Saving the current programs"
BACKUP="$BACKUPS/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$BACKUP"
for f in "${FILES[@]}"; do
  [[ "$f" == "SHA256SUMS" || "$f" == "timeblaster-update.sh" ]] && continue
  dest=$(dest_of "$f")
  [[ -e "$dest" ]] && cp -p "$dest" "$BACKUP/$f"
done
echo "$(timeblasterd --version 2>/dev/null || echo unknown)" > "$BACKUP/release"
# Keep the last few, so the disk never fills with old copies.
ls -1d "$BACKUPS"/*/ 2>/dev/null | sort | head -n -"$KEEP_BACKUPS" | xargs -r rm -rf
echo "Saved to $BACKUP"

say "Installing"
for f in "${FILES[@]}"; do
  [[ "$f" == "SHA256SUMS" || "$f" == "timeblaster-update.sh" ]] && continue
  dest=$(dest_of "$f")
  mkdir -p "$(dirname "$dest")"
  case "$f" in
    *.py|nano-firmware.*) install -m 0644 "$f" "$dest" ;;
    *)                    install -m 0755 "$f" "$dest" ;;
  esac
  echo "  $f -> $dest"
done
# A boot-screen helper's cached bytecode would outlive its new source.
rm -rf "$LIB_DIR/__pycache__"

if restart_and_check; then
  say "Updated to $TAG. The Timeblaster is healthy."
  show_state
  exit 0
fi

say "The health check did not pass within ${HEALTH_WAIT}s. Rolling back automatically."
restore "$BACKUP"
if restart_and_check; then
  say "Rolled back to the previous version, which is healthy. The update was NOT kept."
else
  say "Rolled back, but the health check is still not OK. Send the output below."
fi
show_state
exit 1
