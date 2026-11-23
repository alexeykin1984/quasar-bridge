#!/system/bin/sh
set -eu
export ANDROID_ROOT=/system ANDROID_DATA=/data
umask 077
bb=/system/bin/busybox-smp
base=/data/opt/quasar-bridge
hook=/data/opt/bin/alicebridge-env.sh
backup=$hook.before-quasar-bridge
package=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
if [ "$(id -u)" != 0 ] || [ "$(getprop ro.build.version.sdk)" != 23 ] ||
    [ "$(getprop ro.product.cpu.abi)" != arm64-v8a ] ||
    [ ! -x "$bb" ] || [ ! -f "$hook" ] || [ -L "$hook" ]; then
    echo "Station 1 with the AliceBridge boot hook and root access is required." >&2
    exit 1
fi
if [ -e "$base" ] || [ -e "$backup" ]; then
    echo "Installation directory or boot hook backup already exists." >&2
    exit 1
fi
dns=${1:-$(getprop net.dns1)}
if [ -z "$dns" ]; then dns=$(getprop net.dns2); fi
if [ -z "$dns" ]; then
    echo "Supply the IP address of the DNS server on this network." >&2
    exit 1
fi
stage=$("$bb" mktemp -d "$base.XXXXXX")
new_hook=
installed=0
backed_up=0
committed=0
cleanup() {
    "$bb" rm -rf "$stage"
    if [ -n "$new_hook" ]; then "$bb" rm -f "$new_hook"; fi
    if [ "$committed" = 0 ]; then
        if [ "$installed" = 1 ]; then "$bb" rm -rf "$base"; fi
        if [ "$backed_up" = 1 ]; then "$bb" rm -f "$backup"; fi
    fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
cp "$package/quasar-bridge" "$package/service.sh" "$stage/"
chmod 700 "$stage/quasar-bridge" "$stage/service.sh"
printf '%s\n' "$dns" > "$stage/dns-server"
cat > "$stage/config.json" <<'JSON'
{
  "listen": "127.0.0.1:18443",
  "upstream": "wss://uniproxy.alice.yandex.net/uni.ws",
  "mode": "observe",
  "airplay": {"disabled": true},
  "conversation_log": {"enabled": false}
}
JSON
/system/bin/sh -n "$stage/service.sh"
QUASAR_DNS_SERVER="$dns" QUASAR_DATA_DIR="$stage" "$stage/quasar-bridge" -check-config -config "$stage/config.json"
new_hook=$("$bb" mktemp "$hook.XXXXXX")
cat "$hook" > "$new_hook"
cat >> "$new_hook" <<'HOOK'

# Quasar Bridge on Station 1
[ ! -x /data/opt/quasar-bridge/service.sh ] ||
    /system/bin/sh /data/opt/quasar-bridge/service.sh boot || true
HOOK
chmod 755 "$new_hook"
/system/bin/sh -n "$new_hook"
"$bb" cp -p "$hook" "$backup"
backed_up=1
"$bb" mv "$stage" "$base"
installed=1
"$bb" mv -f "$new_hook" "$hook"
committed=1
echo "Installed. Reboot the station to start Quasar Bridge."
