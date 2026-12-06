#!/bin/sh
# boxlog: a small persistent log on the JetKVM that survives reboot and power loss.
#
# Why (2026-12-06): the test JetKVM dropped off the LAN for ~35 min during an Erase All
# Content and Settings on the attached Mac and came back only after a replug. Nothing
# survived to explain it: /userdata/jetkvm/last.log is overwritten by every boot
# (RkLunch.sh: `jetkvm_app > last.log`), dmesg is RAM only, and the clock starts at
# 2021-01-01 until NTP. This keeps, on /userdata (the SD card):
#   boxlog.log      one line per boot and one heartbeat every 30 s (rotated at 256 KiB, keeps .1)
#   kmsg.log        kernel warnings and USB/ethernet/watchdog/power lines, live (rotated the same)
#   boot/<n>.dmesg  the full dmesg of boot <n>, 30 s after boot (keeps the last 5)
#   boot/<n>.prev-app.log  the PREVIOUS boot's jetkvm_app log, saved before RkLunch overwrites it
# Every line carries boot=<n> and up=<seconds>, so lines before NTP (year 2021) still order.
# The last heartbeat before a gap is the time of death (+/- 30 s); a new boot= line is the return.
#
# Read:   ssh jetkvm-test 'tail -50 /userdata/boxlog/boxlog.log; tail -30 /userdata/boxlog/kmsg.log'
# Start:  /userdata/init.d/S05boxlog (RkLunch.sh runs /userdata/init.d/S??* at boot, before the app)
# Stop:   touch /userdata/boxlog/disable   (takes effect at the next heartbeat and at boot)
# Remove: /userdata/boxlog/boxlog.sh remove   (stops it, deletes the boot hook; then rm -rf /userdata/boxlog)
# Nothing here touches the stock firmware, the app binary, the USB gadget or the watchdog.

D=/userdata/boxlog
LOG=$D/boxlog.log
KLOG=$D/kmsg.log
MAX=262144
BEAT=30
APP_LOG=/userdata/jetkvm/last.log

bootn() { cat "$D/boot.count" 2>/dev/null || echo 0; }
up() { cut -d' ' -f1 /proc/uptime; }
ts() { date -u +%Y-%m-%dT%H:%M:%SZ; }
rot() { [ -f "$1" ] && [ "$(wc -c < "$1")" -gt $MAX ] && mv -f "$1" "$1.1"; }
w() { echo "$(ts) boot=$(bootn) up=$(up) $*" >> "$LOG"; fsync "$LOG" 2>/dev/null; }
rd() { cat "$1" 2>/dev/null | tr -d '\n' || echo '?'; }

case "$1" in
boot)
  # Synchronous part: runs inside RkLunch.sh rcS, before post_chk starts the app. Must be quick.
  mkdir -p "$D/boot"
  [ -f "$D/disable" ] && exit 0
  n=$(( $(bootn) + 1 )); echo $n > "$D/boot.count"; fsync "$D/boot.count" 2>/dev/null
  [ -f "$APP_LOG" ] && cp "$APP_LOG" "$D/boot/$n.prev-app.log"
  for f in "$D"/boot/*; do b=${f##*/}; b=${b%%.*}; [ "$b" -eq "$b" ] 2>/dev/null && [ "$b" -le $((n - 5)) ] && rm -f "$f"; done
  rot "$LOG"
  # The RTC has no battery: if since_epoch is far past 2021 here, the RTC survived, so the power did not drop.
  w "BOOT rtc=$(rd /sys/class/rtc/rtc0/since_epoch) sysclock=$(date +%s) cmdline_fwver=$(sed -n 's/.*androidboot.fwver=\([^ ]*\).*/\1/p' /proc/cmdline)"
  ( setsid "$0" run < /dev/null >> "$D/boxlog.err" 2>&1 & )
  exit 0
  ;;
run)
  echo $$ > /run/boxlog.pid
  # Kernel log follower: /dev/kmsg keeps the priority. Keep level <= 4 (warning) plus the
  # subsystems that matter for "it fell off the LAN". `cat` reads whole records; ash `read` cannot.
  ( cat /dev/kmsg | while IFS= read -r l; do
      [ -f "$D/disable" ] && break
      case "$l" in [0-9]*,*) ;; *) continue ;; esac   # skip " KEY=value" continuation lines
      p=${l%%,*}; p=$((p & 7))
      if [ $p -le 4 ] || echo "$l" | grep -qiE 'link is|eth0|stmmac|usb|udc|dwc3|gadget|vbus|watchdog|oom|volt|thermal|reboot|panic'; then
        echo "$(ts) boot=$(bootn) $l" >> "$KLOG"; fsync "$KLOG" 2>/dev/null
      fi
    done ) &
  sleep 30
  dmesg > "$D/boot/$(bootn).dmesg" 2>&1
  w "DMESG saved boot/$(bootn).dmesg lines=$(wc -l < "$D/boot/$(bootn).dmesg")"
  while [ ! -f "$D/disable" ]; do
    rot "$LOG"; rot "$KLOG"
    la=$(cut -d' ' -f1-3 /proc/loadavg)
    mem=$(awk '/MemAvailable/{print $2}' /proc/meminfo)
    car=$(rd /sys/class/net/eth0/carrier); op=$(rd /sys/class/net/eth0/operstate)
    cc=$(rd /sys/class/net/eth0/carrier_changes)
    ip=$(ip -4 -o addr show eth0 2>/dev/null | awk '{print $4}')
    udc=$(rd /sys/class/udc/ffb00000.usb/state)
    ext=$(cat /sys/class/extcon/extcon0/state 2>/dev/null | grep '=1' | cut -d= -f1 | tr '\n' '+')
    tmp=$(rd /sys/class/thermal/thermal_zone0/temp)
    napp=$(ps w | grep -c '[j]etkvm_app')
    nat=$(ps w | sed -n 's/.*\[native\([^]]*\)\].*/\1/p' | head -1)
    http=$(wget -q -O /dev/null -T 3 http://127.0.0.1/ 2>/dev/null && echo ok || echo fail)
    gw=$(ip route | awk '/^default/{print $3; exit}')
    gwp=$([ -n "$gw" ] && ping -c1 -W1 "$gw" >/dev/null 2>&1 && echo ok || echo fail)
    w "HB load=$(echo $la | tr ' ' /) memavail_kb=$mem eth=$op/carrier=$car/changes=$cc ip=$ip gw=$gw:$gwp udc=$udc usb=$ext temp_mC=$tmp app_procs=$napp native=$nat http=$http"
    sleep $BEAT
  done
  w "STOP disable file present"
  ;;
remove)
  # run is a session leader (setsid), so its pid is the process group of it, the follower and cat.
  rm -f /userdata/init.d/S05boxlog
  [ -f /run/boxlog.pid ] && kill -TERM -"$(cat /run/boxlog.pid)" 2>/dev/null
  rm -f /run/boxlog.pid
  echo "stopped; hook removed. Logs remain in $D (rm -rf $D to delete them)."
  ;;
*)
  echo "usage: $0 boot|run|remove" >&2; exit 1 ;;
esac
