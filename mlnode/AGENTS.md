# Agent guidelines for mlnode

The repository-wide rules in [`../AGENTS.md`](../AGENTS.md) apply; this file adds the ML node's own. Rules use MUST, SHOULD and MAY as RFC 2119 defines them.

## What the ML node does

The ML node is a GPU server that a participant's API node controls. It runs inference through vLLM and computes proof of compute (PoC), and it does nothing on its own: the API node decides which model it serves and when it computes.

- `packages/api` is the FastAPI control server under `/api/v1` (`src/api/app.py`, `routes.py`). `/inference/up` and `/inference/down` start and stop the vLLM runner (`InferenceManager` in `src/api/inference/manager.py`); `/inference/pow/...` (`pow_v2_routes.py`) starts, stops and reports PoC generation; `/state`, `/stop`, `/versions` and the health routes report and control the node. The API node calls them from `decentralized-api/mlnodeclient/`, and the ML node posts PoC artifacts back to the API node.
- `packages/pow` holds the PoC computation and its service (`src/pow/compute/`, `src/pow/service/`). `packages/common` holds shared managers and helpers, `packages/benchmarks` the validation benchmarks, and `packages/train` distributed training. `packages/client` holds a notebook only.
- Other participants' validators re-run PoC samples and compare the results, so what the node computes is part of the protocol (see the PoC specs under [`../proposals/poc/`](../proposals/poc/)).

## Build and test

All packages are Poetry projects (`pyproject.toml`) supporting Python 3.10 to 3.13. No Python linter or formatter is configured; match the style, type hints and test layout of the package you change.

```sh
cd mlnode && make setup-dev-env                          # once: poetry install
cd mlnode/packages/<package> && make unit-tests-local    # pytest -v tests/unit; packages api, benchmarks, pow and train have a Makefile, common has none
cd mlnode/packages/<package> && make unit-tests          # the same in Docker
```

- Unit tests need no GPU and no network. Tests that need a GPU go under `tests/unit-gpu`, and tests that need running services under `tests/integration` (`make integration-tests`, Docker and a GPU).
- No workflow runs the ML node tests on a pull request, so you MUST run them yourself and paste the result lines into the PR. A workflow file under `mlnode/.github/` is never read by GitHub.
- Docs live in [`docs/`](./docs/), in each package's `README.md` and in `packages/*/docs/`, where `make generate-docs` regenerates `openapi.json` from the FastAPI application. The root `AGENTS.md` "Docs" section says what goes where.
- To check a deployed ML node end to end against a known-good PoC reference for one model, follow [`../skills/mlnode-validate/SKILL.md`](../skills/mlnode-validate/SKILL.md); it needs a GPU host.

## How the image is built

The ML node image is `packages/api/Dockerfile`, built from `mlnode/` as the context. It does not build vLLM: it starts `FROM` a prebuilt vLLM image and adds the Python packages of this directory on top. Three repositories take part.

- The vLLM fork, [`gonka-ai/vllm`](https://github.com/gonka-ai/vllm) (branch `release/v0.30-decode-int`), is stock vLLM plus the PoC residual that has no public hook: edited `.py` files of the `vllm` package. `docker/Dockerfile.gonka-poc` builds the image (`docker build -f docker/Dockerfile.gonka-poc -t vllm-poc:0.30.0 .`): it starts from `vllm/vllm-openai:v0.30.0`, refuses to continue unless the installed `vllm.__version__` starts with `EXPECTED_VLLM_VERSION`, copies the fork's `vllm/**/*.py` over the installed package, and installs the plugin with `pip install` from `https://github.com/${GONKA_POC_REPO}/archive/refs/tags/${GONKA_POC_REF}.tar.gz` (defaults `gonka-ai/gonka-vllm-plugins` and `v0.2.1`). The fork has no workflow that publishes the image; the published images are `ghcr.io/gonka-ai/vllm:<tag>`.
- The plugin, [`gonka-ai/gonka-vllm-plugins`](https://github.com/gonka-ai/gonka-vllm-plugins) (tag `v0.2.2`), is the Python package `gonka-poc` (`pyproject.toml`: `vllm>=0.25.0,<0.31`). Its `vllm.general_plugins` entry point `gonka_poc.plugin:register` is loaded by vLLM itself in every vLLM process. It also provides the worker extension `gonka_poc.worker.PoCWorkerExtension` (`src/gonka_poc/worker/extension.py`), the PoC HTTP router `gonka_poc.entrypoint.api_router` (script `gonka-vllm-serve`, routes under `/api/v1/pow/*`) and one `src/gonka_poc/_compat/v0_<minor>.py` shim per supported vLLM minor version (0.25, 0.28 and 0.30).
- This repository (`mlnode/`) adds the control server and the runner that starts vLLM. `gonka_poc` is already inside the base image; the `base` stage reinstalls it at the tag `GONKA_POC_REF`.

The pieces meet in these places:

- `ARG VLLM_BASE_IMAGE` at the top of `packages/api/Dockerfile` pins the fork image by tag and digest and chooses the vLLM version. The tag has the form `v<vLLM version>-poc-<fork commit>-<plugin commit>`, so it names the vLLM version, the fork commit and the plugin commit the image was built from. `ARG VLLM_FORK_REF` in the `base` stage names a later fork commit; the stage copies from it the `.py` files that changed after the base image.
- The `base` stage ends with a check that fails the build when the image is not the expected one: `vllm.__version__` starts with `ARG EXPECTED_VLLM_VERSION`, `from gonka_poc.worker import PoCWorkerExtension` works and `vllm.envs.VLLM_USE_V2_MODEL_RUNNER` is false. The same stage reinstalls the plugin with `pip install --no-deps --force-reinstall` at the tag `ARG GONKA_POC_REF`, so the plugin version is set in two places, the base image and the Dockerfile.
- The `builder` stage creates `packages/api/.venv` with `python3 -m venv` and installs into it with `poetry install` (the Poetry version is `POETRY_VERSION` in the same stage); the `app` stage copies it with the sources of `api`, `pow`, `train` and `common`, sets `PYTHONPATH` and the entrypoint `entrypoint.sh`; the `test` stage is what the compose services for unit and integration tests use. The `pow` and `train` Dockerfiles are separate and still start from `ghcr.io/gonka-ai/vllm:v0.9.1-poc-v2-post6-blackwell-sm120`.
- `ENV MLNODE_VLLM_MODULE` in the `app` stage selects which module `VLLMRunner` starts with `python -m` (`packages/api/src/api/inference/vllm/runner.py`); it is `vllm.entrypoints.openai.api_server`, which is also the runner's default. The runner also passes `--worker-extension-cls gonka_poc.worker.PoCWorkerExtension` (`WORKER_EXTENSION_CLASS`) and `--scheduling-policy priority` unless the caller already gave them.
- `ENV VLLM_V1_OUTPUT_PROC_CHUNK_SIZE=32` in the `app` stage makes the vLLM API server pause after each 32 outputs. With the vLLM default of 128 it can drain a long queue without a pause, and `/health` does not answer during that time.

Build and run the image from `mlnode/`; a build needs Docker with BuildKit and pulls the base image from `ghcr.io`, running it needs an NVIDIA GPU:

```sh
cd mlnode && make build-release                       # builds --target app, tags ghcr.io/gonka-ai/mlnode:<git describe> and the ghcr.io/product-science/mlnode alias, pushes nothing
cd mlnode && docker build -f packages/api/Dockerfile --target app \
  --build-arg MLNODE_RELEASE_VERSION=dev \
  --build-arg VLLM_BASE_IMAGE=<vllm image tag@digest> -t mlnode:local .   # a different base image, for example a local build of the fork
cd mlnode && make setup-envs                          # writes .env files; fill in CACHE_DIR and HF_TOKEN, then: source .env
docker compose -f packages/api/docker-compose.yml up --build server      # the control server listens on port 8080 inside the compose network (the service publishes no port), GPU_DEVICE_ID picks the GPU (default 0)
```

Hosts run the published image: `deploy/join/docker-compose.mlnode.yml` pins it in `MLNODE_IMAGE`.

When you bump vLLM or the plugin, change these in the same pull request and say in it which fork commit and plugin tag the image carries:

- A new vLLM minor version: rebase the fork's residual and publish a new `ghcr.io/gonka-ai/vllm` image from its `docker/Dockerfile.gonka-poc`; the plugin needs a `_compat/v0_<minor>.py` shim registered in `_DISPATCH` (`src/gonka_poc/_compat/__init__.py`, which raises on an unlisted minor) and a wider `vllm` range in its `pyproject.toml`. Then set the new tag and digest in `ARG VLLM_BASE_IMAGE` and the expected version in `ARG EXPECTED_VLLM_VERSION`, and run the build: the check is the only gate that the image matches.
- A new fork commit with `.py` changes only: publish a new base image and remove the `VLLM_FORK_REF` step, or move `VLLM_FORK_REF` and list in that step every `vllm/**/*.py` file that differs from the base image.
- A new plugin tag only: tag it in `gonka-vllm-plugins`, then change `GONKA_POC_REF` in `packages/api/Dockerfile`, and in the fork's `docker/Dockerfile.gonka-poc` when the fork image is rebuilt.
- If the plugin renames its worker extension or router module, change `WORKER_EXTENSION_CLASS` in `runner.py` and `MLNODE_VLLM_MODULE` in the Dockerfile with it. If a bump changes vLLM flags or metrics the runner uses, change `runner.py` and its tests under `packages/api/tests/unit/` in the same pull request.
- A bump changes what PoC computes or inference output, so it is a protocol change under the rules below.
- `packages/pow` and `packages/train` are not part of this: they keep their `v0.9.1` base image until someone moves them.

## Rules and pitfalls

- A change to what PoC computes, its numeric precision or its output format changes what validators accept, so it is a protocol change: it MUST link a proposal and state in the PR how hosts on the old and new versions are validated during the rollout. The same holds for inference output that validators compare.
- The API the API node calls is versioned, and an old and a new ML node version are deployed side by side during a rollout. A change to an endpoint MUST keep the previous version working; `packages/api/tests/unit/test_backward_compatibility.py` holds the existing compatibility tests.
- Protobuf definitions shared with the chain and the API node (`network_node.proto`) are not edited here alone; `CONTRIBUTING.md`, "Protobufs", describes where they live and how they are copied.
- You MUST NOT run the release targets (`make release`, `make push-release`, `make push-latest`) unless the person running you asked for a release; they push images and tags.
