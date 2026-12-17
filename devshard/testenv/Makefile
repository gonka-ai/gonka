# devshard testenv Makefile — Phase 4

SHELL := /bin/bash
# Default citest compose. Never add docker-compose.proxy.yml here (Phase 6 B).
COMPOSE_BASE := -f docker-compose.yml
DEV_OVERLAY  := -f docker-compose.yml -f docker-compose.dev.yml
# Opt-in RPC/h2 hop. citest-images / citest-stack stay COMPOSE_BASE only.
PROXY_OVERLAY := $(COMPOSE_BASE) -f docker-compose.proxy.yml

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN{FS=":.*##"; printf "Usage:\n"} /^[a-zA-Z0-9_.%-]+:.*##/ {printf "  %-22s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: gen-compose build-devshardd build-devshardd-local test-compose clean-keyring loadtest
gen-compose: ## Render config, keyrings, docker-compose.yml, and .env from config.yaml.
	go run ./cmd/gencompose -config config/config.yaml

clean-keyring: ## Delete generated ./keyring (then run make gen-compose).
	rm -rf keyring

# devshard_testenv compiles in payload fault injection (DEVSHARD_TESTENV_PAYLOAD_*),
# oracle overlays (DEVSHARD_TESTENV_ORACLE_*), and the /clock trip file
# (DEVSHARD_TESTENV_CLOCK_FAULT_FILE), which the production build omits.
# Never use these binaries for a release.
TESTENV_BUILD_TAGS := devshard_testenv

build-devshardd: ## Build linux devshardd for containers (requires Docker).
	$(MAKE) -C ../.. devshardd-build DEVSHARD_VERSION=v2 DEVSHARD_BINARY_VERSION=0.2.13-v2-r2 \
		DEVSHARD_BUILD_TAGS='$(TESTENV_BUILD_TAGS)'

build-devshardd-local: ## Build host devshardd for --print-* checks (no Docker).
	@mkdir -p ../../build
	cd .. && go build -tags '$(TESTENV_BUILD_TAGS)' -ldflags "-X main.Version=v2 -X main.BinaryVersion=0.2.13-v2-r2 -X devshard/types.buildStateRootProtocolVersion=v2" -o ../build/devshardd ./cmd/devshardd/
	@echo "Built ../../build/devshardd for this host ($(shell uname -s)/$(shell uname -m))"
	@echo "For Docker stack use: make build-devshardd (requires Docker daemon)"

SKIP_DEVSHARDD_BUILD ?= 0
GATEWAY_IMAGE ?=
BUILD ?=
LOAD_DATASET ?=

ifeq ($(strip $(SCENARIO)),)
loadtest: ## Run a scenario in an isolated Docker testenv (SCENARIO=name).
	@echo "SCENARIO is required, for example: make loadtest SCENARIO=normal-load"
	@false
else
loadtest: $(if $(strip $(BUILD)),,$(if $(filter 1,$(SKIP_DEVSHARDD_BUILD)),,build-devshardd)) ## Run a scenario in an isolated Docker testenv (SCENARIO=name).
ifeq ($(strip $(BUILD)),)
ifeq ($(SKIP_DEVSHARDD_BUILD),1)
	@test -x ../../build/devshardd || { echo "Missing ../../build/devshardd; run make build-devshardd first" >&2; exit 1; }
endif
endif
	go run ./cmd/loadtest -scenario loadtest/scenarios/$(SCENARIO).yaml $(if $(strip $(GATEWAY_IMAGE)),-gateway-image "$(GATEWAY_IMAGE)") $(if $(strip $(BUILD)),-build "$(BUILD)") $(if $(strip $(LOAD_DATASET)),-load-dataset "$(LOAD_DATASET)")
endif

.PHONY: loadtest-remote
ifeq ($(strip $(SCENARIO)),)
loadtest-remote: ## Run client traffic against GONKA_BASE without Docker (SCENARIO=name).
	@echo "SCENARIO is required, for example: make loadtest-remote SCENARIO=qwen-two-models-smoke"
	@false
else
loadtest-remote: ## Run client traffic against GONKA_BASE without Docker (SCENARIO=name).
	@set -euo pipefail; \
	if [[ -f .env.remote-load ]]; then \
		set -a; source ./.env.remote-load; set +a; \
	fi; \
	: "$${GONKA_API_KEY:?Set GONKA_API_KEY in .env.remote-load or the environment}"; \
	: "$${GONKA_BASE:?Set GONKA_BASE in .env.remote-load or the environment}"; \
	exec go run ./cmd/remote-loadtest -scenario "loadtest/scenarios/$(SCENARIO).yaml" $(if $(strip $(LOAD_DATASET)),-load-dataset "$(LOAD_DATASET)")
endif


.PHONY: loadtest-prodlike
loadtest-prodlike: build-devshardd ## Run the production-like 15-minute scenario (about 22 min).
	go run ./cmd/loadtest -scenario loadtest/scenarios/prod-like-15m.yaml

test-compose: ## gencompose + docker compose config validation.
	go test ./citest/... -count=1

.PHONY: build test
build: ## Compile testenv binaries locally.
	go build ./...

test: ## Run testenv unit tests.
	go test ./...

.PHONY: up down clean logs
up: ## Start the base stack.
	docker compose $(COMPOSE_BASE) up -d

down: ## Stop the base stack.
	docker compose $(COMPOSE_BASE) down

clean: ## Stop the stack and remove anonymous volumes.
	docker compose $(COMPOSE_BASE) down -v

logs: ## Follow service logs.
	docker compose $(COMPOSE_BASE) logs -f

.PHONY: dev-build dev-up hot-up dev-down dev-clean dev-logs dev-restart-mock-chain
dev-build: ## Build the shared dev-toolchain image.
	docker compose $(DEV_OVERLAY) build

dev-up hot-up: ## Start stack with live-reload overlay.
	docker compose $(DEV_OVERLAY) up -d

dev-down: ## Stop dev overlay stack.
	docker compose $(DEV_OVERLAY) down

dev-clean: ## Stop dev stack and remove volumes.
	docker compose $(DEV_OVERLAY) down -v

dev-logs: ## Follow dev overlay logs.
	docker compose $(DEV_OVERLAY) logs -f

.PHONY: citest-images citest-stack citest-baseline-smoke citest-stack-build list-citest-targets
.PHONY: citest-validation-lease-race citest-escrow-longpoll citest-block-feed citest-timeout-evidence citest-usage-challenge
.PHONY: citest-unjoined-router-fleet
.PHONY: citest-versiond-rolling-update citest-versiond-host-evacuation citest-adversarial citest-payload-withholding
.PHONY: citest-observability citest-dapi-correlation citest-ml-nodes citest-grpc-transport citest-force-upstream-streaming citest-height-sync citest-height-sync-dapi-compat citest-host-ping citest-retired-session-http citest-peerrpc-chat citest-peerrpc-ha-session citest-proxy-h2-idle citest-peerrpc-overlay citest-peerrpc-parity citest-peerrpc-limits citest-mixed-fleet citest-peerrpc-cross-version-compat test-gateway-smoke
.PHONY: build-baseline-infra fetch-limits-pin build-limits-pin

# citest-images and citest-stack-build are build/helper rules, not standalone
# suites. citest-baseline-smoke, citest-mixed-fleet,
# citest-peerrpc-cross-version-compat, and
# citest-height-sync-dapi-compat are manual only (pinned images).
# citest-dapi-correlation is a focused subset of citest-observability.
# All of those stay out of the auto-discovered CI matrix.
list-citest-targets: ## Print runnable citest suite targets (one per line) for the CI matrix.
	@grep -hoE '^citest-[A-Za-z0-9_-]+:' $(firstword $(MAKEFILE_LIST)) \
		| sed 's/://' \
		| grep -vxE 'citest-images|citest-stack-build|citest-baseline-smoke|citest-mixed-fleet|citest-peerrpc-cross-version-compat|citest-height-sync-dapi-compat|citest-dapi-correlation' \
		| sort -u
.PHONY: obs-up obs-down
# versiond-0 produces devshard-versiond:latest shared by all versiond-* hosts.
# Pin previous participant images with TESTENV_VERSIOND_IMAGE +
# TESTENV_VERSIOND_ROUTER_IMAGE (see docs/grpc-transport-phase6-plan.md).
# gencompose names the pool mock-openai-0 … mock-openai-{N-1}. Every member
# shares image devshard-mock-openai:latest, so building the first service is enough.
CITEST_BUILD_SERVICES := mock-chain mock-dapi mock-openai-0 gateway
CITEST_BUILD_INFRA := versiond-router versiond-0
# Rolling-update and warm-cutover stay in their own targets. Versiond.* used to
# pull them into this suite as well.
STACK_CITEST_PATTERN := ^Test(StackSmoke|BaselineSmoke|RouterStickiness|ParamsLongPoll|EpochSwitch|GatewayChat|Versiond(StickySessionFailover|RestartSessionPersistence|HostEvacuation)|DynamicCatalogRemovalAndReadmission|HAStaleStandbyCatchupIdempotent|LegacyVersionPinnedToSingleHost|SQLiteToPostgresHAMigration|ValidationLeaseRace.*)$$

BASELINE_VERSIOND_IMAGE ?= devshard-versiond:0.2.15-v5
BASELINE_VERSIOND_ROUTER_IMAGE ?= devshard-versiond-router:0.2.15-v5
# §8.2 RPC-on columns.
PEER_RPC_ENDPOINTS := signatures,mempool,diffs,gossip,repair,height-sync,verify-timeout,verify-error-miss,challenge-receipt,payload,chat
# Native gRPC on the no-proxy stack. Peers dial versiond-router:8080 with
# prior-knowledge HTTP/2, the same listen that serves JSON; the HTTP/2 probe
# is the client default. Pin targets must not inherit this.
CITEST_RPC_ENV := DEVSHARD_RPC_ENDPOINTS=$(PEER_RPC_ENDPOINTS) DEVSHARD_RPC_GRPC=true
CITEST_RPC_RUN := env -u TESTENV_PROXY_OVERLAY -u DEVSHARD_RPC_H2_UPGRADE $(CITEST_RPC_ENV) TESTENV_CITEST=1 go test -tags=testenvci ./citest/

build-baseline-infra: ## Build versiond + versiond-router from branch devshard-0.2.15-v5.
	./scripts/build-baseline-infra.sh

# No-proxy peer-RPC limits pin versiond and versiond-router to devshard/v5.
# A GitHub checkout is one commit, so fetch that branch when it is not local.
# Docker tags cannot contain '/'.
LIMITS_PIN_BRANCH := devshard/v5
LIMITS_VERSIOND_IMAGE := devshard-versiond:devshard-v5
LIMITS_VERSIOND_ROUTER_IMAGE := devshard-versiond-router:devshard-v5

fetch-limits-pin:
	@if git rev-parse --verify "$(LIMITS_PIN_BRANCH)^{commit}" >/dev/null 2>&1 \
		|| git rev-parse --verify "origin/$(LIMITS_PIN_BRANCH)^{commit}" >/dev/null 2>&1 \
		|| git rev-parse --verify "upstream/$(LIMITS_PIN_BRANCH)^{commit}" >/dev/null 2>&1 \
		|| git rev-parse --verify "product-science/$(LIMITS_PIN_BRANCH)^{commit}" >/dev/null 2>&1; then \
		echo "limits pin $(LIMITS_PIN_BRANCH) is already local"; \
	else \
		git fetch --depth=1 origin "$(LIMITS_PIN_BRANCH):refs/remotes/origin/$(LIMITS_PIN_BRANCH)" \
			|| git fetch --depth=1 upstream "$(LIMITS_PIN_BRANCH):refs/remotes/upstream/$(LIMITS_PIN_BRANCH)"; \
	fi

build-limits-pin: fetch-limits-pin
	BASELINE_BRANCH=$(LIMITS_PIN_BRANCH) \
	BASELINE_VERSIOND_IMAGE=$(LIMITS_VERSIOND_IMAGE) \
	BASELINE_VERSIOND_ROUTER_IMAGE=$(LIMITS_VERSIOND_ROUTER_IMAGE) \
	BASELINE_SKIP_DEVSHARDD=1 \
	BASELINE_PIN_FILE=$(CURDIR)/baselines/devshard-v5.txt \
	BASELINE_CHECKOUT=$(CURDIR)/baselines/checkout-devshard-v5 \
		$(MAKE) build-baseline-infra

citest-images: gen-compose ## Pull hub images and build compose images required for citest.
	docker compose $(COMPOSE_BASE) pull devshard-postgres
	docker compose $(COMPOSE_BASE) build $(CITEST_BUILD_SERVICES)
ifeq ($(strip $(TESTENV_VERSIOND_IMAGE)$(TESTENV_VERSIOND_ROUTER_IMAGE)),)
	docker compose $(COMPOSE_BASE) build $(CITEST_BUILD_INFRA)
else
	@test -n "$(TESTENV_VERSIOND_IMAGE)" && test -n "$(TESTENV_VERSIOND_ROUTER_IMAGE)" \
		|| { echo "citest-images: set both TESTENV_VERSIOND_IMAGE and TESTENV_VERSIOND_ROUTER_IMAGE" >&2; exit 1; }
	@docker image inspect "$(TESTENV_VERSIOND_IMAGE)" >/dev/null \
		|| { echo "citest-images: missing $(TESTENV_VERSIOND_IMAGE); run: make build-baseline-infra" >&2; exit 1; }
	@docker image inspect "$(TESTENV_VERSIOND_ROUTER_IMAGE)" >/dev/null \
		|| { echo "citest-images: missing $(TESTENV_VERSIOND_ROUTER_IMAGE); run: make build-baseline-infra" >&2; exit 1; }
	@echo "citest-images: pinning versiond=$(TESTENV_VERSIOND_IMAGE) router=$(TESTENV_VERSIOND_ROUTER_IMAGE)"
endif

citest-stack: citest-images ## Full stack behavior citests (needs Docker + build-devshardd).
	$(CITEST_RPC_RUN) -run '$(STACK_CITEST_PATTERN)' -count=1 -v -timeout 90m

# One-time P6.8.1 gate. Not in the CI matrix: it needs the prebuilt 0.2.15-v5
# images (make build-baseline-infra). Unpinned citest-stack skips TestBaselineSmoke.
citest-baseline-smoke: ## Pinned 0.2.15-v5 versiond/router, this child, Connect on, no proxy.
	$(MAKE) build-devshardd
	TESTENV_VERSIOND_IMAGE=$(BASELINE_VERSIOND_IMAGE) TESTENV_VERSIOND_ROUTER_IMAGE=$(BASELINE_VERSIOND_ROUTER_IMAGE) \
		$(MAKE) citest-images
	TESTENV_CITEST=1 \
	TESTENV_VERSIOND_IMAGE=$(BASELINE_VERSIOND_IMAGE) \
	TESTENV_VERSIOND_ROUTER_IMAGE=$(BASELINE_VERSIOND_ROUTER_IMAGE) \
		go test -tags=testenvci ./citest/ -run '^TestBaselineSmoke$$' -count=1 -v -timeout 30m

citest-unjoined-router-fleet: gen-compose ## Two real routers agree on file-backed versiond membership across disjoint networks (#1733).
	docker compose $(COMPOSE_BASE) pull devshard-postgres
	docker compose $(COMPOSE_BASE) build mock-chain mock-dapi mock-openai-0 $(CITEST_BUILD_INFRA)
	TESTENV_CITEST=1 go test -tags=testenvci ./citest/ -run '^TestUnjoinedRouterFleet$$' -count=1 -v -timeout 20m

citest-validation-lease-race: citest-images ## Validation lease race, pending stretch, and stale reclaim.
	$(CITEST_RPC_RUN) -run '^TestValidationLeaseRace' -count=1 -v -timeout 45m

citest-payload-withholding: citest-images ## Executor payload 500 → challenge/invalidate and D7-off lease release.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^TestPayloadWithholding' -count=1 -v -timeout 45m

citest-timeout-evidence: citest-images ## Refusal and execution timeouts against honest and forging executors.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^TestTimeoutEvidence$$' -count=1 -v -timeout 45m

V7_BUILD := ../../build/v7.yaml

.PHONY: build-v7
build-v7: ## Build the v7 hosts, router and gateway, and write the manifest for BUILD=../../build/v7.yaml.
	$(MAKE) -C ../.. devshardd-build DEVSHARD_VERSION=v7 DEVSHARD_BINARY_VERSION=0.2.18-v7-loadtest \
		DEVSHARD_BUILD_TAGS='$(TESTENV_BUILD_TAGS)'
	cp ../../build/devshardd ../../build/devshardd-v7
	docker build -t local/versiond:v7 ../../versioned
	docker build -t local/versiond-router:v7 -f ../../versiond-router/Dockerfile ../..
	$(MAKE) -C ../cmd/gateway image GATEWAY_VERSION=v7 GATEWAY_IMAGE=local/gateway GATEWAY_STAGE_TAG=v7
	@printf '%s\n' 'name: v7' 'protocol: v7' 'binary_version: 0.2.18-v7-loadtest' 'devshardd: devshardd-v7' \
		'images: {versiond: "local/versiond:v7", versiond_router: "local/versiond-router:v7", gateway: "local/gateway:v7"}' > $(V7_BUILD)

USAGE_CHALLENGE_TESTS ?= TestUsageChallenge TestUsageChallengeCutStream TestUsageChallengeSilentVerifiers \
	TestUsageChallengeMLCloses TestUsageChallengeEpochBodyRetained TestUsageChallengeEpochPayloadNotFound

citest-usage-challenge: ## Run the v7 CPU usage challenge through the public H2 proxy.
	$(MAKE) -C ../.. devshardd-build DEVSHARD_VERSION=v7 DEVSHARD_BINARY_VERSION=0.2.18-v7-usage-citest \
		DEVSHARD_BUILD_TAGS='$(TESTENV_BUILD_TAGS)'
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE -u DEVSHARD_RPC_H2_UPGRADE \
		DEVSHARD_RPC_ENDPOINTS=$(PEER_RPC_ENDPOINTS),state,verify-usage-challenge DEVSHARD_RPC_GRPC=true \
		TESTENV_PROXY_OVERLAY=1 PROXY_ROUTER_STREAM_IDLE_SECONDS=1200 TESTENV_CITEST=1 \
		timeout 60m sh -c 'status=0; for test in "$$@"; do \
			go test -tags=testenvci ./citest/ -run "^$$test$$" -count=1 -v -timeout 25m || status=1; \
		done; exit "$$status"' sh $(USAGE_CHALLENGE_TESTS)

citest-escrow-longpoll: citest-images ## Escrow long-poll warm; first inference without live escrow fetch (v4-deploy-test-plan §6).
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^TestEscrowLongPollWarm' -count=1 -v -timeout 30m

citest-block-feed: citest-images ## Block-change feed: live heights, catch-up, stall, reset, warm-key, bad header.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^TestBlockFeed_' -count=1 -v -timeout 45m

citest-escrow-funding-fallback: citest-images ## Escrow funding fallback: an oversized request moves to another escrow; 503 only once every escrow refuses.
	$(CITEST_RPC_RUN) -run '^TestGateway(MovesOversizedRequest|ReturnsRetryable503)' -count=1 -v -timeout 30m

citest-versiond-rolling-update: citest-images ## Same-version versiond rolling update and fallback.
	$(CITEST_RPC_RUN) -run 'TestVersiondRollingUpdate' -count=1 -v -timeout 30m

citest-versiond-host-evacuation: citest-images ## Router-controlled versiond host evacuation and replacement.
	$(CITEST_RPC_RUN) -run '^TestVersiondHostEvacuation$$' -count=1 -v -timeout 30m

citest-versiond-warm-cutover: citest-images ## v5 warm-cutover boot + overlap swap (recovery_complete gate).
	$(CITEST_RPC_RUN) -run 'TestVersiondWarmCutover' -count=1 -v -timeout 30m

citest-adversarial: citest-images ## Phase 9 adversarial citest (TESTENV_CITEST=1).
	$(CITEST_RPC_RUN) -run 'TestA1_|TestA2_|TestA3_|TestA4_|TestA5_' -count=1 -v -timeout 30m

citest-force-upstream-streaming: citest-images ## Force-upstream streaming citest.
	$(CITEST_RPC_RUN) -run 'TestGatewayForcedStream' -count=1 -v -timeout 60m

citest-grpc-transport: citest-images ## Phase 12b G1–G3 gRPC-only gateway citest (see docs/chain-transport-consolidation.md).
	$(CITEST_RPC_RUN) -run '^TestGateway(EscrowCreateGRPC|EscrowReadGRPC|ChatGRPCOnly)$$' -count=1 -v -timeout 30m

citest-observability: citest-images ## O1 smoke plus trace and log correlation.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run 'TestO1_ObservabilitySmoke|TestTraceLogCorrelation|TestJaegerPromtailRegression' -count=1 -v -timeout 90m

citest-dapi-correlation: citest-images ## Gateway/host/mock-dapi trace + log correlation.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^TestTraceLogCorrelationGatewayHostDapi$$' -count=1 -v -timeout 45m

citest-ml-nodes: citest-images ## Multi mock-openai pool with per-node fault targeting.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run 'TestMLNodePool_' -count=1 -v -timeout 45m

citest-height-sync: citest-images ## Height-sync container e2e against mock-dapi chainoracle (no heightsyncd).
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^(TestHeightSync_|TestContainerE2E_HeightSync_)' -count=1 -v -timeout 45m

# Current images only. Native gRPC on versiond-router:8081. No proxy container.
citest-retired-session-http: ## Ops stay, Echo session HTTP is 410, chat is gRPC.
	$(MAKE) build-devshardd
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE $(MAKE) citest-images
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE \
	$(CITEST_RPC_RUN) -run '^TestRetiredSessionHTTP$$' -count=1 -v -timeout 30m

citest-peerrpc-chat: citest-images ## Gateway chat over native gRPC on versiond-router:8081. No proxy.
	$(MAKE) build-devshardd
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE \
	$(CITEST_RPC_RUN) -run '^TestPeerRPCChat$$' -count=1 -v -timeout 30m

citest-peerrpc-ha-session: citest-images ## HA session spread: height seed + chat on two hashed escrows.
	$(MAKE) build-devshardd
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE \
	$(CITEST_RPC_RUN) -run '^TestPeerRPCHASessionSpread$$' -count=1 -v -timeout 45m

# HAProxy only, on haproxy-rpc.cfg. No compose stack.
citest-proxy-h2-idle: ## HTTP/2 PING alone does not hold an idle mux through HAProxy; an open Watch-style stream does.
	TESTENV_CITEST=1 go test ./citest/harness/ -run '^TestProxyHAProxy_H2IdleConnection$$' -count=1 -v -timeout 5m

# Current versiond and versiond-router only. A parent B1 pin cannot take the
# proxy's proto h2 dial, so the same-make citest-images ifeq must not see it.
citest-peerrpc-overlay: ## §8.3 proxy overlay hop, HTTP/1.1 fallback, and escrow stickiness.
	$(MAKE) build-devshardd
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE $(MAKE) citest-images
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE -u DEVSHARD_RPC_H2_UPGRADE \
	DEVSHARD_RPC_ENDPOINTS=$(PEER_RPC_ENDPOINTS) \
	TESTENV_PROXY_OVERLAY=1 \
	TESTENV_CITEST=1 go test -tags=testenvci ./citest/ -run '^(TestPeerRPCOverlayHop|TestH2EscrowStickiness)$$' -count=1 -v -timeout 45m

# Current images only. Same pin drop as the overlay hop.
citest-peerrpc-parity: ## §8.4 JSON / Connect HTTP/2 / native gRPC parity.
	$(MAKE) build-devshardd
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE $(MAKE) citest-images
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE -u DEVSHARD_RPC_H2_UPGRADE \
	DEVSHARD_RPC_ENDPOINTS=$(PEER_RPC_ENDPOINTS) \
	TESTENV_PROXY_OVERLAY=1 \
	TESTENV_CITEST=1 go test -tags=testenvci ./citest/ -run '^TestPeerRPCParity$$' -count=1 -v -timeout 45m

# Overlay half uses current images. The no-proxy half pins versiond from devshard/v5.
citest-peerrpc-limits: build-limits-pin ## §9 R1–R8 child budget and proxy zones.
	$(MAKE) build-devshardd
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE $(MAKE) citest-images
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE \
	TESTENV_CITEST=1 go test -tags=testenvci ./citest/ -run '^TestPeerRPCLimits' -count=1 -v -timeout 45m

# versiond-0 is pinned inside the test. versiond-1 and the router stay on this
# tree, so a parent B1 pin (TESTENV_VERSIOND_IMAGE / _ROUTER_IMAGE) must not
# reach citest-images or the test process.
citest-mixed-fleet: ## §8.2 mixed fleet, RPC on, Connect over HTTP/1.1, no proxy.
	$(MAKE) build-devshardd
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE $(MAKE) citest-images
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE \
		-u TESTENV_PROXY_OVERLAY \
		DEVSHARD_RPC_H2_UPGRADE=false \
		DEVSHARD_RPC_ENDPOINTS=$(PEER_RPC_ENDPOINTS) \
		TESTENV_CITEST=1 go test -tags=testenvci ./citest/ -run '^TestMixedFleetNoProxy$$' -count=1 -v -timeout 30m

# Manual compatibility gate: it needs both baseline images and a baseline child
# binary built from the pinned source ref. The tests intentionally use the
# current native-gRPC configuration without an HTTP/1.1 fallback.
citest-peerrpc-cross-version-compat: ## Cross-version native gRPC compatibility and regression matrix.
	$(MAKE) build-devshardd
	$(MAKE) build-baseline-infra
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE $(MAKE) citest-images
	env -u TESTENV_VERSIOND_IMAGE -u TESTENV_VERSIOND_ROUTER_IMAGE \
		TESTENV_GRPC_LEGACY_COMPAT=1 \
		TESTENV_MIXED_CHILD_BINARY=$(CURDIR)/baselines/devshardd-0.2.15-v5 \
		$(CITEST_RPC_RUN) -run '^TestPeerRPC(VersiondCompatibilityMatrix|RouterCompatibilityMatrix|RollingDeployCompatibility)$$' -count=1 -v -timeout 90m

# Local-only: 0.2.15-v5 (mock /block/*) vs 0.2.15 (omit /block/*). Real images
# ghcr.io/product-science/api:0.2.15-v5 and :0.2.15 cannot replace mock-dapi
# (mock-chain is not CometBFT). Excluded from list-citest-targets.
citest-height-sync-dapi-compat: citest-images ## Height-sync backward compat: new dapi /block/* vs old dapi 404.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^TestHeightSync_(MockDapiBlockLatest|CadenceEmitsAnchor|LegacyDapiChatCompletes)$$' -count=1 -v -timeout 45m

citest-host-ping: citest-images ## Gateway host-ping e2e (E1–E6, F3–F4); rebuilds devshardd for /clock.
	$(MAKE) build-devshardd
	$(CITEST_RPC_RUN) -run '^TestHostPing' -count=1 -v -timeout 30m

OBS_OVERLAY := $(COMPOSE_BASE) -f docker-compose.observability.yml -f docker-compose.observability.ip.yml

obs-up: ## Start base stack + observability overlay (Jaeger/Loki/Prometheus/Grafana).
	TESTENV_OTEL_ENABLED=true TESTENV_OTEL_ENDPOINT=http://jaeger:4317 \
	  docker compose $(COMPOSE_BASE) up -d --wait
	TESTENV_OTEL_ENABLED=true TESTENV_OTEL_ENDPOINT=http://jaeger:4317 \
	  docker compose $(OBS_OVERLAY) up -d

obs-down: ## Stop observability overlay (and base stack if merged).
	docker compose $(OBS_OVERLAY) down

citest-stack-build: dev-build ## Build dev images then run full stack citests.
	$(MAKE) citest-stack

test-gateway-smoke: ## Full-stack gateway smoke (TESTENV_GATEWAY_SMOKE=1; needs Docker + build-devshardd).
	TESTENV_GATEWAY_SMOKE=1 go test ./citest/ -run TestGatewayPhase7_Smoke -count=1 -v

dev-restart-mock-chain: ## Restart mock-chain under dev overlay.
	docker compose $(DEV_OVERLAY) restart mock-chain
