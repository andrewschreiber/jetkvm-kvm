#!/bin/bash
# jk-net.sh: the network lever of RigValet's JetKVM door (RIGVALET_JK_NET).
#
#   jk-net.sh up|relink   the Mac gets a LAN address over the JetKVM's USB cable (jkusbnet: NCM +
#                         DHCP + proxy ARP, internet through the LAN router once ssh answers); idempotent
#   jk-net.sh down        jkusbnet stopped, the JetKVM's USB devices restored
#   jk-net.sh status      exit 0 when jkusbnet runs and the Mac answers ping at $USBNET_IP
#
# RigValet's shell phase calls `up` after Setup Assistant (walked offline: the network stays down
# during the walk), then reaches the Mac at target.json `ip` = $USBNET_IP and serves up.sh on
# target.json `gw` = this host's LAN address. Same jkusbnet sequence as reset-mac.sh `usbnet`.
# INTERNET WAITS FOR SSH. A new Mac at its desktop downloads at once (11.7 MB/s measured, 2026-12-23):
# the JetKVM's one core drowns in USB interrupts, its video and RPC drop, and typed keys are lost or
# stick (a Return repeated 30 times), so the shell phase failed 3 of 3. `up` therefore starts with the
# LAN only: two blackhole routes on the JetKVM, more specific than its default route, less than the
# LAN's. They go once port 22 answers (after that only a key of up.sh's tidy), on `down`, or after 15 to 25 minutes;
# a reboot of the JetKVM clears them too.
# USB internet saturates the JetKVM's CPU near 50 Mbit/s: good for a shell and a BoldOS install,
# not for macOS downloads.
set -uo pipefail
# pidof/killall match the process name: pkill -f matches the ssh shell whose command line names jkusbnet and kills it; busybox pgrep -x does not match it at all.

J=${J:-127.0.0.1:8611}
JKSSH=${JKSSH:-jetkvm-test}
USBNET_IP=${USBNET_IP:-192.168.1.250}
LEASE_WAIT=${LEASE_WAIT:-45}

say() { printf 'jk-net: %s\n' "$*"; }
rpc() { curl -sf -m20 -XPOST "http://$J/rpc?method=$1" -d "${2:-{\}}"; }
running() { ssh -o ConnectTimeout=8 "$JKSSH" 'pidof jkusbnet >/dev/null'; }
# The Mac answers: a TCP knock on port 22 that connects or is refused (a reset). Not ping: from
# implair /sbin/ping gets no reply from LAN hosts (not even the JetKVM) while TCP works (2026-12-18).
answers() { local e; e=$(nc -vz -G3 "$USBNET_IP" 22 2>&1) && return 0; case "$e" in *"Connection refused"*) return 0 ;; esac; return 1; }

# The watcher's pid: an older one must not end a later hold.
UNWATCH='[ -f /tmp/jk-hold.pid ] && kill "$(cat /tmp/jk-hold.pid)" 2>/dev/null; rm -f /tmp/jk-hold.pid'
LAN_ONLY='for r in 0.0.0.0/1 128.0.0.0/1; do ip route replace blackhole $r; done'
ONLINE='for r in 0.0.0.0/1 128.0.0.0/1; do ip route del blackhole $r 2>/dev/null; done; true'
# The JetKVM itself watches for ssh, so nothing is left behind when this host goes away.
HOLD="$UNWATCH; $LAN_ONLY; (setsid sh -c 'echo \$\$ > /tmp/jk-hold.pid; t=0; while [ \$t -lt 900 ]; do nc -w 2 $USBNET_IP 22 </dev/null 2>/dev/null | grep -q SSH && break; sleep 3; t=\$((t+3)); done; $ONLINE' >/dev/null 2>&1 &);"

case "${1:-}" in
  up|relink)
    # Up, but no ssh yet: the typed part is tried again, so the hold starts anew.
    if running && answers; then
      nc -z -G3 "$USBNET_IP" 22 2>/dev/null || ssh -o ConnectTimeout=8 "$JKSSH" "$HOLD true" || true
      say "up already ($USBNET_IP answers)"; exit 0
    fi
    # NCM needs endpoints: audio, serial and the relative mouse off, or the gadget is left unbound.
    rpc setUsbDevices '{"devices":{"absolute_mouse":true,"relative_mouse":false,"keyboard":true,"mass_storage":true,"serial_console":false,"audio":false}}' >/dev/null \
      || { say "jkvmd at $J refused setUsbDevices" >&2; exit 3; }
    sleep 4
    ssh -o ConnectTimeout=8 "$JKSSH" "$HOLD killall -TERM jkusbnet 2>/dev/null; sleep 2; cd /tmp && (setsid /userdata/mes/bin/jkusbnet up -client $USBNET_IP > /tmp/jkusbnet.log 2>&1 &)" \
      || { say "ssh $JKSSH failed" >&2; exit 4; }
    t=0; until answers; do
      t=$((t+3)); if [ $t -ge "$LEASE_WAIT" ]; then
        say "the Mac took no lease or does not answer at $USBNET_IP after ${LEASE_WAIT}s:" >&2
        ssh -o ConnectTimeout=8 "$JKSSH" 'tail -5 /tmp/jkusbnet.log' >&2; exit 5; fi
      sleep 3; done
    say "up: the Mac answers at $USBNET_IP after ${t}s" ;;
  down)
    ssh -o ConnectTimeout=8 "$JKSSH" "$UNWATCH; $ONLINE; killall -TERM jkusbnet; sleep 4" || true
    rpc setUsbDevices '{"devices":{"absolute_mouse":true,"relative_mouse":false,"keyboard":true,"mass_storage":true,"serial_console":true,"audio":true}}' >/dev/null || true
    say "down" ;;
  status)
    if running && answers; then say "up ($USBNET_IP answers)"; exit 0; fi
    say "down"; exit 1 ;;
  *) echo "usage: jk-net.sh up|relink|down|status" >&2; exit 64 ;;
esac
