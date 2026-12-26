#!/bin/sh
# A HAProxy reload can start from a configuration that misses the newest accepted version; the reconciler must give it a slot again.
set -eu

root=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)

fail() {
    echo "catalog-reconciler: $1" >&2
    exit 1
}

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

python3 - <<PY
import socket
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind("$tmpdir/admin.sock")
PY

mkdir -p "$tmpdir/bin"
cat > "$tmpdir/bin/socat" <<'EOF'
#!/bin/sh
# Plays the HAProxy Runtime API, with each map kept in the file it is named after.
IFS= read -r commands
printf '%s\n' "$commands" | tr ';' '\n' | while read -r verb noun file key value; do
    case "$verb $noun" in
        "show map") awk '{ print "0x1", $1, $2 }' "$file" ;;
        "add map") printf '%s %s\n' "$key" "$value" >> "$file" ;;
        "set map")
            awk -v key="$key" -v value="$value" '$1 == key { $2 = value } { print }' "$file" > "$file.next"
            mv "$file.next" "$file"
            ;;
        "enable server") echo "$file" >> "$ENABLED_LOG" ;;
        "show info") echo "Name: HAProxy" ;;
    esac
done
EOF
cat > "$tmpdir/bin/curl" <<'EOF'
#!/bin/sh
exit 1
EOF
cat > "$tmpdir/bin/sleep" <<'EOF'
#!/bin/sh
# Ends the reconciler after its first pass.
kill "$PPID"
EOF
chmod +x "$tmpdir/bin/socat" "$tmpdir/bin/curl" "$tmpdir/bin/sleep"

: > "$tmpdir/versions.map"
: > "$tmpdir/enabled.log"
printf 'versiond_routers_dynamic_%s __unassigned__\n' 1 2 > "$tmpdir/slots.map"
printf '{"schema":1,"fetched_at_unix":%s,"versions":["v5"]}\n' "$(date +%s)" > "$tmpdir/catalog.json"

PATH="$tmpdir/bin:$PATH" \
ENABLED_LOG="$tmpdir/enabled.log" \
ROUTING_CATALOG_URL=http://catalog.test/versions \
ROUTING_CATALOG_RUNTIME_SOCKET="$tmpdir/admin.sock" \
ROUTING_CATALOG_PROJECTION_MAP="$tmpdir/versions.map" \
ROUTING_CATALOG_SLOT_MAP="$tmpdir/slots.map" \
ROUTING_CATALOG_BACKEND_PREFIX=versiond_routers_dynamic_ \
ROUTING_CATALOG_BACKEND_CAPACITY=2 \
ROUTING_CATALOG_SERVER_PREFIX=router \
ROUTING_CATALOG_SERVER_CAPACITY=1 \
ROUTING_CATALOG_ACTIVATION_MIN_READY=1 \
ROUTING_CATALOG_CACHE_BIN="$root/catalog-cache" \
ROUTING_CATALOG_CACHE_FILE="$tmpdir/catalog.json" \
    "$root/catalog-reconciler" > "$tmpdir/log" 2>&1 || true

grep -qx 'v5 versiond_routers_dynamic_1' "$tmpdir/versions.map" || fail "the accepted version has no route: $(cat "$tmpdir/log")"
grep -qx 'versiond_routers_dynamic_1 v5' "$tmpdir/slots.map" || fail "the accepted version has no slot"
grep -qx 'versiond_routers_dynamic_1/router1' "$tmpdir/enabled.log" || fail "the slot's server was not enabled"
grep -qx 'versiond_routers_dynamic_1_rpc/router1' "$tmpdir/enabled.log" || fail "the slot's peer RPC server was not enabled"

echo "catalog-reconciler: ok"
