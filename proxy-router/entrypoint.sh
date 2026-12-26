#!/bin/sh

set -eu

entrypoint_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
runtime_contract=${ROUTER_RUNTIME_VERSION_CONTRACT:-}
if [ -z "$runtime_contract" ]; then
    if [ -r "$entrypoint_dir/../router-runtime/version-contract" ]; then
        runtime_contract=$entrypoint_dir/../router-runtime/version-contract
    else
        runtime_contract=/usr/local/lib/router-runtime/version-contract
    fi
fi
# shellcheck disable=SC1090,SC1091
. "$runtime_contract"
# shellcheck disable=SC1091
. "$entrypoint_dir/rpc-h2-cert.sh"

TEMPLATE="${PROXY_ROUTER_TEMPLATE:-/etc/haproxy/haproxy.cfg.template}"
BACKEND_TEMPLATE="${PROXY_ROUTER_BACKEND_TEMPLATE:-/etc/haproxy/versiond-backend.cfg.template}"
RPC_BACKEND_TEMPLATE="${PROXY_ROUTER_RPC_BACKEND_TEMPLATE:-$(CDPATH='' cd -- "$(dirname -- "$BACKEND_TEMPLATE")" && pwd)/rpc-h2-backend.cfg.template}"
RPC_POLICY_TEMPLATE="${PROXY_ROUTER_RPC_POLICY_TEMPLATE:-$(dirname "$TEMPLATE")/rpc-policy.cfg.template}"
RPC_FALLBACK_MAXCONN="${PROXY_ROUTER_RPC_FALLBACK_MAXCONN:-512}"
RPC_FALLBACK_MAXQUEUE="${PROXY_ROUTER_RPC_FALLBACK_MAXQUEUE:-64}"
RPC_FALLBACK_QUEUE_MS="${PROXY_ROUTER_RPC_FALLBACK_QUEUE_MS:-200}"
OUT="${PROXY_ROUTER_OUT:-/etc/haproxy/haproxy.cfg}"
VERSION_MAP="${PROXY_ROUTER_VERSION_MAP:-/etc/haproxy/version-router.map}"
SLOT_MAP="${OUT}.version-slots.map"
HAPROXY_BIN="${HAPROXY_BIN:-haproxy}"

POLICY_POOL_HOST="${PROXY_POLICY_POOL_HOST:-proxy-policy}"
POLICY_POOL_SLOTS="${PROXY_POLICY_POOL_SLOTS:-4}"
ROUTER_POOL_HOST="${VERSIOND_ROUTER_POOL_HOST:-versiond-router-fleet}"
ROUTER_POOL_SLOTS="${VERSIOND_ROUTER_FLEET_CAPACITY:-16}"
ROUTER_PORT="${VERSIOND_ROUTER_PORT:-8080}"
# The current router's private peer-RPC listen. A shared port number does
# not imply compatibility with intermediate separate-port v6 testnet routers:
# those reject H1 RPC on :8080. Use the supported fleet -> proxy -> versiond
# update order. JSON and bounded H1 compatibility use ROUTER_PORT.
ROUTER_RPC_PORT=8081
ROUTER_ADMIN_PORT="${VERSIOND_ROUTER_ADMIN_PORT:-8404}"
# Peer RPC shares :80/:443 with the JSON API. The public frontends hand a
# connection that opens with the HTTP/2 preface (:80) or offers ALPN
# RPC_ALPN (:443) to the rpc_h2 frontend over an abstract socket. The
# ALPN token is the devshard client's transport.PeerRPCALPN.
RPC_ALPN="gonka-rpc/1"
PUBLIC_INSPECT="${PROXY_ROUTER_PUBLIC_INSPECT_SECONDS:-5}"
RPC_H2_VERSIOND_HOST="${DEVSHARD_RPC_H2_VERSIOND_HOST:-versiond}"
RPC_H2_VERSIOND_PORT="${DEVSHARD_RPC_H2_VERSIOND_PORT:-8080}"
RPC_H2_CERT_DIR="${DEVSHARD_RPC_H2_CERT_DIR:-/etc/haproxy/ssl}"
RPC_H2_PEM="${DEVSHARD_RPC_H2_PEM:-/var/lib/gonka-router/rpc-h2.pem}"
# Concurrent peer RPC connections one client address may hold. Keyed on src,
# so a load balancer that does not send PROXY protocol counts as one address.
RPC_H2_MAX_CONNS_PER_SRC="${PROXY_ROUTER_RPC_MAX_CONNS_PER_SRC:-32}"
ROUTER_HEALTH_CONTRACT="${VERSIOND_ROUTER_HEALTH_CONTRACT:-readyz}"
VERSIOND_FRONTEND_PORT="${PROXY_VERSIOND_PORT:-18081}"
ADMIN_PORT=8404
MAX_CONNECTIONS=8192
CONNECT_TIMEOUT="${PROXY_ROUTER_CONNECT_TIMEOUT_SECONDS:-2}"
STREAM_IDLE="${PROXY_ROUTER_STREAM_IDLE_SECONDS:-1200}"
PUBLIC_IDLE="${PROXY_ROUTER_PUBLIC_IDLE_SECONDS:-86400}"
VERSION_CAPACITY="${PROXY_ROUTER_VERSION_CAPACITY:-32}"
CATALOG_URL="${VERSIOND_ROUTING_CATALOG_URL:-}"
CATALOG_POLL="${VERSIOND_ROUTING_CATALOG_POLL_SECONDS:-5}"
CATALOG_FETCH_TIMEOUT="${VERSIOND_ROUTING_CATALOG_FETCH_TIMEOUT_SECONDS:-3}"
CATALOG_MAX_BYTES="${VERSIOND_ROUTING_CATALOG_MAX_BYTES:-1048576}"
CATALOG_RUNTIME_TIMEOUT="${VERSIOND_ROUTING_CATALOG_RUNTIME_TIMEOUT_SECONDS:-2}"
CATALOG_ACTIVATION_MIN_READY="${PROXY_ROUTER_ACTIVATION_MIN_READY:-1}"
CATALOG_CACHE_FILE=/var/lib/gonka-router/catalog.json
CATALOG_CACHE_MAX_AGE="${VERSIOND_ROUTING_CATALOG_CACHE_MAX_AGE_SECONDS:-86400}"
CATALOG_STATUS_FILE=/var/run/haproxy/catalog-status.json
CATALOG_CACHE_BIN="${ROUTING_CATALOG_CACHE_BIN:-/usr/local/lib/router-runtime/catalog-cache}"
NGINX_MODE="${NGINX_MODE:-http}"
POLICY_BIND_HOST="${PROXY_ROUTER_POLICY_BIND_HOST:-}"
METRICS_BIND_HOST="${PROXY_ROUTER_METRICS_BIND_HOST:-}"
CATALOG_BIND_HOST="${PROXY_ROUTER_CATALOG_BIND_HOST:-}"
CATALOG_PROXY_PORT="${PROXY_ROUTER_CATALOG_PORT:-9100}"
CATALOG_UPSTREAM_HOST="${PROXY_ROUTER_CATALOG_UPSTREAM_HOST:-}"
CATALOG_UPSTREAM_PORT="${PROXY_ROUTER_CATALOG_UPSTREAM_PORT:-9100}"
DNS_RESOLVER="${HAPROXY_DNS_RESOLVER:-127.0.0.11:53}"
TRUSTED_PROXY_CIDRS="${PROXY_ROUTER_PROXY_PROTOCOL_FROM:-}"

resolve_local_ipv4() {
    host=$1
    for candidate in $(getent ahostsv4 "$host" | awk '!seen[$1]++ { print $1 }'); do
        if ip -o -4 addr show | awk -v candidate="$candidate" '
            {
                address = $4
                sub(/\/.*/, "", address)
                if (address == candidate) found = 1
            }
            END { exit !found }
        '; then
            printf '%s\n' "$candidate"
            return 0
        fi
    done
    return 1
}

if [ -n "$POLICY_BIND_HOST" ]; then
    POLICY_BIND_ADDRESS=$(resolve_local_ipv4 "$POLICY_BIND_HOST")
    case "$POLICY_BIND_ADDRESS" in
        '' | *[!0-9.]*)
            echo "proxy-router: cannot resolve policy bind host '$POLICY_BIND_HOST' to IPv4" >&2
            exit 1
            ;;
    esac
else
    POLICY_BIND_ADDRESS=0.0.0.0
fi

if [ -n "$CATALOG_BIND_HOST" ]; then
    if [ -z "$CATALOG_UPSTREAM_HOST" ]; then
        echo "proxy-router: PROXY_ROUTER_CATALOG_UPSTREAM_HOST is required when the catalog bridge is enabled" >&2
        exit 1
    fi
    CATALOG_BIND_ADDRESS=$(resolve_local_ipv4 "$CATALOG_BIND_HOST")
    case "$CATALOG_BIND_ADDRESS" in
        '' | *[!0-9.]*)
            echo "proxy-router: cannot resolve catalog bind host '$CATALOG_BIND_HOST' to IPv4" >&2
            exit 1
            ;;
    esac
elif [ -n "$CATALOG_UPSTREAM_HOST" ]; then
    echo "proxy-router: PROXY_ROUTER_CATALOG_BIND_HOST is required when the catalog upstream is set" >&2
    exit 1
fi

if [ -n "$METRICS_BIND_HOST" ]; then
    METRICS_BIND_ADDRESS=$(resolve_local_ipv4 "$METRICS_BIND_HOST")
    case "$METRICS_BIND_ADDRESS" in
        '' | *[!0-9.]*)
            echo "proxy-router: cannot resolve metrics bind host '$METRICS_BIND_HOST' to IPv4" >&2
            exit 1
            ;;
    esac
    METRICS_NETWORK_BIND="    bind $METRICS_BIND_ADDRESS:8405"
else
    METRICS_BIND_ADDRESS=127.0.0.1
    METRICS_NETWORK_BIND="    # No network metrics bind configured."
fi

bool_env() {
    raw=$(eval "printf '%s' \"\${$1:-}\"")
    case "$(printf '%s' "$raw" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//' | tr '[:upper:]' '[:lower:]')" in
        1 | t | true | yes | on) printf '1' ;;
        '' | 0 | f | false | no | off) ;;
        *)
            echo "proxy-router: $1='$raw' is not a boolean; use 1/t/true/yes/on or empty/0/f/false/no/off" >&2
            exit 1
            ;;
    esac
}
CATALOG_ALLOW_REMOVALS=$(bool_env VERSIOND_ROUTING_CATALOG_ALLOW_REMOVALS)
RENDER_ONLY=$(bool_env PROXY_ROUTER_RENDER_ONLY)

for host in "$POLICY_POOL_HOST" "$ROUTER_POOL_HOST"; do
    case "$host" in
        '' | *[!A-Za-z0-9._-]*)
            echo "proxy-router: invalid hostname '$host'" >&2
            exit 1
            ;;
    esac
done
if [ -n "$CATALOG_UPSTREAM_HOST" ]; then
    case "$CATALOG_UPSTREAM_HOST" in
        *[!A-Za-z0-9._-]*)
            echo "proxy-router: invalid catalog upstream hostname '$CATALOG_UPSTREAM_HOST'" >&2
            exit 1
            ;;
    esac
fi
for value in "$RPC_FALLBACK_MAXCONN" "$RPC_FALLBACK_MAXQUEUE" "$RPC_FALLBACK_QUEUE_MS" "$POLICY_POOL_SLOTS" "$ROUTER_POOL_SLOTS" "$ROUTER_PORT" \
    "$ROUTER_ADMIN_PORT" "$VERSIOND_FRONTEND_PORT" "$ADMIN_PORT" \
    "$RPC_H2_VERSIOND_PORT" "$PUBLIC_INSPECT" "$RPC_H2_MAX_CONNS_PER_SRC" \
    "$MAX_CONNECTIONS" "$CONNECT_TIMEOUT" "$STREAM_IDLE" "$PUBLIC_IDLE" \
    "$VERSION_CAPACITY" "$CATALOG_POLL" "$CATALOG_FETCH_TIMEOUT" \
    "$CATALOG_MAX_BYTES" "$CATALOG_RUNTIME_TIMEOUT" \
    "$CATALOG_ACTIVATION_MIN_READY" \
    "$CATALOG_CACHE_MAX_AGE" "$CATALOG_PROXY_PORT" "$CATALOG_UPSTREAM_PORT"; do
    case "$value" in
        '' | *[!0-9]*)
            echo "proxy-router: invalid numeric setting '$value'" >&2
            exit 1
            ;;
    esac
done
if [ "$VERSION_CAPACITY" -eq 0 ] || [ "$CATALOG_POLL" -eq 0 ] || \
    [ "$CATALOG_FETCH_TIMEOUT" -eq 0 ] || [ "$CATALOG_CACHE_MAX_AGE" -eq 0 ] || \
    [ "$CATALOG_MAX_BYTES" -eq 0 ] || [ "$CATALOG_RUNTIME_TIMEOUT" -eq 0 ] || \
    [ "$CATALOG_ACTIVATION_MIN_READY" -eq 0 ] || \
    [ "$CATALOG_ACTIVATION_MIN_READY" -gt "$ROUTER_POOL_SLOTS" ] || \
    [ "$CATALOG_PROXY_PORT" -eq 0 ] || [ "$CATALOG_UPSTREAM_PORT" -eq 0 ]; then
    echo "proxy-router: catalog capacity and timing values must be positive" >&2
    exit 1
fi
if [ "$RPC_FALLBACK_MAXCONN" -eq 0 ] || [ "$RPC_FALLBACK_MAXQUEUE" -eq 0 ] || [ "$RPC_FALLBACK_QUEUE_MS" -eq 0 ]; then
 echo "proxy-router: RPC fallback budgets must be positive" >&2
 exit 1
fi
if [ "$RPC_H2_MAX_CONNS_PER_SRC" -eq 0 ]; then
    echo "proxy-router: PROXY_ROUTER_RPC_MAX_CONNS_PER_SRC must be positive" >&2
    exit 1
fi
if [ -n "$CATALOG_URL" ] && [ "$ROUTER_POOL_SLOTS" -gt "$ROUTER_RUNTIME_BATCH_SERVER_LIMIT" ]; then
    echo "proxy-router: VERSIOND_ROUTER_FLEET_CAPACITY exceeds the catalog Runtime API batch limit ($ROUTER_RUNTIME_BATCH_SERVER_LIMIT)" >&2
    exit 1
fi
case "$CATALOG_URL" in
    '' | http://* | https://*) ;;
    *)
        echo "proxy-router: VERSIOND_ROUTING_CATALOG_URL must use http or https" >&2
        exit 1
        ;;
esac
if ! printf '%s\n' "$DNS_RESOLVER" | grep -Eq '^(\[[0-9A-Fa-f:]+\]|[0-9A-Fa-f:.]+)(:[0-9]+)?$'; then
    echo "proxy-router: HAPROXY_DNS_RESOLVER must be a numeric IP with an optional port" >&2
    exit 1
fi

if [ -n "$TRUSTED_PROXY_CIDRS" ]; then
    for cidr in $TRUSTED_PROXY_CIDRS; do
        case "$cidr" in
            *[!0-9A-Fa-f:./]*)
                echo "proxy-router: invalid CIDR in PROXY_ROUTER_PROXY_PROTOCOL_FROM: '$cidr'" >&2
                exit 1
                ;;
        esac
    done
    PUBLIC_PROXY_ACL="acl trusted_external_proxy src $TRUSTED_PROXY_CIDRS"
    PUBLIC_PROXY_EXPECT='tcp-request connection expect-proxy layer4 if trusted_external_proxy'
else
    PUBLIC_PROXY_ACL='# No trusted external PROXY-protocol sources configured.'
    PUBLIC_PROXY_EXPECT='# Direct client connection; no incoming PROXY preamble.'
fi

case "$NGINX_MODE" in
    http | https | both) ;;
    *)
        echo "proxy-router: NGINX_MODE must be http, https, or both" >&2
        exit 1
        ;;
esac

if [ "$PUBLIC_INSPECT" -eq 0 ]; then
    echo "proxy-router: PROXY_ROUTER_PUBLIC_INSPECT_SECONDS must be a positive integer" >&2
    exit 1
fi
case "$RPC_H2_VERSIOND_HOST" in
    '' | *[!A-Za-z0-9._-]*)
        echo "proxy-router: invalid DEVSHARD_RPC_H2_VERSIOND_HOST '$RPC_H2_VERSIOND_HOST'" >&2
        exit 1
        ;;
esac

# HA sets VERSIOND_ROUTER_POOL_HOST (the fleet). Non-HA leaves it unset and
# the h2 hop goes straight to versiond:8080. The router hop is the router's
# :8081 (ROUTER_RPC_PORT, see above); the router routes by path, so the
# same twins also serve the HTTP/1.1 fallback that arrives on :8080.
# The data connection stays proto h2. The check is HTTP/1.1 GET /readyz on
# the router admin port, the same question the JSON backends ask. Without
# check-proto h1 the probe would follow proto h2, and without a check at all
# HAProxy reports the server "no check", which the fleet drain does not match.
# The checks also prove the data dial itself. HA: after the admin readiness,
# the coarse pool requires HTTP 200 from /healthz on the router's :8081
# over HTTP/2 (a v5 router has no such listen), and
# each version twin asks /<version>/healthz over that dial. Non-HA asks
# versiond's own listen for /healthz over HTTP/2: every versiond with h2c
# forwards peer RPC, and answers 503 itself for a child without it.
#
# HTTP/1.1 carries peer RPC only while the hop behind this proxy has no
# HTTP/2 at all: a v5 router fleet (HA) or a v5 versiond (non-HA).
# RPC_H1_CLOSED is true outside that state, and a request with no HTTP/2
# server then gets 503 Unavailable. HA first hands such a request
# to any router with the :8081 listen (rpc_h2_routers), which applies the same
# rule to its versiond pool.
RPC_TLS_LIMITS_FILE=$(mktemp)
RPC_H2_CHECKS_FILE=$(mktemp)
RPC_H1_FALLBACK_FILE=$(mktemp)
if [ -n "${VERSIOND_ROUTER_POOL_HOST:-}" ]; then
    cat > "$RPC_H2_CHECKS_FILE" <<EOF
    option httpchk
    http-check connect port ${ROUTER_ADMIN_PORT} proto h1
    http-check send meth GET uri /readyz hdr Host ${ROUTER_POOL_HOST}
    http-check expect status 200
    http-check connect port ${ROUTER_RPC_PORT} proto h2
    http-check send meth GET uri /healthz hdr Host ${ROUTER_POOL_HOST}
    http-check expect status 200
EOF
    RPC_H2_SERVER="server-template router ${ROUTER_POOL_SLOTS} ${ROUTER_POOL_HOST}:${ROUTER_RPC_PORT} proto h2 check inter 1s fall 1 rise 2 check-proto h1 resolvers docker init-addr none init-state fully-down hash-key addr"
    RPC_LEGACY_DEFAULT=versiond_router_coarse
    RPC_H1_VERSION_ROUTE="use_backend %[var(txn.ver),map_str(${VERSION_MAP})] if !versionless_request { var(txn.ver),map_str(${VERSION_MAP}) -m found }"
    # Reached only when rpc_h2_routers is empty too. rpc_h2_routers has rise 1
    # and the JSON coarse pool rise 2 on the same admin check, so a v6 router
    # joins rpc_h2_routers before the JSON pool could open HTTP/1.1.
    RPC_H1_CLOSED='!{ nbsrv(versiond_router_coarse) gt 0 }'
    cat > "$RPC_H1_FALLBACK_FILE" <<EOF
# HA peer RPC falls back to the JSON pools of the same router fleet.
#
# Routers that have the :8081 listen, ready or not. A request whose own pool
# has no ready server goes here over HTTP/2, and the router answers it, from
# its bounded HTTP/1.1 hop to a v5 versiond or with 503.
backend rpc_h2_routers
    balance hash var(txn.hashkey)
    hash-type consistent
    option httpchk
    http-check connect port ${ROUTER_ADMIN_PORT} proto h1
    http-check send meth GET uri /readyz hdr Host ${ROUTER_POOL_HOST}
    http-check expect status 200
    http-check connect port ${ROUTER_RPC_PORT} proto h2
    http-check send meth GET uri /healthz hdr Host ${ROUTER_POOL_HOST}
    http-check expect rstatus ^(200|503)\$
    http-reuse safe
    option redispatch 1
    retry-on conn-failure empty-response 502
    retries 2
    http-request disable-l7-retry if !METH_GET !METH_HEAD !METH_OPTIONS
    server-template router ${ROUTER_POOL_SLOTS} ${ROUTER_POOL_HOST}:${ROUTER_RPC_PORT} proto h2 check inter 1s fall 1 rise 1 check-proto h1 resolvers docker init-addr none init-state fully-down hash-key addr
EOF
else
    cat > "$RPC_H2_CHECKS_FILE" <<EOF
    option httpchk
    http-check connect port ${RPC_H2_VERSIOND_PORT} proto h2
    http-check send meth GET uri /healthz hdr Host ${RPC_H2_VERSIOND_HOST}
    http-check expect status 200
EOF
    RPC_H2_SERVER="server versiond ${RPC_H2_VERSIOND_HOST}:${RPC_H2_VERSIOND_PORT} proto h2 check inter 1s fall 1 rise 1 resolvers docker init-addr none init-state fully-down"
    RPC_LEGACY_DEFAULT=rpc_versiond_h1
    # The version map's JSON backends address the router fleet. This host does
    # not run one. versiond selects the child from the path.
    RPC_H1_VERSION_ROUTE="# Non-HA HTTP/1.1 peer RPC is Connect to versiond."
    RPC_H1_CLOSED='!{ nbsrv(rpc_h1_only) gt 0 }'
    cat > "$RPC_H1_FALLBACK_FILE" <<EOF
# Non-HA peer RPC when versiond does not take HTTP/2: Connect over HTTP/1.1
# to the same versiond, which forwards /rpc/ to the child as nginx would.
backend rpc_versiond_h1
    http-reuse safe
    option redispatch 1
    retries 2
    http-request disable-l7-retry if !METH_GET !METH_HEAD !METH_OPTIONS
    server versiond ${RPC_H2_VERSIOND_HOST}:${RPC_H2_VERSIOND_PORT} resolvers docker init-addr none

# Up only while versiond answers the HTTP/2 client preface with an HTTP/1.x
# status line, which a listen without h2c does. An h2c listen answers with a
# SETTINGS frame and this check fails, so the fallback stays closed.
backend rpc_h1_only
    timeout check 1s
    option tcp-check
    tcp-check connect
    tcp-check send-binary 505249202a20485454502f322e300d0a0d0a534d0d0a0d0a
    tcp-check expect rstring ^HTTP/1\.[01][[:space:]]
    server versiond ${RPC_H2_VERSIOND_HOST}:${RPC_H2_VERSIOND_PORT} check inter 1s fall 1 rise 1 resolvers docker init-addr none init-state fully-down
EOF
fi

PUBLIC_HTTP_RPC_GUARD='# Plain HTTP is enabled.'
if [ "$NGINX_MODE" = https ]; then
    PUBLIC_HTTP_RPC_GUARD='tcp-request connection reject'
fi

# The policy workers request the first certificate and repair a broken one, but only after they resolve this container's network alias, so a pair that does not render must not stop the start. See README.md, "Peer RPC compatibility and admission".
RPC_TLS_MODE=$NGINX_MODE
if [ "$NGINX_MODE" != http ] && [ -z "$RENDER_ONLY" ] && ! PROXY_ROUTER_RENDER_ONLY=true "$0"; then
    echo "proxy-router: no usable certificate pair in $RPC_H2_CERT_DIR yet; starting without peer RPC on :443" >&2
    RPC_TLS_MODE=pending
fi

case "$RPC_TLS_MODE" in
    https | both)
        cert="$RPC_H2_CERT_DIR/cert.pem"
        key="$RPC_H2_CERT_DIR/private.key"
        if [ ! -f "$cert" ] || [ ! -f "$key" ]; then
            echo "proxy-router: HTTPS InferenceUrl requires SSL_CERT_SOURCE cert.pem and private.key for peer RPC on :443 (looked in $RPC_H2_CERT_DIR)" >&2
            exit 1
        fi
        # nginx renewal later replaces cert.pem and private.key. watch_rpc_h2_cert
        # rebuilds this PEM and commits it on the admin socket.
        write_rpc_h2_pem "$cert" "$key" "$RPC_H2_PEM"
        # TLS terminates here with nginx's cert. The listener negotiates only
        # the peer-RPC ALPN token, and proto h2 runs HTTP/2 on it; h2 itself
        # is never offered, so a browser's ClientHello cannot land here.
        RPC_TLS_BIND="bind abns@rpc_tls accept-proxy ssl crt ${RPC_H2_PEM} alpn ${RPC_ALPN} proto h2"
        PUBLIC_HTTPS_RPC_ROUTE="use_backend rpc_tls_in if peer_rpc_tls"
        PUBLIC_HTTPS_RPC_LIMITS="    tcp-request content track-sc0 src,ipmask(32,64) table rpc_h2 if peer_rpc_tls
    tcp-request content reject if peer_rpc_tls { sc_conn_cur(0) gt $RPC_H2_MAX_CONNS_PER_SRC }
    tcp-request content reject if peer_rpc_tls { sc_conn_rate(0) gt 200 }"
        ;;
    *)
        PUBLIC_HTTPS_RPC_LIMITS='# No TLS RPC accounting without a peer-RPC TLS listener.'
        RPC_TLS_BIND='# NGINX_MODE=http, or no usable certificate yet: :443 carries no peer RPC.'
        PUBLIC_HTTPS_RPC_ROUTE='# No TLS peer-RPC listener.'
        ;;
esac

case "$ROUTER_HEALTH_CONTRACT" in
    auto)
        if [ -n "$CATALOG_URL" ]; then
            ROUTER_HEALTH_CONTRACT=readyz
        else
            ROUTER_HEALTH_CONTRACT=legacy
        fi
        ;;
    legacy | readyz) ;;
    *)
        echo "proxy-router: VERSIOND_ROUTER_HEALTH_CONTRACT must be auto, legacy, or readyz" >&2
        exit 1
        ;;
esac

safe_id() {
    printf '%s_%s' \
        "$(printf '%s' "$1" | tr -c 'A-Za-z0-9_' '_')" \
        "$(printf '%s' "$1" | sha256sum | cut -c1-8)"
}

validate_static_version() {
    case "$1" in
        *[/?#%]* | *[[:space:]]* | *\\* | *\"* | *\'*)
            echo "proxy-router: version '$1' cannot be routed as a literal path segment" >&2
            exit 1
            ;;
        . | ..)
            echo "proxy-router: version '$1' is not a safe path segment" >&2
            exit 1
            ;;
    esac
}

backend_name() {
    case "$1" in
        [A-Za-z0-9]*[!A-Za-z0-9._-]* | [!A-Za-z0-9]*)
            printf 'versiond_routers_%s' "$(safe_id "$1")"
            ;;
        *) printf 'versiond_routers_%s' "$1" ;;
    esac
}

BACKENDS_FILE=$(mktemp)
ADMIN_RULES_FILE=$(mktemp)
VERSION_READY_RULES_FILE=$(mktemp)
RPC_H2_RULES_FILE=$(mktemp)
STATIC_VERSIONS_FILE=$(mktemp)
CACHED_VERSIONS_FILE=$(mktemp)
CACHED_DYNAMIC_VERSIONS_FILE=$(mktemp)
CATALOG_PROXY_FILE=$(mktemp)
trap 'rm -f "$RPC_TLS_LIMITS_FILE" "$BACKENDS_FILE" "$ADMIN_RULES_FILE" "$VERSION_READY_RULES_FILE" "$RPC_H2_RULES_FILE" "$RPC_H2_CHECKS_FILE" "$RPC_H1_FALLBACK_FILE" "$STATIC_VERSIONS_FILE" "$CACHED_VERSIONS_FILE" "$CACHED_DYNAMIC_VERSIONS_FILE" "$CATALOG_PROXY_FILE"' EXIT
if [ -n "$CATALOG_BIND_HOST" ]; then
    cat > "$CATALOG_PROXY_FILE" <<EOF
frontend routing_catalog
    option httplog
    bind ${CATALOG_BIND_ADDRESS}:${CATALOG_PROXY_PORT}
    http-request return status 405 content-type text/plain string "method not allowed\\n" unless METH_GET
    http-request return status 404 content-type text/plain string "not found\\n" unless { path /versions }
    default_backend routing_catalog_api

backend routing_catalog_api
    option httpchk
    http-check send meth GET uri /versions
    http-check expect status 200
    server catalog ${CATALOG_UPSTREAM_HOST}:${CATALOG_UPSTREAM_PORT} check resolvers docker init-addr none
EOF
else
    printf '%s\n' '# Read-only routing catalog bridge is disabled.' > "$CATALOG_PROXY_FILE"
fi
: > "$VERSION_MAP"
: > "$SLOT_MAP"
: > "$BACKENDS_FILE"
: > "$VERSION_READY_RULES_FILE"
printf '%s\n%s\n' "${VERSIOND_NON_HA_VERSIONS:-}" "${VERSIOND_VERSIONS:-}" \
    | tr ',;[:space:]' '\n' > "$STATIC_VERSIONS_FILE"
: > "$CACHED_VERSIONS_FILE"
if [ -n "$CATALOG_URL" ] && [ -f "$CATALOG_CACHE_FILE" ]; then
    cache_status=0
    "$CATALOG_CACHE_BIN" read "$CATALOG_CACHE_FILE" "$CATALOG_CACHE_MAX_AGE" \
        > "$CACHED_VERSIONS_FILE" || cache_status=$?
    case "$cache_status" in
        0) echo "proxy-router: loaded the fresh routing catalog cache" >&2 ;;
        2)
            echo "proxy-router: loaded stale accepted routes; waiting for a fresh catalog" >&2
            ;;
        *)
            echo "proxy-router: ignoring invalid routing catalog cache" >&2
            : > "$CACHED_VERSIONS_FILE"
            ;;
    esac
fi

render_router_backend() {
    backend=$1
    data_check=$2
    ready_check=$3
    server_state=$4
    retry_on='retry-on conn-failure empty-response 502'
    if [ "$backend" = versiond_router_coarse ]; then
        retry_on="$retry_on 404"
    fi
    if [ "$ROUTER_HEALTH_CONTRACT" = readyz ]; then
        ready_connect="http-check connect port $ROUTER_ADMIN_PORT"
        ready_expect='http-check expect status 200'
    else
        ready_connect='# Legacy router readiness is its data-path health check.'
        ready_check='# No separate readiness listener in the legacy router.'
        ready_expect='# End of the legacy health-check sequence.'
    fi
    sed \
        -e "s|\${BACKEND_NAME}|$backend|g" \
        -e "s|\${DATA_CHECK_SEND}|$data_check|g" \
        -e "s|\${READY_CHECK_CONNECT}|$ready_connect|g" \
        -e "s|\${READY_CHECK_SEND}|$ready_check|g" \
        -e "s|\${READY_CHECK_EXPECT}|$ready_expect|g" \
        -e "s|\${ROUTER_POOL_SLOTS}|$ROUTER_POOL_SLOTS|g" \
        -e "s|\${ROUTER_POOL_HOST}|$ROUTER_POOL_HOST|g" \
        -e "s|\${ROUTER_PORT}|$ROUTER_PORT|g" \
        -e "s|\${ROUTER_ADMIN_PORT}|$ROUTER_ADMIN_PORT|g" \
        -e "s|\${RETRY_ON}|$retry_on|g" \
        -e "s|\${SERVER_STATE}|$server_state|g" \
        "$BACKEND_TEMPLATE" >> "$BACKENDS_FILE"
}

# The catalog reconciler enables ${backend}_rpc beside the JSON backend. The
# twin is the peer-RPC pool for that same version: proto h2 to the router,
# readiness still /readyz?version= over HTTP/1.1.
render_rpc_backend() {
    [ -n "${VERSIOND_ROUTER_POOL_HOST:-}" ] || return 0
    backend=$1
    ready_check=$2
    server_state=$3
    data_check=$4
    sed \
        -e "s|\${BACKEND_NAME}|${backend}_rpc|g" \
        -e "s|\${READY_CHECK_SEND}|$ready_check|g" \
        -e "s|\${DATA_CHECK_SEND}|$data_check|g" \
        -e "s|\${ROUTER_POOL_SLOTS}|$ROUTER_POOL_SLOTS|g" \
        -e "s|\${ROUTER_POOL_HOST}|$ROUTER_POOL_HOST|g" \
        -e "s|\${ROUTER_ADMIN_PORT}|$ROUTER_ADMIN_PORT|g" \
        -e "s|\${ROUTER_RPC_PORT}|$ROUTER_RPC_PORT|g" \
        -e "s|\${SERVER_STATE}|$server_state|g" \
        "$RPC_BACKEND_TEMPLATE" >> "$BACKENDS_FILE"
}

render_router_backend versiond_router_coarse \
    "http-check send meth GET uri /healthz hdr Host $ROUTER_POOL_HOST" \
    "http-check send meth GET uri /readyz hdr Host $ROUTER_POOL_HOST" ''

declare_version() {
        version=$1
        [ -n "$version" ] || return 0
        validate_static_version "$version"
        if awk -v v="$version" '$1 "" == v "" { found = 1 } END { exit !found }' "$VERSION_MAP"; then
            echo "proxy-router: version '$version' is declared more than once" >&2
            exit 1
        fi
        backend=$(backend_name "$version")
        encoded=$(router_urlencode "$version")
        printf '%s %s\n' "$version" "$backend" >> "$VERSION_MAP"
        render_router_backend "$backend" \
            "http-check send meth GET uri /$encoded/healthz hdr Host $ROUTER_POOL_HOST" \
            "http-check send meth GET uri /readyz?version=$encoded hdr Host $ROUTER_POOL_HOST" ''
        render_rpc_backend "$backend" \
            "http-check send meth GET uri /readyz?version=$encoded hdr Host $ROUTER_POOL_HOST" '' \
            "http-check send meth GET uri /$encoded/healthz hdr Host $ROUTER_POOL_HOST"
        printf '%s\n' \
            "    http-request return status 200 content-type text/plain string \"ready\\n\" if { path /readyz } { var(txn.ready_ver),map_str($VERSION_MAP) -m str $backend } { nbsrv($backend) gt 0 }" \
            "    http-request return status 503 content-type text/plain string \"not ready\\n\" if { path /readyz } { var(txn.ready_ver),map_str($VERSION_MAP) -m str $backend }" \
            >> "$VERSION_READY_RULES_FILE"
}

while IFS= read -r version; do
    [ -n "$version" ] || continue
    declare_version "$version"
done < "$STATIC_VERSIONS_FILE"

# Keep learned names in the bounded dynamic-slot namespace across restarts.
# Promoting them to static backends here would silently reset capacity usage.
: > "$CACHED_DYNAMIC_VERSIONS_FILE"
while IFS= read -r version; do
    [ -n "$version" ] || continue
    if awk -v v="$version" '$1 "" == v "" { found = 1 } END { exit !found }' "$VERSION_MAP"; then
        continue
    fi
    printf '%s\n' "$version" >> "$CACHED_DYNAMIC_VERSIONS_FILE"
done < "$CACHED_VERSIONS_FILE"
cached_dynamic_count=$(wc -l < "$CACHED_DYNAMIC_VERSIONS_FILE")
if [ "$cached_dynamic_count" -gt "$VERSION_CAPACITY" ]; then
    echo "proxy-router: preserving $cached_dynamic_count cached dynamic routes" >&2
    echo "  above configured minimum capacity $VERSION_CAPACITY" >&2
    VERSION_CAPACITY=$cached_dynamic_count
fi

index=1
while [ "$index" -le "$VERSION_CAPACITY" ]; do
    backend="versiond_routers_dynamic_$index"
    cached_version=$(sed -n "${index}p" "$CACHED_DYNAMIC_VERSIONS_FILE")
    server_state=disabled
    if [ -n "$cached_version" ]; then
        encoded=$(router_urlencode "$cached_version")
        printf '%s %s\n' "$backend" "$encoded" >> "$SLOT_MAP"
        printf '%s %s\n' "$cached_version" "$backend" >> "$VERSION_MAP"
        server_state=
    else
        printf '%s %s\n' "$backend" __unassigned__ >> "$SLOT_MAP"
    fi
    render_router_backend "$backend" \
        "http-check send meth GET uri-lf /%[be_name,map($SLOT_MAP)]/healthz hdr Host $ROUTER_POOL_HOST" \
        "http-check send meth GET uri-lf /readyz?version=%[be_name,map($SLOT_MAP)] hdr Host $ROUTER_POOL_HOST" \
        "$server_state"
    render_rpc_backend "$backend" \
        "http-check send meth GET uri-lf /readyz?version=%[be_name,regsub(_rpc\$,),map($SLOT_MAP)] hdr Host $ROUTER_POOL_HOST" \
        "$server_state" \
        "http-check send meth GET uri-lf /%[be_name,regsub(_rpc\$,),map($SLOT_MAP)]/healthz hdr Host $ROUTER_POOL_HOST"
    printf '%s\n' \
        "    http-request return status 200 content-type text/plain string \"ready\\n\" if { path /readyz } { var(txn.ready_ver),map_str($VERSION_MAP) -m str $backend } { nbsrv($backend) gt 0 }" \
        "    http-request return status 503 content-type text/plain string \"not ready\\n\" if { path /readyz } { var(txn.ready_ver),map_str($VERSION_MAP) -m str $backend }" \
        >> "$VERSION_READY_RULES_FILE"
    index=$((index + 1))
done

if [ -n "$CATALOG_URL" ]; then
    UNDECLARED_VERSION_GUARD="http-request return status 503 content-type \"text/plain\" string \"version-is-not-in-governance-catalog\" if { var(txn.ver) -m reg . } !versionless_request !{ var(txn.ver),map_str($VERSION_MAP) -m found }"
    DYNAMIC_READY_GUARD="http-request return status 503 content-type \"text/plain\" string \"version-is-not-declared-or-ready\" if { path /readyz } { url_param(version) -m found } !{ var(txn.ready_ver),map_str($VERSION_MAP) -m found }"
elif [ -s "$VERSION_MAP" ]; then
    UNDECLARED_VERSION_GUARD="http-request return status 503 content-type \"text/plain\" string \"version-is-not-declared\" if { var(txn.ver) -m reg . } !versionless_request !{ var(txn.ver),map_str($VERSION_MAP) -m found }"
    DYNAMIC_READY_GUARD="http-request return status 503 content-type \"text/plain\" string \"version-is-not-declared-or-ready\" if { path /readyz } { url_param(version) -m found } !{ var(txn.ready_ver),map_str($VERSION_MAP) -m found }"
else
    UNDECLARED_VERSION_GUARD="# No version catalog: use the coarse router pool."
    DYNAMIC_READY_GUARD="# Dynamic version readiness is disabled."
fi

cat > "$RPC_H2_RULES_FILE" <<EOF
    http-request set-var(txn.rpc_backend) str(rpc_h2_upstream) if peer_rpc
EOF
if [ -n "${VERSIOND_ROUTER_POOL_HOST:-}" ]; then
    cat >> "$RPC_H2_RULES_FILE" <<EOF
    http-request set-var(txn.ver) var(txn.canonpath),field(2,/)
    acl versionless_request var(txn.canonpath) -m reg ^/(healthz|readyz|metrics)\$|^/stats(/|\$)|^/sessions/[^/]+/(diffs|mempool|signatures)\$
    $UNDECLARED_VERSION_GUARD
    http-request set-var(txn.rpc_backend) var(txn.ver),map_str(${VERSION_MAP}),concat(_rpc) if peer_rpc { var(txn.ver),map_str(${VERSION_MAP}) -m found }
EOF
fi
cat >> "$RPC_H2_RULES_FILE" <<'EOF'
    # Native gRPC cannot be translated into Connect by an HTTP/1 backend.
    http-request return status 200 errorfile /etc/haproxy/grpc-unavailable.http if peer_rpc is_native_grpc !{ var(txn.rpc_backend),nbsrv gt 0 }
EOF
if [ -n "${VERSIOND_ROUTER_POOL_HOST:-}" ]; then
    cat >> "$RPC_H2_RULES_FILE" <<'EOF'
    http-request set-var(txn.rpc_backend) str(rpc_h2_routers) if peer_rpc !{ var(txn.rpc_backend),nbsrv gt 0 }
EOF
fi
cat >> "$RPC_H2_RULES_FILE" <<EOF
    http-request return status 503 content-type application/json string '{"code":"unavailable","message":"peer RPC has no HTTP/2 upstream"}' hdr Retry-After 1 if peer_rpc !{ var(txn.rpc_backend),nbsrv gt 0 } $RPC_H1_CLOSED
    use_backend %[var(txn.rpc_backend)] if peer_rpc { var(txn.rpc_backend),nbsrv gt 0 }
    use_backend rpc_h1_fallback if peer_rpc
EOF

case "$NGINX_MODE" in
    http)
        cat > "$ADMIN_RULES_FILE" <<'EOF'
    http-request return status 200 content-type text/plain string "ready\n" if { path /readyz } !{ query -m found } { nbsrv(policy_http) gt 0 }
    http-request return status 503 content-type text/plain string "not ready\n" if { path /readyz } !{ query -m found }
EOF
        ;;
    https)
        cat > "$ADMIN_RULES_FILE" <<'EOF'
    http-request return status 200 content-type text/plain string "ready\n" if { path /readyz } !{ query -m found } { nbsrv(policy_https) gt 0 }
    http-request return status 503 content-type text/plain string "not ready\n" if { path /readyz } !{ query -m found }
EOF
        ;;
    both)
        cat > "$ADMIN_RULES_FILE" <<'EOF'
    http-request return status 200 content-type text/plain string "ready\n" if { path /readyz } !{ query -m found } { nbsrv(policy_http) gt 0 } { nbsrv(policy_https) gt 0 }
    http-request return status 503 content-type text/plain string "not ready\n" if { path /readyz } !{ query -m found }
EOF
        ;;
esac
cat >> "$ADMIN_RULES_FILE" <<'EOF'
    http-request return status 200 content-type text/plain string "ready\n" if { path /readyz } { query -m str component=versiond } { nbsrv(versiond_router_coarse) gt 0 }
    http-request return status 503 content-type text/plain string "not ready\n" if { path /readyz } { query -m str component=versiond }
EOF
cat "$VERSION_READY_RULES_FILE" >> "$ADMIN_RULES_FILE"

printf '%s\n' "$PUBLIC_HTTPS_RPC_LIMITS" > "$RPC_TLS_LIMITS_FILE"
sed \
    -e "s|\${POLICY_POOL_HOST}|$POLICY_POOL_HOST|g" \
    -e "s|\${POLICY_POOL_SLOTS}|$POLICY_POOL_SLOTS|g" \
    -e "s|\${VERSION_BACKEND_MAP}|$VERSION_MAP|g" \
    -e "s|\${UNDECLARED_VERSION_GUARD}|$UNDECLARED_VERSION_GUARD|g" \
    -e "s|\${DYNAMIC_READY_GUARD}|$DYNAMIC_READY_GUARD|g" \
    -e "s|\${VERSIOND_FRONTEND_PORT}|$VERSIOND_FRONTEND_PORT|g" \
    -e "s|\${POLICY_BIND_ADDRESS}|$POLICY_BIND_ADDRESS|g" \
    -e "s|\${METRICS_NETWORK_BIND}|$METRICS_NETWORK_BIND|g" \
    -e "s|\${ADMIN_PORT}|$ADMIN_PORT|g" \
    -e "s|\${MAX_CONNECTIONS}|$MAX_CONNECTIONS|g" \
    -e "s|\${CONNECT_TIMEOUT_SECONDS}|$CONNECT_TIMEOUT|g" \
    -e "s|\${STREAM_IDLE_SECONDS}|$STREAM_IDLE|g" \
    -e "s|\${PUBLIC_IDLE_SECONDS}|$PUBLIC_IDLE|g" \
    -e "s|\${DNS_RESOLVER}|$DNS_RESOLVER|g" \
    -e "s|\${PUBLIC_PROXY_ACL}|$PUBLIC_PROXY_ACL|g" \
    -e "s|\${PUBLIC_PROXY_EXPECT}|$PUBLIC_PROXY_EXPECT|g" \
    -e "s|\${PUBLIC_INSPECT_SECONDS}|$PUBLIC_INSPECT|g" \
    -e "s|\${RPC_ALPN}|$RPC_ALPN|g" \
    -e "s|\${PUBLIC_HTTP_RPC_GUARD}|$PUBLIC_HTTP_RPC_GUARD|g" \
    -e "s|\${PUBLIC_HTTPS_RPC_ROUTE}|$PUBLIC_HTTPS_RPC_ROUTE|g" \
    -e "s|\${RPC_TLS_BIND}|$RPC_TLS_BIND|g" \
    -e "s|\${RPC_H2_MAX_CONNS_PER_SRC}|$RPC_H2_MAX_CONNS_PER_SRC|g" \
    -e "s|\${RPC_H2_SERVER}|$RPC_H2_SERVER|g" \
    -e "s|\${RPC_LEGACY_DEFAULT}|$RPC_LEGACY_DEFAULT|g" \
    -e "s|\${RPC_H1_VERSION_ROUTE}|$RPC_H1_VERSION_ROUTE|g" \
    -e "s|\${RPC_FALLBACK_MAXCONN}|$RPC_FALLBACK_MAXCONN|g" \
    -e "s|\${RPC_FALLBACK_MAXQUEUE}|$RPC_FALLBACK_MAXQUEUE|g" \
    -e "s|\${RPC_FALLBACK_QUEUE_MS}|$RPC_FALLBACK_QUEUE_MS|g" \
    -e "/\${RPC_POLICY_RULES}/{
        r $RPC_POLICY_TEMPLATE
        d
    }" \
    -e "/\${PUBLIC_HTTPS_RPC_LIMITS}/{
        r $RPC_TLS_LIMITS_FILE
        d
    }" \
    -e "/\${RPC_H2_CHECKS}/{
        r $RPC_H2_CHECKS_FILE
        d
    }" \
    -e "/\${RPC_H1_FALLBACK_BACKEND}/{
        r $RPC_H1_FALLBACK_FILE
        d
    }" \
    -e "/\${RPC_H2_VERSION_RULES}/{
        r $RPC_H2_RULES_FILE
        d
    }" \
	-e "/\${CATALOG_PROXY_CONFIG}/{
		r $CATALOG_PROXY_FILE
		d
	}" \
    -e "/\${VERSIOND_ROUTER_BACKENDS}/{
        r $BACKENDS_FILE
        d
    }" \
    -e "/\${ADMIN_READY_RULES}/{
        r $ADMIN_RULES_FILE
        d
    }" \
    "$TEMPLATE" > "$OUT"

"$HAPROXY_BIN" -c -f "$OUT" >/dev/null

if [ -n "$RENDER_ONLY" ]; then
    exit 0
fi

run_catalog_reconciler() {
    while :; do
        status=0
        ROUTING_CATALOG_COMPONENT=proxy-router \
        ROUTING_CATALOG_URL="$CATALOG_URL" \
        ROUTING_CATALOG_RUNTIME_SOCKET=/var/run/haproxy/reconciler.sock \
        ROUTING_CATALOG_PROJECTION_MAP="$VERSION_MAP" \
        ROUTING_CATALOG_SLOT_MAP="$SLOT_MAP" \
        ROUTING_CATALOG_BACKEND_PREFIX=versiond_routers_dynamic_ \
        ROUTING_CATALOG_BACKEND_CAPACITY="$VERSION_CAPACITY" \
        ROUTING_CATALOG_SERVER_PREFIX=router \
        ROUTING_CATALOG_SERVER_CAPACITY="$ROUTER_POOL_SLOTS" \
        ROUTING_CATALOG_ACTIVATION_MIN_READY="$CATALOG_ACTIVATION_MIN_READY" \
        ROUTING_CATALOG_ALLOW_REMOVALS="$CATALOG_ALLOW_REMOVALS" \
        ROUTING_CATALOG_EXCLUDE="${VERSIOND_NON_HA_VERSIONS:-} ${VERSIOND_VERSIONS:-}" \
        ROUTING_CATALOG_POLL_SECONDS="$CATALOG_POLL" \
        ROUTING_CATALOG_FETCH_TIMEOUT_SECONDS="$CATALOG_FETCH_TIMEOUT" \
        ROUTING_CATALOG_MAX_BYTES="$CATALOG_MAX_BYTES" \
        ROUTING_CATALOG_RUNTIME_TIMEOUT_SECONDS="$CATALOG_RUNTIME_TIMEOUT" \
        ROUTING_CATALOG_CACHE_FILE="$CATALOG_CACHE_FILE" \
        ROUTING_CATALOG_CACHE_BIN="$CATALOG_CACHE_BIN" \
        ROUTING_CATALOG_CACHE_MAX_AGE_SECONDS="$CATALOG_CACHE_MAX_AGE" \
        ROUTING_CATALOG_STATUS_FILE="$CATALOG_STATUS_FILE" \
            /usr/local/lib/router-runtime/catalog-reconciler || status=$?
        echo "proxy-router: catalog reconciler exited with status $status; restarting" >&2
        sleep 1
    done
}

if [ -n "$CATALOG_URL" ]; then
    run_catalog_reconciler &
fi

case "$NGINX_MODE" in
    https | both)
        case "${DEVSHARD_RPC_H2_CERT_POLL_SECONDS:-30}" in
            ''|*[!0-9]*|0)
                echo "proxy-router: DEVSHARD_RPC_H2_CERT_POLL_SECONDS must be a positive integer" >&2
                exit 1
                ;;
        esac
        # The watcher takes the socket as the sign that HAProxy is up; one left by the previous run would let it render over the config HAProxy is still reading.
        rm -f "${PROXY_ROUTER_ADMIN_SOCKET:-/var/run/haproxy/reconciler.sock}"
        watch_rpc_h2_cert &
        ;;
esac

exec "$HAPROXY_BIN" -W -db -f "$OUT"
