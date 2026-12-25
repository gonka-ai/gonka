# deploy/join

Docker Compose deployment for a host joining the Gonka network. Hosts run
Compose and the scripts below from this directory, so the files at the top
level keep their names and location.

## Configuration

| File | Purpose |
|---|---|
| `config.env.template` | Host settings. Copy to `config.env` and `source` it before every Compose command. |
| `config.devshard.env.template` | Settings for the standalone devshard gateway. |
| `pool-postgres.env.template` | Reference PostgreSQL connection for `update-devshard.sh --check-storage`. |
| `versiond-endpoints.example.json` | Example of the file named by `VERSIOND_POOL_ENDPOINTS_FILE`. |
| `node-config.json` | Default MLNode list, mounted through `NODE_CONFIG`. |
| `node-configs/node-config-<model>-<gpu>[-<profile>].json` | MLNode presets per model, GPU and PoC profile. See [docs/mlnode-configs.md](../../docs/mlnode-configs.md). |
| `nginx.conf` | Config of the `inference` nginx in `docker-compose.mlnode.yml`. |

## Compose files

| File | Adds |
|---|---|
| `docker-compose.yml` | Network node: `tmkms`, `node`, `api`, `edge-api`, `versiond`, `bridge`, proxy, `explorer`. |
| `docker-compose.mlnode.yml` | MLNode and its nginx front. |
| `docker-compose.postgres.yml` | PostgreSQL for off-chain payloads, with backups. |
| `docker-compose.observability.yml` | Jaeger, Prometheus, Loki, Promtail, cAdvisor, Grafana. Configs are in `observability/`. |
| `docker-compose.edge-api-multi.yml` | Overlay: three `edge-api` instances behind a router. |
| `docker-compose.versiond.yml` | Overlay: HA devshard with `devshard-postgres` and `versiond2`. |
| `docker-compose.versiond3.yml` | Overlay: a third local `versiond` replica. |
| `docker-compose.versiond-external-postgres.yml` | Overlay: managed PostgreSQL instead of the bundled one. |
| `docker-compose.versiond-postgres-recovery.yml` | Overlay: temporary recovery of a detached v4 PostgreSQL volume. |
| `docker-compose.private-endpoints.yml` | Overlay: publishes chain, node manager and PostgreSQL ports on the private interface for remote `versiond` hosts. |
| `docker-compose.versiond-remote.yml` | Standalone: one `versiond` on a machine other than the network node. |
| `docker-compose.devshard-gateway.yml` | Standalone: devshard gateway. |
| `versiond-router-slot/` | Compose model of one router slot. Used by `versiond-router-fleet.sh`, not by hand. |

HA setup: [docs/devshard-host-ha-setup.md](../../docs/devshard-host-ha-setup.md).

## Scripts

| File | Purpose |
|---|---|
| `update-devshard.sh` | Host updater for the devshard services. Run after checking out a release. |
| `versiond-router-fleet.sh` | Manages the `versiond-router` slots. |
| `devshard-postgres-entrypoint.sh` | Entrypoint of the bundled `devshard-postgres`. |
| `devshard-postgres-migration-preflight.sh` | Preflight for the v4 PostgreSQL volume migration. |
| `deployment-lock.sh`, `updater-rollback.sh`, `versiond-storage-check.sh`, `updater-container-state.py` | Helpers used by the scripts above. Not run directly. |

## Tests

`tests/` holds the tests for the scripts and Compose files, with fixtures in
`tests/testdata/`. They run in CI (`.github/workflows/verify.yml`,
`.github/workflows/join-postgres-upgrade.yml`) and from `versiond-router/Makefile`.
