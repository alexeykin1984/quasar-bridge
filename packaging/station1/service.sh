#!/system/bin/sh
set -eu
export ANDROID_ROOT=/system ANDROID_DATA=/data
umask 077
base=/data/opt/quasar-bridge
bb=/system/bin/busybox-smp
stock=/system/vendor/quasar/quasar.cfg
disabled=$base/disabled
export QUASAR_DATA_DIR=$base
health() {
 curl --max-time 2 -fsS http://127.0.0.1:18443/healthz
}
platform() {
 for p in $(ps | "$bb" awk '$NF=="/system/vendor/quasar/maind" {print $2}'); do
  if "$bb" tr '\000' '\n' 2>/dev/null <"/proc/$p/cmdline" | grep -Fxq -- --platformd; then echo "$p"; fi
 done
}
voice() {
 "$bb" awk '$2 ~ /:269A$/ && $4=="0A" {ok=1} END {exit !ok}' /proc/net/tcp /proc/net/tcp6 &&
 grep -q 'state: RUNNING' /proc/asound/card2/pcm0c/sub0/status
}
stop_platform() {
 target=$1
 case "$target" in ''|*[!0-9]*) return 1;; esac
 [ "$(platform)" = "$target" ] || return 1
 kill -TERM "$target" || return 1
 sleep 4
 if [ "$(platform)" = "$target" ]; then kill -KILL "$target"; fi
}
mounted() {
 grep -Fq " $stock " /proc/self/mountinfo
}
case "${1:-}" in
 boot)
  [ ! -e "$disabled" ] || exit 0
  "$bb" setsid /system/bin/sh "$0" supervise </dev/null >"$base/service.log" 2>&1 &
  child=$!
  for tick in 1 2 3 4 5 6; do
   if mounted || ! kill -0 "$child" 2>/dev/null; then break; fi
   sleep 1
  done
  exit 0
  ;;
 supervise) exec "$bb" flock -n "$base/service.lock" /system/bin/sh "$0" locked;;
 locked) ;;
 *) exit 2;;
esac
cd "$base"
[ ! -e "$disabled" ] || exit 0
! mounted || exit 1
! health >/dev/null 2>&1 || exit 1
if [ -r "$base/runtime.env" ]; then
 set -a
 . "$base/runtime.env"
 set +a
fi
QUASAR_DNS_SERVER=$(cat "$base/dns-server")
export QUASAR_DNS_SERVER QUASAR_STATION1_SUPERVISED=1
restart_request=$base/restart-request
rm -f "$restart_request"
cp "$stock" stock.snapshot
cp stock.snapshot live.cfg
rm -f endpoint-backup.json
./quasar-bridge -speaker-endpoint apply -speaker-config live.cfg -speaker-backup endpoint-backup.json -speaker-url ws://127.0.0.1:18443/uni.ws
chmod 644 live.cfg
owns_mount=0
bridge=
cleanup() {
 rc=$?
 trap - EXIT
 trap '' HUP INT TERM
 if [ "$owns_mount" = 1 ]; then
  if "$bb" umount "$stock" && "$bb" cmp stock.snapshot "$stock"; then
   echo STOCK_CONFIG_VERIFIED
   p=$(platform)
   if [ -n "$p" ]; then stop_platform "$p" || true; fi
  else
   echo STOCK_CONFIG_RESTORE_FAILED
   rc=1
  fi
 fi
 if [ -n "$bridge" ]; then kill "$bridge" 2>/dev/null || true; fi
 exit "$rc"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
start_bridge() {
 ./quasar-bridge -config "$base/config.json" &
 bridge=$!
 for tick in 1 2 3 4 5; do
  if health >/dev/null 2>&1; then return 0; fi
  kill -0 "$bridge" 2>/dev/null || return 1
  sleep 1
 done
 return 1
}
stop_bridge() {
 kill "$bridge" 2>/dev/null || true
 for tick in 1 2 3 4 5 6; do
  kill -0 "$bridge" 2>/dev/null || break
  sleep 1
 done
 if kill -0 "$bridge" 2>/dev/null; then kill -KILL "$bridge" 2>/dev/null || true; fi
 wait "$bridge" 2>/dev/null || true
}
start_bridge
previous=$(platform)
"$bb" mount -o bind "$PWD/live.cfg" "$stock"
owns_mount=1
"$bb" cmp live.cfg "$stock"
if [ -n "$previous" ] && [ "$(platform)" = "$previous" ]; then stop_platform "$previous"; fi
echo BRIDGE_ROUTE_ACTIVE
elapsed=0
failures=0
seen_voice=0
while [ ! -e "$disabled" ]; do
 if [ -f "$restart_request" ]; then
  rm -f "$restart_request"
  stop_bridge
  start_bridge
  echo BRIDGE_RESTARTED
 fi
 if health >/dev/null 2>&1; then failures=0; else failures=$((failures+1)); fi
 if [ "$failures" -ge 3 ]; then echo BRIDGE_HEALTH_FAILED; exit 1; fi
 if voice; then
  if [ "$seen_voice" = 0 ]; then echo VOICE_READY; seen_voice=1; fi
 elif [ "$seen_voice" = 0 ] && [ "$elapsed" -ge 180 ]; then
  echo VOICE_START_TIMEOUT
  exit 1
 fi
 sleep 3
 elapsed=$((elapsed+3))
done
