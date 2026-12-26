#!/bin/bash
# reset-mac.sh: erase a Mac through the JetKVM and bring it back to a Mes box, each step checked on screen.
#
#   erase -> activate (internet over the JetKVM's USB cable, jkusbnet) -> Setup Assistant offline
#   (RigValet's walker on the JetKVM door, local account, no Apple Account) -> desktop -> Wi-Fi
#   -> Mes license link in Safari -> pkg install -> `mes status`.
#
# Walked by hand step by step on mes-m6 (Mac18,5, macOS 27.0 26A425) on 2026-12-06; this script is
# that sequence. First end-to-end run 2026-12-06 (with restarts at sa and pkg; fixes in its commit). Every step waits for its own text
# on a fresh frame (OCR) before it acts, and stops when the text does not come.
#
# Needs, on this Mac:
#   - jkvmd at $J: implair's launchd job com.brain.jkvmd (signed jkvmd.app with a Local Network grant,
#     jetkvm-kvm scripts/jkvmd-mac/bundle.sh); the Pi's old unit is only a fallback
#   - $OCR: an OCR binary printing "x y w h text" in frame px (m6-lab: ~/.cache/ocr)
#   - $JKSSH: ssh alias of the JetKVM (jkusbnet and jkconsumer in /userdata/mes/bin, the boot hook
#     /userdata/init.d/S06jkconsumer, the relative mouse off: jkconsumer takes its HID minor)
#   - $RV_BIN: rigvalet_headless and rigvalet_jk_engine built (macworknow, --features headless)
#   - secrets as FILES (never argv): $ADMIN_PW_FILE (the account the walker creates), $WIFI_JSON
#     ({"ssid","password"}); the license link from $LICENSE_CMD (prints the path of a .link file)
#
# Usage: RESET_CONFIRM=erase-<box> [UNTIL=<step>] reset-mac.sh [--from erase|activate|sa|desktop|wifi|license|pkg]
# The erase is irreversible: it runs only with RESET_CONFIRM=erase-$BOX.
# A NEW Mac out of the box (on Hello or Language, never set up): no erase, no activation. Give the Mac a
# profile (names and paths, no secret) and start at sa, for example:
#   PROFILE=scripts/mes-reset/boldos-test1.env scripts/mes-reset/reset-mac.sh --from sa
set -euo pipefail

# PROFILE: a file of KEY=value lines for one Mac, read before the defaults below. No secret in it.
if [ -n "${PROFILE:-}" ]; then [ -f "$PROFILE" ] || { echo "no profile $PROFILE" >&2; exit 2; }; set -a; . "$PROFILE"; set +a; fi
# NO_ERASE=1 in a profile: a Mac that holds another system too. Only Setup Assistant and what follows it can run.
NO_ERASE=${NO_ERASE:-0}
BOX=${BOX:-mes-m6}
J=${J:-127.0.0.1:8611}
OCR=${OCR:-$HOME/.cache/ocr}
JKSSH=${JKSSH:-jetkvm-test}
RV_BIN=${RV_BIN:-$HOME/git/macworknow/rigvalet/src-tauri/target/debug}
RV_DATA=${RV_DATA:-$HOME/.rigvalet-jk}
ADMIN_PW_FILE=${ADMIN_PW_FILE:-$HOME/git/brain/.state/secrets/mes-m6-admin-password}
WIFI_JSON=${WIFI_JSON:-$HOME/git/brain/.state/secrets/wifi.json}
ACCOUNT=${ACCOUNT:-mestest}
FULL_NAME=${FULL_NAME:-Mes Test}
USBNET_IP=${USBNET_IP:-192.168.1.250}   # a free LAN address; jkusbnet refuses one that answers ARP
CC=${CC:-127.0.0.1:8612}               # jkconsumer (volume keys) through an ssh tunnel to the JetKVM
TARGET_OS=${TARGET_OS:-27}              # the walker's map: a major version picks macos-<major> (was 27.0 for a 27.2.1 Mac)
# SHELL_PHASE=1: the walker goes on to its shell phase (Remote Login, power, settings) over jkusbnet:
# jk-net.sh brings the network up after Setup Assistant, the Mac is at $USBNET_IP, up.sh is served
# on $HELPER_IP (this Mac's LAN address). BOLDOS=1 (needs SHELL_PHASE=1): the walker then installs
# BoldOS from $BOLDOS_FEED (default: the walker's own, https://boldos.co/releases/feed.json), the
# approval passphrase from the file $BOLDOS_PASS_FILE (never argv).
SHELL_PHASE=${SHELL_PHASE:-0}
HELPER_IP=${HELPER_IP:-$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1)}
BOLDOS=${BOLDOS:-0}
BOLDOS_FEED=${BOLDOS_FEED:-}
BOLDOS_PASS_FILE=${BOLDOS_PASS_FILE:-$HOME/git/brain/.state/secrets/boldos-m6-approval-passphrase}
JK_NET=${JK_NET:-$(cd "$(dirname "$0")" && pwd)/jk-net.sh}
LICENSE_CMD=${LICENSE_CMD:-"node $HOME/git/mes/scripts/mes-license.mjs reissue --box $BOX"}
TMP=$(mktemp -d "${TMPDIR:-/tmp}/reset-mac.XXXXXX"); chmod 700 "$TMP"
SERVED=
cleanup() { rm -rf "$TMP"; [ -n "$SERVED" ] || return 0; "$RV_BIN/rigvalet_headless" engine stop >/dev/null 2>&1 || true; pkill -f "^$RV_BIN/rigvalet_headless serve --no-boot" || true; }
trap cleanup EXIT     # frames can show the license code and the pairing QR: never kept

FROM=erase; CHECK=
case "${1:-}" in --from) FROM=$2 ;; --check) CHECK=1 ;; "") ;; *) echo "usage: reset-mac.sh [--from STEP | --check]"; exit 2 ;; esac
say() { printf '%s  %s\n' "$(date +%H:%M:%S)" "$*"; }
die() { say "STOP: $*"; exit 1; }
if [ "$NO_ERASE" != 0 ]; then
  [ -z "${RESET_CONFIRM:-}" ] || die "$BOX: this profile never erases, and RESET_CONFIRM is set"
  case "$FROM" in sa|desktop|wifi) ;; *) [ -n "$CHECK" ] || die "$BOX: this profile never erases: use --from sa (not $FROM)" ;; esac
fi

# ---- eyes and hands ----------------------------------------------------------------------------
# A sleeping display (no_signal): Escape did not wake it; two Caps Lock taps (net zero) did (2026-12-06).
# From FULL sleep keys do nothing (Caps Lock LED stays dark). dwc3 "failed to send remote wakeup" prints
# only when the bus WAS suspended (5.10 source). The stock app's wakeHost writes /dev/hidg3, which
# jkconsumer holds: jkconsumer sets wakeup_on_write=1 there since 2026-12-07 (before, wakeHost could not
# wake). The app also rebinds the gadget on a suspended bus, which may clear the host's wakeup enable.
# PROVEN 2026-12-07 after that fix: from full sleep (link_state Suspend, no Caps echo) wakeHost woke the Mac
# in 2 s to a full wake, though dwc3 still printed "failed to send remote wakeup" (the message is not
# reliable). The wifi step's no-sleep pmset stays as the first line of defence. Volume Down, then Caps Lock.
capswake() { cc_tunnel 2>/dev/null && curl -sf -m10 -XPOST "http://$CC/press?key=voldown&n=1" >/dev/null && sleep 6 && return 0
             local i; for i in 1 2; do rpc keyboardReport '{"modifier":0,"keys":[57]}' >/dev/null; sleep 0.1
             rpc keyboardReport '{"modifier":0,"keys":[]}' >/dev/null; sleep 0.4; done; sleep 4; }
frame() { curl -sf -m40 -o "$TMP/f.png" "http://$J/frame.png?fresh=1" || { capswake; curl -sf -m40 -o "$TMP/f.png" "http://$J/frame.png?fresh=1"; } || return 1
          "$OCR" "$TMP/f.png" 2>/dev/null > "$TMP/f.txt"; }
has()   { grep -qiF -- "$1" "$TMP/f.txt"; }
# wait_for TEXT [SECONDS]: a fresh frame shows TEXT
wait_for() { local t=0 max=${2:-60}; until frame && has "$1"; do t=$((t+3)); [ $t -ge "$max" ] && die "no \"$1\" on screen after ${max}s"; sleep 3; done; say "seen: $1"; }
front()  { awk '$2 < 40 && $1 < 260 {print}' "$TMP/f.txt" | grep -qi -- "$1"; }
key()    { curl -sf -m10 -XPOST "http://$J/key?k=$(printf %s "$1" | sed 's/+/%2B/g')" >/dev/null; sleep 0.3; }
# Typing goes to jkconsumer /type: the key timing is kept on the JetKVM, so a late all-up cannot
# hold a key into macOS key repeat ('tail' -> 'taillllll' through jkvmd /type, 2026-12-17). An
# unreachable jkconsumer (curl exit 7: nothing sent) falls back to jkvmd; any other failure stops.
cc_type(){ local rc; curl -sf -m60 -XPOST --data-binary @- "http://$CC/type" >/dev/null; rc=$?; [ $rc = 0 ] && return 0; [ $rc = 7 ] && return 7; die "jkconsumer /type failed (curl $rc)"; }
typetxt(){ cc_tunnel >/dev/null 2>&1; printf %s "$1" | cc_type || printf %s "$1" | curl -sf -m60 -XPOST --data-binary @- "http://$J/type" >/dev/null; }
typefile(){ cc_tunnel >/dev/null 2>&1; tr -d '\n' < "$1" | cc_type || tr -d '\n' < "$1" | curl -sf -m60 -XPOST --data-binary @- "http://$J/type" >/dev/null; }   # never logged
# click_on TEXT: click the centre of the LOWEST line that reads exactly TEXT (buttons sit low)
click_on() {
  frame || die "no frame"
  local xy; xy=$(awk -v t="$1" '{x=$1;y=$2;w=$3;h=$4;$1=$2=$3=$4="";s=substr($0,5)} tolower(s)==tolower(t) && y>=by {by=y; c=int(x+w/2)" "int(y+h/2)} END{print c}' "$TMP/f.txt")
  if [ -z "$xy" ]; then   # the pointer drawn over a label hides it from OCR: move it away, read again
    rpc absMouseReport '{"x":200,"y":32000,"buttons":0}' >/dev/null || true; sleep 1; frame || die "no frame"
    xy=$(awk -v t="$1" '{x=$1;y=$2;w=$3;h=$4;$1=$2=$3=$4="";s=substr($0,5)} tolower(s)==tolower(t) && y>=by {by=y; c=int(x+w/2)" "int(y+h/2)} END{print c}' "$TMP/f.txt")
  fi
  [ -n "$xy" ] || die "no \"$1\" to click"
  curl -sf -m15 -XPOST "http://$J/click?x=${xy% *}&y=${xy#* }" >/dev/null; say "clicked: $1"; sleep 1.5
}
# link_steady: jkvmd is connected and gives a fresh frame, 4 times in a row over 15 s; at most 5 min.
link_steady() { local good=0 end=$(( $(date +%s) + 300 ))
  while [ "$(date +%s)" -lt "$end" ]; do
    if curl -sf -m5 "http://$J/state" | grep -q '"connected":true' && frame; then good=$((good+1)); [ $good -ge 4 ] && return 0; else good=0; fi
    sleep 5; done; return 1; }
# quit_keyboard_setup: its Quit is grey until the window is active: a click on the window's empty middle first.
quit_keyboard_setup() { local i xy; for i in 1 2 3; do frame || return 0; has "Keyboard Setup Assistant" || return 0
    curl -sf -m15 -XPOST "http://$J/click?x=960&y=690" >/dev/null || true; sleep 1; frame || return 0
    xy=$(awk '$5=="Quit" && NF==5 {print int($1+$3/2)" "int($2+$4/2)}' "$TMP/f.txt" | head -1)
    [ -n "$xy" ] && { curl -sf -m15 -XPOST "http://$J/click?x=${xy% *}&y=${xy#* }" >/dev/null || true; }; sleep 3; done; say "the Keyboard Setup Assistant window may still be open"; }
# secret FILE PHRASE APP: type FILE only while PHRASE is on a fresh frame and APP owns the menu bar
secret() { frame || die "no frame"; has "$2" || die "secret refused: no \"$2\""; front "$3" || die "secret refused: $3 not frontmost"; typefile "$1"; key Return; }
# unlock: the lock screen (display slept) has no app menu at the top left. Click the account, then
# type the password only while "Enter Password" is on a fresh frame (the first click can miss).
unlock() { frame || die "no frame"; awk '$2 < 40 && $1 < 400' "$TMP/f.txt" | grep -q . && return 0
  local i; for i in 1 2 3 4; do curl -sf -m15 -XPOST "http://$J/click?x=960&y=942" >/dev/null; sleep 2; frame || continue
    if has "Enter Password"; then typefile "$ADMIN_PW_FILE"; key Return; sleep 6; frame
      awk '$2 < 40 && $1 < 400' "$TMP/f.txt" | grep -q . && { say "unlocked"; return 0; }; die "password typed, still locked"; fi; done
  die "lock screen: no Enter Password field after 4 clicks"; }
terminal() { key cmd+space; sleep 1.5; typetxt Terminal; sleep 2.5; key Return; wait_for "$ACCOUNT@" 20; }
run_in_terminal() { frame; front Terminal || die "Terminal not frontmost"; typetxt "$1"; key Return; }
rpc() { local body=${2:-'{}'}; curl -sf -m20 -XPOST "http://$J/rpc?method=$1" -d "$body"; }
usbnet() { # up|down
  if [ "$1" = up ]; then
    rpc setUsbDevices '{"devices":{"absolute_mouse":true,"relative_mouse":false,"keyboard":true,"mass_storage":true,"serial_console":false,"audio":false}}' >/dev/null; sleep 4
    ssh "$JKSSH" "cd /tmp && (setsid /userdata/mes/bin/jkusbnet up -client $USBNET_IP > /tmp/jkusbnet.log 2>&1 &); sleep 15; cat /tmp/jkusbnet.log" | grep -q 'REQUEST -> ACK' || die "jkusbnet: the Mac took no lease"
    say "usb network up ($USBNET_IP, proxy ARP)"
  else
    ssh "$JKSSH" 'pkill -TERM jkusbnet; sleep 4' || true
    rpc setUsbDevices '{"devices":{"absolute_mouse":true,"relative_mouse":false,"keyboard":true,"mass_storage":true,"serial_console":true,"audio":true}}' >/dev/null
    say "usb network down, USB devices restored"
  fi
}
ORDER=(erase activate sa desktop wifi license pkg)
idx() { local i; for i in "${!ORDER[@]}"; do [ "${ORDER[$i]}" = "$1" ] && { echo "$i"; return; }; done; die "no step $1"; }
FROM_I=$(idx "$FROM")
UNTIL_I=$(idx "${UNTIL:-pkg}")   # UNTIL=wifi: a clean Mac with Wi-Fi and no Mes (a BoldOS test box)
step() { local i; i=$(idx "$1"); [ "$i" -ge "$FROM_I" ] && [ "$i" -le "$UNTIL_I" ]; }
# VoiceOver off. Its caption panel ("You are currently on ...") is the tell, not the word "VoiceOver".
# jkvmd's /key?k=cmd+f5 did not reach the Mac on 2026-12-06; the raw report (GUI + F5 0x3E) did.
vo_off() { local i; for i in 1 2; do frame || return 0; has "You are currently" || has "has keyboard focus" || return 0
  rpc keyboardReport '{"modifier":8,"keys":[]}' >/dev/null; rpc keyboardReport '{"modifier":8,"keys":[62]}' >/dev/null; sleep 0.15
  rpc keyboardReport '{"modifier":0,"keys":[]}' >/dev/null; sleep 4; done; frame && has "You are currently" && say "VoiceOver still on"; return 0; }
# ---- mute: consumer-page Volume Down through jkconsumer (the JetKVM keyboard's volume keys do
# nothing on macOS). Setup Assistant and VoiceOver must not speak in the room. --------------------
cc_tunnel() { curl -sf -m3 "http://$CC/state" >/dev/null 2>&1 && return 0
  pkill -f "L ${CC##*:}:127.0.0.1:8612" 2>/dev/null; sleep 0.5   # a forward left from before a JetKVM reboot holds the port
  ssh -o ExitOnForwardFailure=yes -o ConnectTimeout=8 -o ServerAliveInterval=5 -o ServerAliveCountMax=2 -fN -L "${CC##*:}:127.0.0.1:8612" "$JKSSH" 2>/dev/null; sleep 1
  curl -sf -m3 "http://$CC/state" >/dev/null 2>&1; }
mute() { local t=0; until cc_tunnel && curl -sf -m15 -XPOST "http://$CC/press?key=voldown&n=16&gap_ms=300" >/dev/null; do
           t=$((t+5)); [ $t -ge 120 ] && die "mute failed: jkconsumer at $CC (JetKVM /userdata/mes/jkconsumer.log)"; sleep 5; done
         say "muted (16 consumer Volume Down)"; }

curl -sf -m5 "http://$J/state" | grep -q '"connected":true' || die "jkvmd at $J is not connected to the JetKVM"
if [ -n "$CHECK" ]; then   # read-only: one fresh frame, what it shows, nothing typed or clicked
  frame || die "no fresh frame"
  say "frame ok: $(wc -l < "$TMP/f.txt") OCR lines; menu bar: $(awk '$2 < 40 && $1 < 400 {$1=$2=$3=$4=""; print}' "$TMP/f.txt" | tr -s ' ' | head -1)"
  ssh -o ConnectTimeout=5 "$JKSSH" 'test -x /userdata/mes/bin/jkusbnet && echo jkusbnet installed; cat /sys/class/udc/*/state' | while read -r l; do say "jetkvm: $l"; done
  cc_tunnel && say "jkconsumer: $(curl -sf -m3 "http://$CC/state")" || say "MISSING: jkconsumer at $CC (boot hook S06jkconsumer?)"
  for f in "$RV_BIN/rigvalet_headless" "$RV_BIN/rigvalet_jk_engine" "$ADMIN_PW_FILE" "$WIFI_JSON" "$OCR"; do [ -e "$f" ] && say "have: $f" || say "MISSING: $f"; done
  exit 0
fi

# ---- 1 erase (Erase Assistant; the admin sheet; two confirmations) ------------------------------
if step erase; then
  [ "$NO_ERASE" = 0 ] || die "$BOX: this profile never erases"
  [ "${RESET_CONFIRM:-}" = "erase-$BOX" ] || die "the erase needs RESET_CONFIRM=erase-$BOX"
  unlock
  # A Mes box shows Pair Phone as a FLOATING window at screen centre: it hides Erase Assistant's
  # credentials sheet, which opens there too (2026-12-06: the first scripted run stopped on it).
  frame; has "Scan with the phone" && click_on "Close"
  # RigValet's Setup Complete window floats at screen centre too (2026-12-18: the erase stopped on it).
  frame; has "This Mac is set up and ready" && click_on "Done"
  terminal
  run_in_terminal "open -a 'Erase Assistant'"
  wait_for "Administrator credentials" 30
  secret "$ADMIN_PW_FILE" "Administrator credentials" "Erase"
  wait_for "Erase All Content" 30; click_on "Continue"
  wait_for "You are about to erase" 20; click_on "Erase All Content & Settings"
  say "erasing (the JetKVM is bus-powered from the Mac: it may reboot once)"
fi

# ---- 2 activate (internet over the USB cable; no Wi-Fi password in Recovery) --------------------
if step activate; then
  wait_for "Activate Mac" 1200
  mute                     # the erase reset the volume; the JetKVM rebooted with the Mac (new tunnel)
  usbnet up
  up0=$(ssh -o ConnectTimeout=8 "$JKSSH" 'cut -d. -f1 /proc/uptime' 2>/dev/null || echo 0)
  wait_for "Your Mac is activated" 180
  ssh "$JKSSH" 'pkill -TERM jkusbnet' || true   # Setup Assistant is walked OFFLINE
  # The Mac RESTARTS into Setup Assistant after activation (2026-12-06, ~2 min later), which resets
  # its volume and reboots the bus-powered JetKVM: wait for that reboot, then mute on the new boot.
  t=0; while [ $t -lt 300 ]; do sleep 10; t=$((t+10))
    up=$(ssh -o ConnectTimeout=5 "$JKSSH" 'cut -d. -f1 /proc/uptime' 2>/dev/null || echo "")
    [ -n "$up" ] && [ "$up" -lt "$up0" ] && { say "the Mac restarted after activation (JetKVM up ${up}s)"; break; }; done
  [ $t -ge 300 ] && say "no restart seen after activation in 300s"
  mute
fi

# Two systems on one Mac (OTHER_SSH in the profile: the ssh alias of the other one): nothing may go into the
# other one. Its own host key over ssh is the proof, so a missing key stops too; another host key is this one's.
other_silent() { [ -n "${OTHER_SSH:-}" ] || return 0; local e k a
  k=$(ssh -G "$OTHER_SSH" 2>/dev/null | awk '$1=="userknownhostsfile"{print $2}'); a=$(ssh -G "$OTHER_SSH" 2>/dev/null | awk '$1=="hostkeyalias"{x=$2} $1=="hostname"{h=$2} END{print x?x:h}')
  ssh-keygen -F "$a" -f "${k/#\~/$HOME}" >/dev/null 2>&1 || die "$BOX: no host key is kept for the other system ($OTHER_SSH), so nothing can prove that it is off"
  e=$(ssh -o BatchMode=yes -o ConnectTimeout=6 -o StrictHostKeyChecking=yes "$OTHER_SSH" true 2>&1 </dev/null) && die "$BOX: the other system ($OTHER_SSH) is running and answers ssh"
  case "$e" in *"Permission denied"*) die "$BOX: the other system ($OTHER_SSH) is running (it refused the login)" ;; esac; return 0; }
# not_the_other STEP: then the picture. Setup Assistant has no menus at the top left and no big clock; from `shell` on a desktop is right.
not_the_other() { [ -n "${OTHER_SSH:-}" ] || return 0; local i
  other_silent
  local by_hand="Look which system it is; log in to the new one by hand, then resume with WALK_FROM=shell"
  for i in 1 2 3 4 5; do frame && [ -s "$TMP/f.txt" ] && break; [ $i = 5 ] && die "$BOX: no text on the screen, so no proof of which system is up"; sleep 3; done
  has "Enter Password" && die "$BOX: a lock screen is up. $by_hand"
  awk '$4 > 60 && $5 ~ /^[0-9][0-9]?:[0-9][0-9]$/ {f=1} END {exit !f}' "$TMP/f.txt" && die "$BOX: a lock screen is up (its clock). $by_hand"
  [ "$1" = shell ] || ! awk '$2 < 40 && $1 < 400 {f=1} END {exit !f}' "$TMP/f.txt" || die "$BOX: a desktop is up, not Setup Assistant. If it is the new system's: touch $RV_DATA/sa-played, then WALK_FROM=shell"
  return 0; }

# ---- 3 Setup Assistant (RigValet's walker, picture gate; 27.0's Wi-Fi re-ask walked here) -------
if step sa; then
  [ -x "$RV_BIN/rigvalet_headless" ] && [ -x "$RV_BIN/rigvalet_jk_engine" ] || die "no RigValet programs in $RV_BIN"
  if [ -n "${OTHER_SSH:-}" ] && [ "${WALK_FROM:-sa}" != sa ]; then
    [ -f "$RV_DATA/sa-played" ] || die "$BOX: WALK_FROM=$WALK_FROM, but Setup Assistant was not played with this profile. If the new system's desktop is up: touch $RV_DATA/sa-played"
  fi
  not_the_other "${WALK_FROM:-sa}"
  mute                     # again before the first spoken page (the walker's bring-up mutes too)
  export RIGVALET_DOOR=jetkvm RIGVALET_JK=$J RIGVALET_JK_CC=$CC RIGVALET_DATA_DIR=$RV_DATA RIGVALET_ENGINE=$RV_BIN/rigvalet_jk_engine
  [ "$SHELL_PHASE" = 1 ] && export RIGVALET_JK_NET=$JK_NET J JKSSH USBNET_IP
  B=$RV_BIN/rigvalet_headless; mkdir -p "$RV_DATA"; chmod 700 "$RV_DATA"
  SERVED=1
  (nohup "$B" serve --no-boot > "$RV_DATA/serve.log" 2>&1 &); sleep 3
  tr -d '\n' < "$ADMIN_PW_FILE" | "$B" target config --user "$ACCOUNT" --full-name "$FULL_NAME" --region "United States" --password-stdin >/dev/null
  # SETUP_FILE: a TOML/JSON file with a [setup] table (computer_name, language, ...): the new Mac's
  # settings, applied as root in the shell phase (step shell.setup). Needs SHELL_PHASE=1.
  [ -n "${SETUP_FILE:-}" ] && { "$B" target config --file "$SETUP_FILE" >/dev/null || die "target config --file $SETUP_FILE"; }
  if [ "$SHELL_PHASE" = 1 ]; then
    [ -n "$HELPER_IP" ] || die "SHELL_PHASE=1: no LAN address for this Mac (HELPER_IP)"
    "$B" target config --ip "$USBNET_IP" --gw "$HELPER_IP" >/dev/null
    if [ "$BOLDOS" = 1 ]; then
      tr -d '\n' < "$BOLDOS_PASS_FILE" | "$B" target config --boldos on ${BOLDOS_FEED:+--boldos-feed "$BOLDOS_FEED"} --boldos-passphrase-stdin >/dev/null
    else "$B" target config --boldos off >/dev/null; fi
  fi
  "$B" engine start --profile km --no-net >/dev/null; sleep 3
  ok_line='\[ok\] sa.play'; [ "$SHELL_PHASE" = 1 ] && ok_line='"outcome":"done"'
  WALK_FROM=${WALK_FROM:-sa}   # shell: Setup Assistant is done, the Mac is at its desktop
  for lap in 1 2 3 4 5 6; do
    [ $lap = 1 ] || not_the_other "$WALK_FROM"
    # From Hello/Language the picture names no page: play, don't locate. LOCATE=1: resume a Mac that is
    # already past them (the Hello keys must not go to a later page).
    loc=--locate; { [ $lap = 1 ] && [ "${LOCATE:-0}" != 1 ]; } || [ "$WALK_FROM" = shell ] && loc=
    "$B" cycle run --from "$WALK_FROM" --to shell $loc --target-os "$TARGET_OS" --target-hw apple_silicon --no-ethernet-confirmed --follow > "$RV_DATA/reset-sa-$lap.log" 2>&1 || true
    grep -q "$ok_line" "$RV_DATA/reset-sa-$lap.log" && { say "walker: Setup Assistant played to Welcome${SHELL_PHASE/1/, shell phase done}"; break; }
    ! grep -q '\[ok\] sa.play' "$RV_DATA/reset-sa-$lap.log" || touch "$RV_DATA/sa-played"
    # SA is done but the shell phase failed: a new lap from sa would locate nothing, so go on at the desktop.
    # Seen 2026-12-23: the JetKVM was unreachable for 107 s just after its USB network came up, and the
    # walker's typing was lost. Wait until the link has been good for 15 s, close the Keyboard Setup
    # Assistant window about the JetKVM, and try the shell phase again: 2 more times.
    if [ "$SHELL_PHASE" = 1 ] && { [ "$WALK_FROM" = shell ] || grep -q '\[ok\] sa.play' "$RV_DATA/reset-sa-$lap.log"; }; then
      WALK_FROM=shell; shell_tries=$((${shell_tries:-0}+1))
      [ $shell_tries -le 2 ] || die "walker: Setup Assistant done, the shell phase failed 3 times ($RV_DATA/reset-sa-$lap.log)"
      say "walker: the shell phase failed; waiting for the JetKVM, then try $((shell_tries+1)) of 3"
      link_steady || die "the JetKVM did not come back in 5 min"
      not_the_other shell
      quit_keyboard_setup
      continue
    fi
    frame
    if has "Select Your Wi-Fi Network"; then        # 27.0 asks again after Create a Mac Account
      click_on "Other Network Options"; wait_for "How Do You Connect" 20
      click_on "My computer does not connect to the internet"; click_on "Continue"
      wait_for "connected to the Internet" 20; click_on "Continue"
    fi
    sleep 6
  done
  walked=0; grep -q "$ok_line" "$RV_DATA/reset-sa-$lap.log" 2>/dev/null && walked=1
  "$B" engine stop >/dev/null || true; pkill -f "rigvalet_headless serve --no-boot" || true
  [ "$walked" = 1 ] || die "walker: not finished after 6 laps ($RV_DATA/reset-sa-*.log); resume with LOCATE=1 --from sa"
fi

# ---- 4 desktop ---------------------------------------------------------------------------------
# With SHELL_PHASE=1 the walker has been here: its shell phase left Setup Assistant, turned VoiceOver
# off and quit Terminal.
if step desktop && [ "$SHELL_PHASE" != 1 ]; then
  key Escape; vo_off
  wait_for "Get Started" 60; click_on "Get Started"
  wait_for "Finder" 60
  frame; if has "Keyboard Setup Assistant"; then curl -sf -XPOST "http://$J/click?x=960&y=300" >/dev/null; sleep 1; click_on "Quit"; fi
fi

# ---- 5 Wi-Fi ------------------------------------------------------------------------------------
# SHELL_PHASE=1: over ssh. jkusbnet is good for a setup, not for a home: its link did not come back
# after a reboot of the Mac (2026-12-18), so without this step the Mac is lost at its first restart.
# The sudo password, the SSID and the Wi-Fi password go on ssh's stdin, never in our argv or the log.
# The marker line: a sudo that asks for nothing leaves its password line unread, and without the marker
# that line would be taken for the SSID.
# No pmset here: the walker's up.sh set it, and BoldOS's power module owns it after that.
tssh() { local a=$1; shift; ssh -i "$RV_DATA/id_ed25519" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=10 \
           -o HostKeyAlias="$BOX" -o UserKnownHostsFile="$RV_DATA/known_hosts" -o StrictHostKeyChecking=accept-new "$ACCOUNT@$a" "$@"; }
if step wifi && [ "$SHELL_PHASE" = 1 ]; then
  other_silent             # else accept-new below could keep the other system's host key under this name
  tssh "$USBNET_IP" true || die "no ssh to $ACCOUNT@$USBNET_IP"
  out=$({ tr -d '\n' < "$ADMIN_PW_FILE"; printf '\nwifi-follows-7f3c\n'
          node -e 'const j=JSON.parse(require("fs").readFileSync(process.argv[1]));process.stdout.write(j.ssid+"\n"+j.password+"\n")' "$WIFI_JSON"
        } | tssh "$USBNET_IP" 'sudo -k -S -p "" /bin/sh -c '"'"'
          while IFS= read -r l; do [ "$l" = wifi-follows-7f3c ] && break; done
          IFS= read -r S; IFS= read -r P
          W=$(networksetup -listallhardwareports | awk "/Wi-Fi/{getline; print \$2}")
          networksetup -setairportpower "$W" on
          i=0; while [ $i -lt 4 ]; do i=$((i+1))
            networksetup -setairportnetwork "$W" "$S" "$P" 2>&1 | sed "s/^/join: /" | cut -c1-80
            t=0; while [ $t -lt 15 ]; do A=$(ipconfig getifaddr "$W") && break; sleep 1; t=$((t+1)); done
            [ -n "$A" ] && break; done
          echo "WIFI=$A"'"'"'') || die "the Wi-Fi step failed over ssh"
  WIFI_IP=$(printf '%s\n' "$out" | sed -n 's/^WIFI=//p' | tail -1)
  [ -n "$WIFI_IP" ] || die "the Mac did not join Wi-Fi: $(printf '%s' "$out" | tail -2 | tr '\n' ' ')"
  # Far side, and over Wi-Fi only: the USB network goes down first (both links are on the same subnet).
  "$JK_NET" down
  t=0; until tssh "$WIFI_IP" true 2>/dev/null; do t=$((t+3)); [ $t -ge 60 ] && die "joined Wi-Fi ($WIFI_IP), but no ssh there after 60s"; sleep 3; done
  say "Wi-Fi: ssh answers at $WIFI_IP ($(tssh "$WIFI_IP" 'scutil --get LocalHostName').local), USB network down"
elif step wifi; then   # typed in the Mac's Terminal; the password only at the hidden prompt
  terminal
  # Never full sleep. In full sleep the Mac ignores every JetKVM input (dwc3 "failed to send remote
  # wakeup"; keys, wakeHost and jkconsumer all failed 2026-12-07) and only the power button woke it.
  # The erase resets pmset; with sleep off a key wakes the dark display in ~2 s (measured 2026-12-07).
  run_in_terminal "clear; sudo pmset -a sleep 0 displaysleep 10 womp 1 autorestart 1; sudo pmset -a disablesleep 1; echo PMSET=\$?"
  sleep 2; secret "$ADMIN_PW_FILE" "Password:" "Terminal"
  wait_for "PMSET=0" 30
  node -e 'const j=JSON.parse(require("fs").readFileSync(process.argv[1]));require("fs").writeFileSync(process.argv[2],j.password,{mode:0o600})' "$WIFI_JSON" "$TMP/wifi.pw"
  SSID=$(node -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1])).ssid)' "$WIFI_JSON")
  run_in_terminal "clear; W=\$(networksetup -listallhardwareports | awk '/Wi-Fi/{getline; print \$2}'); read -rs 'P?Wi-Fi password: '; echo; networksetup -setairportnetwork \$W '$SSID' \"\$P\"; unset P; sleep 8; echo WIFI=\$(ipconfig getifaddr \$W)"
  sleep 2; secret "$TMP/wifi.pw" "Wi-Fi password:" "Terminal"; rm -f "$TMP/wifi.pw"
  wait_for "WIFI=1" 60
fi

# ---- 6 license link (Safari; the link is typed from its file, never printed) ---------------------
if step license; then
  LINK=$($LICENSE_CMD 2>&1 | grep -o '/[^ ]*\.link' | tail -1); [ -f "$LINK" ] || die "no license link file"
  key cmd+space; sleep 1.5; typetxt Safari; sleep 2; key Return; sleep 5
  frame; front Safari || die "Safari not frontmost"
  key cmd+l; typefile "$LINK"; key Return
  sleep 8; frame; has "allow downloads" && click_on "Allow"
  wait_for "Mes Hub is downloading" 60
fi

# ---- 7 pkg ---------------------------------------------------------------------------------------
if step pkg; then
  terminal
  run_in_terminal "clear; sleep 20; open ~/Downloads/Mes-Hub-*.pkg"
  for i in 1 2 3 4 5 6 7; do sleep 3; frame; has "Install Mes Hub" && break   # Terminal's Downloads prompt can take ~10 s
    if has "access" && has "Downloads folder"; then click_on "Allow"; break; fi; done
  wait_for "Install Mes Hub" 90; click_on "Continue"
  wait_for "Select a Destination" 20; click_on "Continue"
  wait_for "Standard Install" 20; click_on "Install"
  wait_for "is trying to install" 20; secret "$ADMIN_PW_FILE" "is trying to install" "Installer"
  wait_for "completed successfully" 300; key Return   # Close is the default button; OCR missed its label
  sleep 2; frame; has "Move to Trash" && click_on "Move to Trash"
  sleep 2; curl -sf -XPOST "http://$J/click?x=450&y=300" >/dev/null; sleep 1
  run_in_terminal "clear; /usr/local/bin/mes status 2>&1 | head -8"
  wait_for "running (as $ACCOUNT" 60
  usbnet down
  say "done: $BOX is a Mes box (hub running); pair the phone from the Pair Phone window"
fi
