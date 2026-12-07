# Gonka testnet — host join guide

Use this document to bring up a new host from scratch and join **gonka-testnet**: sync the chain via state sync, register as a participant, and serve inference.

## Quick links


| Resource                   | URL                                                                                                                     |
| -------------------------- | ----------------------------------------------------------------------------------------------------------------------- |
| Validator dashboard (seed) | [http://xj7-5.s.filfox.io:19242/](http://xj7-5.s.filfox.io:19242/)                                                      |
| Chain binary (on-chain)    | [inferenced v0.2.17-testnet-6](https://github.com/product-science/race-releases/releases/tag/release%2Fv0.2.17-testnet-6) |
| CLI for keygen (off-chain) | [inferenced v0.2.16-post1](https://github.com/gonka-ai/gonka/releases/tag/release%2Fv0.2.16-post1)                      |
| Official quickstart        | [https://gonka.ai/docs/host/quickstart/](https://gonka.ai/docs/host/quickstart/)                                        |




## Prerequisites

- Linux host with **Docker** (and NVIDIA stack if you run `mlnode`)
- Public **P2P** and **API** endpoints reachable from the internet
- Ports mapped per your `PUBLIC_URL` / `P2P_EXTERNAL_ADDRESS` (example below uses `19250` / `19249`)

Set these shell variables when querying the seed:

```bash
export NODE_RPC=http://xj7-5.s.filfox.io:19242/chain-rpc/
export NODE=http://xj7-5.s.filfox.io:19242/
```



### Genesis and chain status

```bash
curl -sS "$NODE_RPC/status" | jq '.result.sync_info | {catching_up, latest_block_height}'
```



### Supported models on testnet

List models currently accepted by governance:

```bash
curl -sS "$NODE/v1/governance/models" | jq
```

Example models (VRAM is approximate minimum; confirm live list with the curl above):


| Model ID                      | VRAM (GB) | Notes                        |
| ----------------------------- | --------- | ---------------------------- |
| `Qwen/Qwen2.5-7B-Instruct`    | 24        | tool-calling / Hermes parser |
| `Qwen/Qwen3-4B-Instruct-2507` | 24        | tool-calling / Hermes parser |
| `MiniMaxAI/MiniMax-M2.7`      | 320       | large context                |
| `moonshotai/Kimi-K2.6`        | 720       | large context                |


Pick a model that fits your GPU memory and configure it in `node-config.json` (see step 4).

---




## Step-by-step



### 1. Download CLI v0.2.16 (key creation)

On your host where you generate keys (local machine or our linux host), download **inferenced v0.2.16** from:

[https://github.com/gonka-ai/gonka/releases/tag/release%2Fv0.2.16-post1](https://github.com/gonka-ai/gonka/releases/tag/release%2Fv0.2.16-post1)

Follow [Create account key](https://gonka.ai/docs/host/quickstart/#local-machine-create-account-key) to create your **cold account key** (pick any keyring name, e.g. `my-account`). Save:

- `ACCOUNT_PUBKEY` (base64 public key from `inferenced keys show <cold-key-name> --pubkey`)
- `KEYRING_PASSWORD` (for the cold key — you will reuse this on the server for the warm key in step 13)
- The cold key address (`gonka1…`) — **must be funded before registration** (step 13). HTTP registration (`POST /v1/participants`) is deprecated; the participant is registered on-chain by a tx signed with this key, and the same balance later pays DAPI fees via feegrant

**Keep the cold key offline.** Do **not** import it into the API container. Step 13 creates a **separate warm ML operational key** (`KEY_NAME` in `config.env`); its pubkey will **not** match `ACCOUNT_PUBKEY` — that is expected.

### 2. Clone the deploy branch

```bash
git clone https://github.com/gonka-ai/gonka.git
cd gonka/deploy/join
```

#### 2.1 Switch TMKMS to the testnet image

The `docker-compose.yml` on `main` pins the mainnet TMKMS image (`tmkms-softsign-with-keygen:0.2.16`). On testnet, replace it with the testnet build from `testnet/main` before you pull images:

```bash
sed -i 's|ghcr.io/product-science/tmkms-softsign-with-keygen:[^[:space:]]*|ghcr.io/product-science/tmkms-softsign-with-keygen:0.2.11-testnet|' docker-compose.yml

grep -n 'tmkms-softsign' docker-compose.yml
# expect: image: ghcr.io/product-science/tmkms-softsign-with-keygen:0.2.11-testnet
```



### 3. Create `config.env`

You can use a template from [quickstart](https://gonka.ai/docs/host/quickstart/#local-machine-create-account-key) and replace placeholders with your values.

For the testnet variables use the information below (seed host `xj7-5.s.filfox.io`, API/RPC published as `:19242`, P2P as `:19241`):

```bash
# Warm ML operational key name (created on the server in step 13 — not the offline cold key).
export KEY_NAME="new-joiner-18215"
export KEYRING_PASSWORD="12345678"
export API_PORT="8000"
# Must be unique on chain — query the seed before choosing a port:
# curl -sS "${NODE}v1/participants" | jq '.participants[] | select(.url | contains("<your-domain-url>"))'
export PUBLIC_URL="http://xj7-5.s.filfox.io:19250"
export P2P_EXTERNAL_ADDRESS="tcp://xj7-5.s.filfox.io:19249"
export ACCOUNT_PUBKEY="<your-account-pub-key-from-previous-step>"
export NODE_CONFIG="./node-config.json"
export HF_HOME="/srv/dai/cache/"
export SEED_API_URL="http://xj7-5.s.filfox.io:19242"
export SEED_NODE_RPC_URL="http://xj7-5.s.filfox.io:19242/chain-rpc/"
# Seed P2P is the seed host's published CometBFT P2P port (18221 → 19241), not :5000.
export SEED_NODE_P2P_URL="tcp://xj7-5.s.filfox.io:19241"
export BEACON_STATE_URL="https://sepolia.checkpoint-sync.ethpandaops.io"
export DAPI_API__POC_CALLBACK_URL="http://172.18.114.125:9100"
export DAPI_CHAIN_NODE__URL="http://node:26657"
export DAPI_CHAIN_NODE__P2P_URL="http://node:26656"
export RPC_SERVER_URL_1="http://xj7-5.s.filfox.io:19242/chain-rpc/"
export RPC_SERVER_URL_2="http://xj7-5.s.filfox.io:19242/chain-rpc/"
export NODE_RPC_URL="http://127.0.0.1:26657"
export PORT="8080"
export INFERENCE_PORT="5050"
export KEYRING_BACKEND="file"

# ML node image — pin for Ampere/CUDA 12.9 hosts (e.g. filfox RTX 3090).
# Default compose may point at a newer CUDA 13 tag that will not run on this GPU.
export MLNODE_IMAGE="ghcr.io/gonka-ai/mlnode:4.0.0-sigma2"

# Observability (docs/observability/observability-overview.md)
# Jaeger and Grafana UIs are disabled by default. Set credentials below first,
# then set JAEGER_ENABLED=true and/or GRAFANA_ENABLED=true to expose them via proxy.
export JAEGER_ENABLED=false
export GRAFANA_ENABLED=false
export JAEGER_BASIC_AUTH_USER=jaeger
# export JAEGER_BASIC_AUTH_PASSWORD=<FILLIN>
export GRAFANA_ADMIN_USER=admin
# export GRAFANA_ADMIN_PASSWORD=<FILLIN>
export DAPI_OTEL_ENABLED=true
export DEVSHARD_OTEL_ENABLED=true
export OTEL_ENDPOINT=http://jaeger:4317
# CometBFT Prometheus metrics on node:26660 (gonka-node scrape job)
export NODE_INSTRUMENTATION_PROMETHEUS=true

# Transaction fee gas price (optional override).
# Leave at 0 (default): DAPI auto-reads FeeParams from chain at startup.
# Do NOT set this to 1 thinking it fixes post-v0.2.16 fees — the current
# api:0.2.15-post3 image ignores non-zero values and only looks at the
# top-level min_gas_price_ngonka field (often 0 even when fee groups are on).
export DAPI_CHAIN_NODE__MIN_GAS_PRICE_NGONKA=0

# Query gas limit (protects from expensive read queries)
export QUERY_GAS_LIMIT=10000000

export SYNC_WITH_SNAPSHOTS="true"
export SNAPSHOT_INTERVAL="200"
export IS_TEST_NET="true"
export ETHEREUM_NETWORK="sepolia"
export CHAIN_ID="gonka-testnet-4"
export TX_GAS_PRICES=""
export GRANT_MIN_SPENDABLE_NGONKA="20000000000"
export JOIN_FUND_WAIT_SECONDS="600"

export POSTGRES_HOST="postgres"
export POSTGRES_PORT="5432"
export POSTGRES_DB="payloads"
export POSTGRES_USER="payloads"
export POSTGRES_PASSWORD="payloads"

export BOUNTY_POOL_ENABLED="true"
export BOUNTY_POOL_IBC_DENOM="ibc/115F68FBA220A028C6F6ED08EA0C1A9C8C52798B14FB66E6C89D5D8C06A524D4"
export BOUNTY_POOL_CHAIN_ID="kava_2222-10"
export BOUNTY_POOL_NAME="USDT"
export BOUNTY_POOL_SYMBOL="USDT"
export BOUNTY_POOL_DECIMALS="6"
export BOUNTY_POOL_AMOUNT="1500000000000"
export BOUNTY_POOL_COMMUNITY_SALE_LABEL="community-sale-testnet-v1"
export BOUNTY_POOL_GOV_AUTHORITY="gonka10d07y265gmmuvt4z0w9aw880jnsr700j2h5m33"
export WRAPPED_TOKEN_SETUP_ENABLED="true"

# Chain API / RPC / gRPC on your own API port are served by the proxy-policy workers
# (not by proxy-router), which default these to true. Without this your dashboard is empty
# ("404 Chain API Disabled" on every /chain-api/... call).
export DISABLE_CHAIN_API="false"
export DISABLE_CHAIN_RPC="false"
export DISABLE_CHAIN_GRPC="false"
```


**Important**

- Use the seed **proxy** RPC path `.../chain-rpc/` on its published API port (**19242**), not `:26657` on the seed host.
- `DAPI_API__POC_CALLBACK_URL` must be reachable from your node (often the host LAN IP and port `9100`).
- Trailing slash on `SEED_NODE_RPC_URL` and `RPC_SERVER_URL_*` is required.
- Since **v0.2.16** the chain enforces fees via `fee_params.enabled_fee_groups` even when top-level `min_gas_price_ngonka` is `0`. On **gonka-testnet (v0.2.17-testnet-6)** the enabled groups are `epoch`, `cosmos`, `wasm`, `ibc`, `onboarding` and `devshard`. Check before going live:

```bash
curl -sS "$NODE/chain-api/productscience/inference/inference/params" \
  | jq '.params.fee_params | {min_gas_price_ngonka, enabled_fee_groups, groups: [.groups[]? | {name, min_gas_price}]}'
# expect enabled_fee_groups: ["epoch","cosmos","wasm","ibc","onboarding","devshard"]
```

What this means for the join flow:

| Group | Messages you will send | Fee |
| --- | --- | --- |
| `onboarding` | `MsgSubmitNewParticipant` (step 13) | **paid** — `--gas-prices 1ngonka`; ~0.9M gas (`--gas auto --gas-adjustment 1.5`), the default 200000 is not enough |
| `cosmos` | `MsgGrant`, `MsgGrantAllowance` (`grant-ml-ops-permissions`, step 14), `tx bank send`, feegrant revoke | **paid** — pass `--gas-prices 1ngonka` or the tx is rejected with `insufficient fee` |
| `epoch` | `MsgSubmitHardwareDiff`, `MsgPoCV2StoreCommit`, collateral, delegation (sent by DAPI with the warm key / by you from cold) | paid — DAPI pays via the cold→warm feegrant |
| `wasm` | any `tx wasm …` (bridge wrap/unwrap, community sale) | paid — except the liquidity-pool `purchase_with_native` swap with an approved IBC token, which is fee-bypassed (gas ≤ 500000) |

Ensure **chain and API/DAPI upgrade together** (same release line as the node binary). After `docker compose up -d api`, confirm logs do **not** repeat `insufficient fee` — if they do, the API binary is too old for the chain’s fee rules.


### 4. Prepare `node-config.json`

Edit `node-config.json` for the models you will serve:

```json
[
  {
    "id": "node1",
    "host": "inference",
    "inference_port": 5000,
    "poc_port": 8080,
    "max_concurrent": 500,
    "models": {
      "Qwen/Qwen3-4B-Instruct-2507": {
        "args": [
          "--enable-auto-tool-choice",
          "--tool-call-parser",
          "hermes",
          "--max-model-len",
          "25000"
        ]
      }
    }
  }
]
```

See `deploy/join/node-config.json` in the repo for multi-model examples.

### 5. Docker Compose overrides

Create `docker-compose.env-override.yml` so containers get testnet `CHAIN_ID` / `COIN_DENOM` (compose does not set these on `node` by default):

```bash
cat > docker-compose.env-override.yml <<'EOF'
services:
  tmkms:
    environment:
      - IS_TEST_NET=true
      - CHAIN_ID=gonka-testnet-4
  node:
    environment:
      - IS_TEST_NET=true
      - CHAIN_ID=gonka-testnet-4
  api:
    environment:
      - IS_TEST_NET=true
      - ENFORCED_MODEL_ID=Qwen/Qwen3-4B-Instruct-2507
      - ENFORCED_MODEL_ARGS=--enable-auto-tool-choice --tool-call-parser hermes --max-model-len 25000
  proxy:
    environment:
      - IS_TEST_NET=true
  proxy-ssl:
    environment:
      - IS_TEST_NET=true
  explorer:
    environment:
      - IS_TEST_NET=true
  bridge:
    environment:
      - ETHEREUM_NETWORK=sepolia
      - BEACON_STATE_URL=https://sepolia.checkpoint-sync.ethpandaops.io
EOF
```

Adjust `ENFORCED_MODEL_*` only if you intentionally force a specific model in API; otherwise align with your `node-config.json`.

`DISABLE_CHAIN_*` are **not** set here: `proxy` is `proxy-router` (routing only) and ignores them. They are read by `proxy-policy` / `proxy-policy2` from `config.env` (step 3).

### 6. Pull images

```bash
set -a && source ./config.env && set +a

# Pulls node/api/proxy/postgres plus the pinned MLNODE_IMAGE
docker compose -f docker-compose.yml -f docker-compose.mlnode.yml \
  -f docker-compose.postgres.yml -f docker-compose.env-override.yml pull
```


### 7. Confirm the chain upgrade you must run

From the deploy directory, use the seed URLs (same as Prerequisites — trailing slash on `$NODE` is required):

```bash
export NODE_RPC=http://xj7-5.s.filfox.io:19242/chain-rpc/
export NODE=http://xj7-5.s.filfox.io:19242/

curl -sS "$NODE_RPC/status" | jq '.result.sync_info.latest_block_height'
curl -sS "${NODE}chain-api/cosmos/upgrade/v1beta1/applied_plan/v0.2.17" | jq
# expect a non-zero height (gonka-testnet-4: "4612"); "0" means the upgrade name is wrong
curl -sS "${NODE}chain-api/cosmos/upgrade/v1beta1/current_plan" | jq
# expect "plan": null (no pending upgrade)
```


### 8. Download v0.2.17-testnet-6 binaries (node + API)

Use the **on-chain upgrade artifacts** from [race-releases](https://github.com/product-science/race-releases/releases/tag/release%2Fv0.2.17-testnet-6) `v0.2.17-testnet-6` — not the generic GitHub Gonka release alone. Run in `deploy/join`:

```bash
curl -fL -o inferenced-amd64.zip \
  "https://github.com/product-science/race-releases/releases/download/release%2Fv0.2.17-testnet-6/inferenced-amd64.zip"
curl -fL -o decentralized-api-amd64.zip \
  "https://github.com/product-science/race-releases/releases/download/release%2Fv0.2.17-testnet-6/decentralized-api-amd64.zip"

sha256sum inferenced-amd64.zip decentralized-api-amd64.zip
# expect inferenced-amd64.zip:
#   sha256:8f52355b2e5d8b99bf074e1e48abf0f6124afb4b80536d36b0a28eeb2652b797
# expect decentralized-api-amd64.zip:
#   sha256:a96ea0854b2992dd7ecdcb0af5ac208268d7d8e757786a795c5b869e623a0c70

unzip -o inferenced-amd64.zip
# extracts: inferenced, libgcc_s.so.1, libwasmvm_muslc.x86_64.a, wrapped_token.wasm
# (keep decentralized-api-amd64.zip for step 9 — do not unzip on the host)
```

**When:** install **both** binaries before the matching container’s first start (node → step 10, api → step 13/15). The Docker images (`inferenced:0.2.16`, `api:0.2.16-post1`) are only bootstrap shells; cosmovisor runs the zips from the host volumes.





### 9. Pre-install Cosmovisor layout (before first node start)

The node image runs cosmovisor. On first start, `init-docker.sh` calls `cosmovisor init /usr/bin/inferenced` (v0.2.16) **only when** `.inference/cosmovisor/` does not exist. Pre-create the directory and point `current` at **v0.2.17** so state sync never replays post-upgrade blocks with the wrong binary.

`.inference/` is typically root-owned — use `sudo` for all paths under it.

```bash
sudo mkdir -p .inference/cosmovisor/upgrades/v0.2.17/bin
sudo install -m 0755 ./inferenced .inference/cosmovisor/upgrades/v0.2.17/bin/inferenced

# Runtime binary for sync (required).
sudo ln -sfn upgrades/v0.2.17 .inference/cosmovisor/current

# Optional: same binary in genesis for cosmovisor tooling.
sudo mkdir -p .inference/cosmovisor/genesis/bin
sudo install -m 0755 ./inferenced .inference/cosmovisor/genesis/bin/inferenced

# Cosmovisor requires data/ to exist before start.
sudo mkdir -p .inference/data .inference/wasm

sudo readlink .inference/cosmovisor/current
# expect: upgrades/v0.2.17
```

Verify the installed binary **inside** a node container mount (host cannot execute musl binaries):

```bash
docker run --rm --entrypoint /bin/sh \
  -v "$(pwd)/.inference:/root/.inference:ro" \
  ghcr.io/product-science/inferenced:0.2.16 \
  -c '/root/.inference/cosmovisor/current/bin/inferenced version --home /tmp'
# expect: v0.2.17-testnet-6
# (--home /tmp avoids mkdir under the read-only mount)
```

**Do not** run step 10 until both node checks pass.

#### DAPI cosmovisor (before first `api` start)

The `api` container also runs cosmovisor over the host-mounted `.dapi/` volume. Pre-install **v0.2.17** so the API understands post-upgrade chain fee rules (fee groups). Use the **same upgrade name** as the node: `v0.2.17`.

`.dapi/` is typically root-owned — use `sudo`.

```bash
sudo mkdir -p .dapi/cosmovisor/upgrades/v0.2.17/bin
sudo unzip -o decentralized-api-amd64.zip -d .dapi/cosmovisor/upgrades/v0.2.17/bin
sudo chmod +x .dapi/cosmovisor/upgrades/v0.2.17/bin/decentralized-api

sudo ln -sfn upgrades/v0.2.17 .dapi/cosmovisor/current

sudo readlink .dapi/cosmovisor/current
# expect: upgrades/v0.2.17
```

Verify the installed binary (DAPI has no standalone `version` CLI — it always opens SQLite — so use `strings`):

```bash
sudo strings .dapi/cosmovisor/current/bin/decentralized-api \
  | grep -E '^v0\.2\.17' | head -3
# expect: v0.2.17-testnet-6
```

After `api` is running, prefer:

```bash
curl -sS http://127.0.0.1:8000/v1/versions | jq '{node:.node_version.version, api:.api_version.version}'
# expect both v0.2.17-testnet-6
```


### 10. Start TMKMS and node

```bash
set -a && source ./config.env && set +a

sudo readlink .inference/cosmovisor/current
# expect: upgrades/v0.2.17

docker compose -f docker-compose.yml \
  -f docker-compose.mlnode.yml \
  -f docker-compose.postgres.yml \
  -f docker-compose.env-override.yml \
  up -d tmkms node
```

After the container is up, confirm the running binary:

```bash
docker exec node /root/.inference/cosmovisor/current/bin/inferenced version
# expect: v0.2.17-testnet-6
```

On first start, `init-docker.sh` should:

1. Initialize config (if missing)
2. Download genesis from the seed
3. Enable state sync and set trusted block (`TRUSTED_BLOCK_PERIOD=2000`)
4. Create `.node_initialized`
5. **Not** re-run `cosmovisor init` (`.inference/cosmovisor/` already exists from step 9)

**Healthy logs** include:

```text
Starting state sync
Discovering snapshots
Snapshot restored ... height=...
Time to switch to consensus reactor!
finalized block height=...
ABCI Handshake App Info ... software-version=0.2.17-testnet-6
```

**Failure signs** (stop and fix before retrying):

- `InitChain` + panic on `tokenomics_params` (genesis replay without state sync) → repeat step 10, ensure `SYNC_WITH_SNAPSHOTS=true`
- `upgrade handler is missing for v0.2.17` (cosmovisor still on genesis v0.2.16) → steps 8–9, or recovery note in step 10
- `data must be an existing directory` (removed `data/` without `mkdir`) → step 9 / 10



### 11. Verify sync

RPC `26657` is usually **not** published on the host for join compose (only P2P is). Query via `docker exec`:

```bash
docker exec node wget -qO- http://127.0.0.1:26657/status \
  | jq '.result.sync_info | {catching_up, latest_block_height}'

curl -sS "http://xj7-5.s.filfox.io:19242/chain-rpc/status" \
  | jq -r '.result.sync_info.latest_block_height'
```

Wait until local `catching_up` is `false` and height is close to the seed.

Optional: confirm state sync block in config:

```bash
sudo grep -A12 '^\[statesync\]' .inference/config/config.toml
```

Expect `enable = true`, `rpc_servers`, `trust_height`, and `trust_hash`.

### 12. Pre-download model weights --- this step is done on the server which we provide 

Before serving traffic, cache Hugging Face weights on the host path set by `HF_HOME`:

[https://gonka.ai/docs/host/quickstart/#server-pre-download-model-weights-to-hugging-face-cache-hf_home](https://gonka.ai/docs/host/quickstart/#server-pre-download-model-weights-to-hugging-face-cache-hf_home)


### 13. Key setup and participant registration

Follow the official quickstart end-to-end for warm key + registration + grant:

[Complete key setup and host registration](https://gonka.ai/docs/host/quickstart/#3-complete-key-setup-and-host-registration)


| Quickstart                               | What to do on testnet                                                                                                                                                                                                                                                                                  |
| ---------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **3.1** Create ML operational (warm) key | Same commands inside `api`. Prefer the quickstart’s short form `docker compose run --rm --no-deps -it api /bin/sh` after `source ./config.env`. If compose needs the testnet overrides, use the same four `-f` files as elsewhere in this guide.                                                      |
| **3.2** `register-new-participant`       | **Does not work on testnet** — the seed answers `410 {"error":"deprecated","message":"POST /v1/participants is deprecated; fund your account and register on-chain with MsgSubmitNewParticipant"}`. Use the on-chain registration in 13.2 below instead. |
| **3.3** Grant ML ops permissions         | Same as step 14 below — cold key on your **local** machine → warm address from 3.1.                                                                                                                                                                                                                    |

#### 13.2 Register on-chain (replaces quickstart 3.2)

Requires a **funded** cold account (step 1). Get your node's consensus public key on the server:

```bash
docker exec node wget -qO- http://127.0.0.1:26657/status | jq -r '.result.validator_info.pub_key.value'
```

Then on your **local** machine, with the cold key:

```bash
inferenced tx inference submit-new-participant "$PUBLIC_URL" \
  --validator-key <consensus-pubkey-from-above> \
  --from <cold-key-name> --keyring-backend file \
  --chain-id gonka-testnet-4 \
  --node http://xj7-5.s.filfox.io:19242/chain-rpc/ \
  --gas-prices 1ngonka --gas auto --gas-adjustment 1.5 -y
```


**Testnet reminders** (not in the mainnet-oriented quickstart wording):


| Key                  | Where                           | Used for                                                                 |
| -------------------- | ------------------------------- | ------------------------------------------------------------------------ |
| **Cold account key** | Offline (step 1)                | Participant owner; `ACCOUNT_PUBKEY` in `config.env`                      |
| **Warm ML key**      | Server (`keys add "$KEY_NAME"`) | Day-to-day signing after grant; pubkey **≠** `ACCOUNT_PUBKEY` (expected) |


- Confirm `PUBLIC_URL` is unique before registration (query the seed). The chain does **not** reject a duplicate URL: `submit-new-participant` succeeds and two participants end up with the same `inference_url`, so this check is on you.
- **Fund the cold account before starting the full** `api` **stack** if you will run DAPI. Post-v0.2.16 DAPI attaches fees to routine msgs such as `MsgSubmitHardwareDiff` (fee group `epoch`, `min_gas_price=1`) even though some duties are ante-bypass-eligible for *zero-fee* txs. With feegrant, those fees come from **cold**. A few million `ngonka` is enough for early diffs; keep ≥ `GRANT_MIN_SPENDABLE_NGONKA` if you also want headroom for PoC `StoreCommit`.
- After 13.2, confirm on the **testnet** seed (expect `"status": "ACTIVE"` and your `PUBLIC_URL`):

```bash
curl -sS "http://xj7-5.s.filfox.io:19242/chain-api/productscience/inference/inference/participant/<cold-gonka1-address>" \
  | jq '.participant | {address, inference_url, status}'
```



### 14. Grant ML operational key permissions

Same as quickstart **[3.3](https://gonka.ai/docs/host/quickstart/#33-local-machine-grant-permissions-to-ml-operational-key)** — run on your **local** machine with the cold key; grantee is the warm `gonka1…` address from 3.1.

That tx grants authz **and** feegrant (cold → warm). Required before the API can sign host duties. It is in the paid `cosmos` fee group — pass `--gas-prices 1ngonka` (and a gas limit such as `--gas 2000000`) together with `--chain-id gonka-testnet-4 --node http://xj7-5.s.filfox.io:19242/chain-rpc/`.

### 15. Start the full stack

```bash
set -a && source ./config.env && set +a

docker compose -f docker-compose.yml \
  -f docker-compose.mlnode.yml \
  -f docker-compose.postgres.yml \
  -f docker-compose.env-override.yml \
  up -d
```

Omit `docker-compose.mlnode.yml` if GPUs or drivers are not ready (CUDA 12.9+ for current `mlnode` images).

### 16. Verify operation

1. Open your dashboard: `http://<your-host>:<api-port>/dashboard/gonka/validator` (path may vary; use your `PUBLIC_URL`).
2. Confirm you appear alongside other participants.
3. Check container logs: `docker compose ... logs -f node api proxy mlnode-308`
4. Confirm API startup log does not show repeating `insufficient fee` (fee mismatch between API image and chain `fee_params`).
5. Confirm vLLM is loading the model(s) from `node-config.json` (match the [supported models](#supported-models-on-testnet) list).

#### What to expect over the first two epochs

Stage heights for the next epoch: `curl -sS "${NODE}v1/epochs/latest" | jq '.next_epoch_stages'`.

| When | What happens | How to check |
| --- | --- | --- |
| Next PoC after registration | mlnode generates, DAPI stores a commit, other hosts validate it | `docker logs api 2>&1 \| grep -E "CommitWorker\|ValidatedArtifactsV2"` |
| Same epoch, after PoC validation | You get a **weight** in the new epoch group | `curl -sS "${NODE}v1/epochs/<epoch>/participants" \| jq '.active_participants.participants[] \| {index, weight}'` (use the explicit epoch number — `/v1/epochs/current/participants` can lag one epoch right after the switch) |
| First epoch | **Voting power is 0 by design**: validator power is capped at the previous epoch's confirmed weight, and a new joiner has none (`newParticipantsZeroed=1` in node logs). You are **not** in the CometBFT set and do not sign blocks yet. DAPI may log `code=1137 signer has no voting power for any submitted model in stage snapshot` — expected in this epoch | `curl -sS "${NODE}chain-rpc/validators" \| jq '.result.validators[] \| {address, voting_power}'` |
| Second epoch, at `set_new_validators` (+2 blocks) | You enter the validator set and start signing | your consensus address (`.result.validator_info.address` from local `/status`) appears in `/validators` and in `commit?height=<h>` signatures |

---



## Compose file reference

Always pass the same four files (`docker-compose.postgres.yml` is required: `config.env` points DAPI payload storage at `POSTGRES_HOST=postgres`):

```bash
docker compose -f docker-compose.yml \
  -f docker-compose.mlnode.yml \
  -f docker-compose.postgres.yml \
  -f docker-compose.env-override.yml \
  <command>
```

Source `config.env` before any `docker compose` command:

```bash
set -a && source ./config.env && set +a
```

---



## Checklist

- [ ] v0.2.16-post1 CLI used for **cold account** key; `ACCOUNT_PUBKEY` in `config.env` matches local `keys show` output
- [ ] Cold account address funded **before** registration; `PUBLIC_URL` unique on chain
- [ ] Warm ML key created in step 13 (`KEY_NAME`); pubkey **differs** from `ACCOUNT_PUBKEY` (expected)
- [ ] v0.2.17-testnet-6 installed under `.inference/cosmovisor/upgrades/v0.2.17/bin/inferenced`
- [ ] v0.2.17-testnet-6 DAPI under `.dapi/cosmovisor/upgrades/v0.2.17/bin/decentralized-api`
- [ ] `/v1/versions` shows **node and api** both `v0.2.17-testnet-6`
- [ ] `cosmovisor/current` → `upgrades/v0.2.17` **before** first `node` start
- [ ] `DISABLE_CHAIN_API/RPC/GRPC=false` in `config.env`; `docker-compose.postgres.yml` in the compose file set
- [ ] `CHAIN_ID=gonka-testnet-4`, `COIN_DENOM=ngonka`, `TRUSTED_BLOCK_PERIOD=2000`
- [ ] Seed RPC URLs use `http://xj7-5.s.filfox.io:19242/chain-rpc/`
- [ ] `SEED_NODE_P2P_URL` uses `tcp://xj7-5.s.filfox.io:19241` (not `:5000`)
- [ ] `catching_up: false` on local node
- [ ] Participant registered on-chain (step 13.2, cold key); ML ops permissions granted cold → warm (step 14)
- [ ] Weight in the epoch after your first PoC; in the CometBFT validator set one epoch later
- [ ] No repeating `insufficient fee` in `docker logs api` (API binary matches chain fee rules)
- [ ] Weights in `HF_HOME`; vLLM serves chosen model
- [ ] `MLNODE_IMAGE=ghcr.io/gonka-ai/mlnode:4.0.0-sigma2` (Ampere/CUDA 12.9 hosts)
---



## Related docs

- [Host quickstart](https://gonka.ai/docs/host/quickstart/)
