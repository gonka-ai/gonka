#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

export DEVSHARD_POSTGRES_PASSWORD=test
export VERSIOND_ROUTER_SLOT=0
export VERSIOND_ROUTER_METRICS_NETWORK=join_default

docker compose --project-directory "$script_dir" \
    -f "$script_dir/docker-compose.yml" \
    -f "$script_dir/docker-compose.versiond.yml" \
    config --format json >"$tmpdir/main.json"
docker compose --project-directory "$script_dir" \
    --project-name gonka-versiond-router-test \
    -f "$script_dir/versiond-router-slot/docker-compose.yml" \
    config --format json >"$tmpdir/slot.json"
VERSIOND_ROUTER_IMAGE=example.invalid/versiond-router:test \
VERSIOND_POOL_HOST=custom-versiond-pool \
VERSIOND_ROUTING_CATALOG_URL=http://catalog.example.test/versions \
    docker compose --project-directory "$script_dir" \
    --project-name gonka-versiond-router-test \
    -f "$script_dir/versiond-router-slot/docker-compose.yml" \
    config --format json >"$tmpdir/slot-overrides.json"
# The fleet hands the endpoint list to a slot generation as an environment
# value with its SHA-256; nothing is bind-mounted.
VERSIOND_POOL_ENDPOINTS='[{"id":"a","host":"10.20.0.11"}]' \
VERSIOND_POOL_ENDPOINTS_SHA256=0123456789abcdef \
    docker compose --project-directory "$script_dir" \
    --project-name gonka-versiond-router-test \
    -f "$script_dir/versiond-router-slot/docker-compose.yml" \
    -f "$script_dir/versiond-router-slot/docker-compose.endpoints.yml" \
    config --format json >"$tmpdir/slot-endpoints.json"

jq -e '
  (.services | has("versiond-router") | not) and
  (.services.proxy.environment.VERSIOND_ROUTER_POOL_HOST == "versiond-router-fleet") and
  (.services.proxy.environment.VERSIOND_ROUTER_FLEET_CAPACITY == "16") and
  (.services.proxy.environment.PROXY_ROUTER_ACTIVATION_MIN_READY == "2") and
  (.services.proxy.environment.VERSIOND_ROUTING_CATALOG_URL ==
    "http://api:9100/versions") and
  (.services.proxy.networks | has("versiond-router-front")) and
  (.services.proxy.networks | has("versiond-router-back")) and
  (.services.versiond.environment | has("DEVSHARD_RPC_H2_PORT") | not) and
  (.services.versiond2.environment | has("DEVSHARD_RPC_H2_PORT") | not) and
  (.services.proxy.environment | has("DEVSHARD_RPC_H2_ROUTER_PORT") | not) and
  (.services.proxy.environment | has("DEVSHARD_RPC_H2_PORT") | not) and
  ([.services.proxy.ports[] | select(.target == 9443)] | length == 0) and
  (.services.versiond.networks["versiond-router-back"].aliases | index("versiond-pool")) and
  (.networks["versiond-router-front"].external == true) and
  (.networks["versiond-router-back"].external == true)
' "$tmpdir/main.json" >/dev/null

jq -e '
  (.services.router.labels["ai.gonka.component"] == "versiond-router") and
  (.services.router.environment.VERSIOND_POOL_HOST == "versiond-pool") and
  (.services.router.networks.front.aliases | index("versiond-router-fleet")) and
  (.services.router.environment.VERSIOND_ROUTING_CATALOG_URL ==
    "http://versiond-routing-oracle:9100/versions") and
  (.services.router.networks.metrics.aliases | index("versiond-router-metrics")) and
  (.services.router.stop_signal == "SIGUSR1") and
  (.services.router.volumes | length == 1) and
  (.networks.front.external == true) and
  (.networks.back.external == true) and
  (.networks.metrics.external == true)
' "$tmpdir/slot.json" >/dev/null

jq -e '
  (.services.router.image == "example.invalid/versiond-router:test") and
  (.services.router.environment.VERSIOND_POOL_HOST == "custom-versiond-pool") and
  (.services.router.environment.VERSIOND_ROUTING_CATALOG_URL ==
    "http://catalog.example.test/versions")
' "$tmpdir/slot-overrides.json" >/dev/null

jq -e '
  (.services.router.environment.VERSIOND_POOL_ENDPOINTS ==
    "[{\"id\":\"a\",\"host\":\"10.20.0.11\"}]") and
  (.services.router.environment.VERSIOND_POOL_ENDPOINTS_SHA256 == "0123456789abcdef") and
  (.services.router.environment.VERSIOND_HOSTS == "") and
  (.services.router.environment | has("VERSIOND_POOL_ENDPOINTS_FILE") | not) and
  ([.services.router.volumes[] | select(.type == "bind")] | length == 0) and
  (.services.router.volumes | length == 1)
' "$tmpdir/slot-endpoints.json" >/dev/null

docker compose --project-directory "$script_dir" \
    -f "$script_dir/docker-compose.yml" -f "$script_dir/docker-compose.observability.yml" \
    config --format json >"$tmpdir/observability.json"
jq -e '
  .configs["versiond-router-scrape"].content == "scrape_configs: []" and
  any(.services.prometheus.configs[]; .source == "versiond-router-scrape" and
    .target == "/etc/prometheus/versiond-router.yml")
' "$tmpdir/observability.json" >/dev/null

docker compose --project-directory "$script_dir" \
    -f "$script_dir/docker-compose.yml" -f "$script_dir/docker-compose.versiond.yml" \
    -f "$script_dir/docker-compose.observability.yml" config --format json |
    jq -er '.configs["versiond-router-scrape"].content' >"$tmpdir/router-scrape.yml"
grep -q -- '- versiond-router-metrics' "$tmpdir/router-scrape.yml"
grep -q 'port: 8405' "$tmpdir/router-scrape.yml"

# Children inherit versiond's environment. Base (non-HA) and a remote HA host
# Peer RPC shares the public ports: no separate port is published or passed.
docker compose --project-directory "$script_dir" \
    -f "$script_dir/docker-compose.yml" \
    config --format json >"$tmpdir/base.json"
jq -e '
  (.services.versiond.environment | has("DEVSHARD_RPC_H2_PORT") | not) and
  ([.services.proxy.ports[] | .target] == [80, 443])
' "$tmpdir/base.json" >/dev/null

NETWORK_NODE_PRIVATE_IP=10.0.0.2 \
VERSIOND_BIND_IP=10.0.0.3 \
KEY_NAME=test \
DEVSHARD_POSTGRES_PASSWORD=test \
    docker compose --project-directory "$script_dir" \
    -f "$script_dir/docker-compose.versiond-remote.yml" \
    config --format json >"$tmpdir/remote.json"
jq -e '
  (.services.versiond.environment | has("DEVSHARD_RPC_H2_PORT") | not)
' "$tmpdir/remote.json" >/dev/null

printf 'DEVSHARD_PORT=8080\n' >"$tmpdir/gateway.env"
DEVSHARD_ENV_FILE="$tmpdir/gateway.env" \
    docker compose --project-directory "$script_dir" \
    -f "$script_dir/docker-compose.devshard-gateway.yml" \
    config --format json >"$tmpdir/gateway.json"
jq -e '
  (.services["devshard-gateway"].environment | has("DEVSHARD_RPC_H2_PORT") | not)
' "$tmpdir/gateway.json" >/dev/null

echo "versiond-compose-config_test: ok"
