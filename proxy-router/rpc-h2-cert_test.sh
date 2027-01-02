#!/bin/sh
# Renewal replaces cert.pem and reloads nginx. The HAProxy PEM and the
# certificate it already loaded must follow.
set -eu

root=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
# shellcheck disable=SC1091
. "$root/rpc-h2-cert.sh"

fail() {
    echo "rpc-h2-cert: $1" >&2
    exit 1
}

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

mint() {
    openssl req -x509 -newkey rsa:2048 -keyout "$2" -out "$1" \
        -days 1 -nodes -subj "/CN=$3" >/dev/null 2>&1 \
        || fail "could not mint $3"
}

mint "$tmpdir/cert.pem" "$tmpdir/private.key" initial.test
write_rpc_h2_pem "$tmpdir/cert.pem" "$tmpdir/private.key" "$tmpdir/rpc.pem"
grep -q 'BEGIN CERTIFICATE' "$tmpdir/rpc.pem" || fail "PEM is missing the certificate"
grep -q 'PRIVATE KEY' "$tmpdir/rpc.pem" || fail "PEM is missing the private key"
mode=$(ls -l "$tmpdir/rpc.pem" | awk '{print $1}')
case "$mode" in
    -rw-------*) ;;
    *) fail "PEM mode is $mode" ;;
esac

python3 - <<PY
import socket
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind("$tmpdir/admin.sock")
PY
[ -S "$tmpdir/admin.sock" ] || fail "admin socket was not created"

mkdir -p "$tmpdir/bin"
cat > "$tmpdir/bin/socat" <<'EOF'
#!/bin/sh
if [ "${RPC_H2_SOCAT_FAIL:-}" = 1 ]; then
    echo "Permission denied" >&2
    exit 1
fi
cat >> "${RPC_H2_SOCAT_LOG:?}"
exit 0
EOF
chmod +x "$tmpdir/bin/socat"
PATH="$tmpdir/bin:$PATH"
export PATH
export RPC_H2_SOCAT_LOG="$tmpdir/socat.log"

seen=$(rpc_h2_bundle_hash "$tmpdir/cert.pem" "$tmpdir/private.key")
again=$(reload_rpc_h2_cert "$tmpdir/cert.pem" "$tmpdir/private.key" \
    "$tmpdir/rpc.pem" "$tmpdir/admin.sock" "$seen")
[ "$again" = "$seen" ] || fail "unchanged bundle was reloaded"
[ ! -e "$tmpdir/socat.log" ] || fail "unchanged bundle talked to HAProxy"

mint "$tmpdir/cert.pem" "$tmpdir/next.key" renewed.test
# nginx renewal replaces the certificate and leaves the private key.
next=$(reload_rpc_h2_cert "$tmpdir/cert.pem" "$tmpdir/private.key" \
    "$tmpdir/rpc.pem" "$tmpdir/admin.sock" "$seen")
[ "$next" != "$seen" ] || fail "renewed bundle kept the old hash"
grep -q 'BEGIN CERTIFICATE' "$tmpdir/rpc.pem" || fail "renewed PEM dropped the certificate"
grep -q "set ssl cert $tmpdir/rpc.pem <<%EOF%" "$tmpdir/socat.log" \
    || fail "reload did not set the bound PEM"
openssl x509 -in "$tmpdir/cert.pem" -noout -subject | grep -q renewed.test \
    || fail "renewed cert was not written"
openssl x509 -in "$tmpdir/rpc.pem" -noout -subject | grep -q renewed.test \
    || fail "HAProxy PEM still has the initial certificate"
grep -q "commit ssl cert $tmpdir/rpc.pem" "$tmpdir/socat.log" \
    || fail "reload did not commit the certificate"
grep -q '%EOF%' "$tmpdir/socat.log" || fail "PEM payload has no terminator"

export RPC_H2_SOCAT_FAIL=1
mint "$tmpdir/cert.pem" "$tmpdir/third.key" failed.test
: > "$tmpdir/socat.log"
kept=$(reload_rpc_h2_cert "$tmpdir/cert.pem" "$tmpdir/private.key" \
    "$tmpdir/rpc.pem" "$tmpdir/admin.sock" "$next")
[ "$kept" = "$next" ] || fail "a failed load advanced the remembered hash"
unset RPC_H2_SOCAT_FAIL
: > "$tmpdir/socat.log"
retried=$(reload_rpc_h2_cert "$tmpdir/cert.pem" "$tmpdir/private.key" \
    "$tmpdir/rpc.pem" "$tmpdir/admin.sock" "$kept")
[ "$retried" != "$kept" ] || fail "the failed renewal was not retried"
grep -q "commit ssl cert $tmpdir/rpc.pem" "$tmpdir/socat.log" \
    || fail "retry did not commit the certificate"

# A start without a usable certificate serves no peer RPC on :443, and enables it once the pair appears.
cat > "$tmpdir/bin/meet" <<'EOF'
#!/bin/sh
# Opens one end of a FIFO and returns when the other end has come, or fails after 30 seconds.
exec python3 -c 'import signal, sys; signal.alarm(30); f = open(sys.argv[1], sys.argv[2]); sys.argv[2] == "r" and f.read()' "$1" "$2"
EOF
cat > "$tmpdir/bin/haproxy" <<'EOF'
#!/bin/sh
# Plays HAProxy: rejects a TLS bind without a certificate, keeps the config the master started with and the one it reloads, creates the admin socket once the watcher waits for it, and runs until the sleep stub releases it.
case " $* " in
    *" -c "*)
        if grep -q '^ *bind abns@rpc_tls' "$PROXY_ROUTER_OUT" && ! grep -q 'BEGIN CERTIFICATE' "$DEVSHARD_RPC_H2_PEM"; then
            exit 1
        fi
        # The start checks its own config before the watcher runs, so this copy cannot race the watcher's render.
        [ -n "${PROXY_ROUTER_RENDER_ONLY:-}" ] || cp "$PROXY_ROUTER_OUT" "$START_DIR/started.cfg"
        exit 0
        ;;
esac
trap 'cp "$PROXY_ROUTER_OUT" "$START_DIR/reloaded.cfg"' USR2
if [ -S "$PROXY_ROUTER_ADMIN_SOCKET" ]; then
    : > "$START_DIR/stale-socket"
else
    meet "$START_DIR/waiting" r || echo "rpc-h2-cert: the watcher never waited for the admin socket" >&2
    python3 -c 'import socket, sys; socket.socket(socket.AF_UNIX, socket.SOCK_STREAM).bind(sys.argv[1])' "$PROXY_ROUTER_ADMIN_SOCKET"
    meet "$START_DIR/listening" w || echo "rpc-h2-cert: the watcher stopped waiting for the admin socket" >&2
fi
meet "$START_DIR/stop" r &
stop_reader=$!
meet "$START_DIR/ready" w || echo "rpc-h2-cert: the watcher never checked for the pair" >&2
until wait "$stop_reader"; do
    ps -p "$stop_reader" >/dev/null || { echo "rpc-h2-cert: the watcher never released the master" >&2; break; }
done
EOF
cat > "$tmpdir/bin/sleep" <<'EOF'
#!/bin/sh
# Plays the one-second wait for the admin socket, and the time between two checks: the first check issues the pair once the master runs, the second ends the master and the watcher.
if [ "$1" = 1 ]; then
    meet "$START_DIR/waiting" w && meet "$START_DIR/listening" r || { echo "rpc-h2-cert: the master never created the admin socket" >&2; kill "$PPID"; exit 1; }
    exit 0
fi
if [ ! -e "$START_DIR/issued" ]; then
    meet "$START_DIR/ready" r || { echo "rpc-h2-cert: the master never started" >&2; kill "$PPID"; exit 1; }
    cp "$START_DIR/issued.key" "$START_DIR/ssl/private.key"
    cp "$START_DIR/issued.pem" "$START_DIR/ssl/cert.pem"
    : > "$START_DIR/issued"
    exit 0
fi
meet "$START_DIR/stop" w || echo "rpc-h2-cert: the master was not waiting to stop" >&2
kill "$PPID"
EOF
chmod +x "$tmpdir/bin/meet" "$tmpdir/bin/haproxy" "$tmpdir/bin/sleep"

# start_without_pair runs the real entrypoint over a certificate directory in the state named by its argument.
start_without_pair() {
    start_dir="$tmpdir/$1"
    mkdir -p "$start_dir/ssl"
    mint "$start_dir/issued.pem" "$start_dir/issued.key" issued.test
    if [ "$1" = empty ]; then
        : > "$start_dir/ssl/cert.pem"
        : > "$start_dir/ssl/private.key"
    fi
    mkfifo "$start_dir/waiting" "$start_dir/listening" "$start_dir/ready" "$start_dir/stop"
    START_DIR="$start_dir" \
    NGINX_MODE=both \
    PROXY_ROUTER_TEMPLATE="$root/haproxy.cfg.template" \
    PROXY_ROUTER_BACKEND_TEMPLATE="$root/versiond-backend.cfg.template" \
    PROXY_ROUTER_OUT="$start_dir/proxy.cfg" \
    PROXY_ROUTER_VERSION_MAP="$start_dir/versions.map" \
    PROXY_ROUTER_ADMIN_SOCKET="$tmpdir/admin.sock" \
    DEVSHARD_RPC_H2_CERT_DIR="$start_dir/ssl" \
    DEVSHARD_RPC_H2_PEM="$start_dir/rpc.pem" \
        "$root/entrypoint.sh" 2>"$start_dir/log" || fail "the entrypoint did not start with the pair $1: $(cat "$start_dir/log")"
    [ ! -e "$start_dir/stale-socket" ] || fail "HAProxy started with the pair $1 while the admin socket of the previous run was still there"
    grep -q '^ *bind :443$' "$start_dir/started.cfg" || fail "a start with the pair $1 dropped the public :443 listener"
    if grep -Eq '^ *(bind abns@rpc_tls|use_backend rpc_tls_in)' "$start_dir/started.cfg"; then
        fail "a start with the pair $1 still hands peer RPC to a TLS listener"
    fi
    [ -f "$start_dir/reloaded.cfg" ] || fail "HAProxy was not reloaded after the certificate replaced the pair that was $1"
    grep -q "^ *bind abns@rpc_tls .*crt $start_dir/rpc.pem" "$start_dir/reloaded.cfg" || fail "the reloaded config has no peer RPC TLS bind"
    grep -q '^ *use_backend rpc_tls_in if peer_rpc_tls$' "$start_dir/reloaded.cfg" || fail "the reloaded config does not route peer RPC to the TLS listener"
    openssl x509 -in "$start_dir/rpc.pem" -noout -subject | grep -q issued.test || fail "the bound PEM is not the issued certificate"
}

start_without_pair missing
start_without_pair empty

echo "rpc-h2-cert: ok"
