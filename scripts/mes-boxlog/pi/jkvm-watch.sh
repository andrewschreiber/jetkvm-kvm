#!/bin/bash
# jkvm-watch: one line a minute on whether the test JetKVM answers, so an outage window is exact.
# Runs on the Pi (hub-voice) from jkvm-watch.timer, next to jkvmd.service. No login, no session:
# it never takes over the JetKVM web session that jkvmd holds.
#   ping   ICMP echo, 2 s
#   tcp80  TCP connect to :80 (the app's web server), 3 s
#   http   GET / status code (any code = the app answers)
#   arp    the Pi's neighbour state for the address (INCOMPLETE/FAILED = nothing answers ARP on the LAN)
# Log: ~/.local/state/jkvm-watch/watch.log (rotated at 1 MiB, keeps .1).
# Read:   ssh hub-voice 'tail -40 ~/.local/state/jkvm-watch/watch.log'
#         only the changes: grep -v ' state=up ' ~/.local/state/jkvm-watch/watch.log
# Remove: systemctl --user disable --now jkvm-watch.timer
#         rm ~/.config/systemd/user/jkvm-watch.{service,timer} ~/.local/bin/jkvm-watch.sh
#         systemctl --user daemon-reload   (the log stays in ~/.local/state/jkvm-watch)
HOST=${JKVM_HOST:-192.168.1.198}
D=${XDG_STATE_HOME:-$HOME/.local/state}/jkvm-watch
LOG=$D/watch.log
mkdir -p "$D"
[ -f "$LOG" ] && [ "$(stat -c %s "$LOG")" -gt 1048576 ] && mv -f "$LOG" "$LOG.1"

ping -c1 -W2 "$HOST" >/dev/null 2>&1 && p=ok || p=fail
timeout 3 bash -c "exec 3<>/dev/tcp/$HOST/80" 2>/dev/null && t=ok || t=fail
h=$(curl -s -o /dev/null -m 4 -w '%{http_code}' "http://$HOST/" 2>/dev/null); [ -z "$h" ] && h=000
a=$(ip neigh show "$HOST" | awk '{print $NF}'); [ -z "$a" ] && a=none
mac=$(ip neigh show "$HOST" | awk '/lladdr/{print $5}')
[ "$p" = ok ] || [ "$t" = ok ] && s=up || s=DOWN
echo "$(date -Is) state=$s ping=$p tcp80=$t http=$h arp=$a mac=${mac:-none}" >> "$LOG"
