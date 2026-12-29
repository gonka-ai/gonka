# Agent guidelines for mlnode

The repository-wide rules in [`../AGENTS.md`](../AGENTS.md) apply; this file adds the ML node's own. Rules use MUST, SHOULD and MAY as RFC 2119 defines them.

## What the ML node does

The ML node is a GPU server that a participant's API node controls. It runs inference through vLLM and computes proof of compute (PoC), and it does nothing on its own: the API node decides which model it serves and when it computes.

- `packages/api` is the FastAPI control server under `/api/v1` (`src/api/app.py`, `routes.py`). `/inference/up` and `/inference/down` start and stop the vLLM runner (`InferenceManager` in `src/api/inference/manager.py`); `/inference/pow/...` (`pow_v2_routes.py`) starts, stops and reports PoC generation; `/state`, `/stop`, `/versions` and the health routes report and control the node. The API node calls them from `decentralized-api/mlnodeclient/`, and the ML node posts PoC artifacts back to the API node.
- `packages/pow` holds the PoC computation and its service (`src/pow/compute/`, `src/pow/service/`). `packages/common` holds shared managers and helpers, and `packages/benchmarks` holds the validation benchmarks. `packages/client` holds a notebook only.
- Other participants' validators re-run PoC samples and compare the results, so what the node computes is part of the protocol (see the PoC specs under [`../proposals/poc/`](../proposals/poc/)).

## Build and test

All packages are Poetry projects (`pyproject.toml`) supporting Python 3.12 to 3.14. No Python linter or formatter is configured; match the style, type hints and test layout of the package you change.

```sh
cd mlnode && make setup-dev-env                          # once: poetry install
cd mlnode/packages/<package> && make unit-tests-local    # pytest -v tests/unit; packages api, benchmarks and pow have a Makefile, common has none
cd mlnode/packages/<package> && make unit-tests          # the same in Docker
```

- Unit tests need no GPU and no network. Tests that need a GPU go under `tests/unit-gpu`, and tests that need running services under `tests/integration` (`make integration-tests`, Docker and a GPU).
- No workflow runs the ML node tests on a pull request, so you MUST run them yourself and paste the result lines into the PR. A workflow file under `mlnode/.github/` is never read by GitHub.
- Docs live in [`docs/`](./docs/), in each package's `README.md` and in `packages/*/docs/`, where `make generate-docs` regenerates `openapi.json` from the FastAPI application. The root `AGENTS.md` "Docs" section says what goes where.
- To check a deployed ML node end to end against a known-good PoC reference for one model, follow [`../skills/mlnode-validate/SKILL.md`](../skills/mlnode-validate/SKILL.md); it needs a GPU host.

## How the image is built

The ML node image is `packages/api/Dockerfile`, built from `mlnode/` as the context. It does not build vLLM: it starts `FROM` the official vLLM image, copies the changed `.py` files of the fork over it and adds the plugin and the Python packages of this directory. Three repositories take part.

- The vLLM fork, [`gonka-ai/vllm`](https://github.com/gonka-ai/vllm) (branch `release/v0.36-decode-int`), is vLLM 0.36.0 plus the residual that has no public hook: the PoC calls in the scheduler and the V2 model runner, enforced tokens, `logprobs_mode` per request and the seeded noise that inference validation recomputes. Only `.py` files change.
- The plugin, [`gonka-ai/gonka-vllm-plugins`](https://github.com/gonka-ai/gonka-vllm-plugins) (branch `decode/vlm036`), is the Python package `gonka-poc`. The fork imports it: the PoC HTTP routes under `/api/v1/pow/*`, the 503 gate and the PoC transforms in the model come from it. It runs the DECODE scheme only and answers HTTP 400 to a PREFILL request. `gonka_poc.worker.PoCWorkerExtension` is an empty class, kept because the runner passes its name.
- This repository (`mlnode/`) adds the control server and the runner that starts vLLM.

The pieces meet in these places:

- `ARG VLLM_BASE_IMAGE` at the top of `packages/api/Dockerfile` pins the official image by tag and digest and is the only place the vLLM version is chosen. `ARG VLLM_FORK_REF` pins the fork commit; the fork branch starts at the commit the official image is built from, so the `base` stage copies only the files the fork changes and prints their names.
- The image has one Python, the 3.14 of the official image, and two environments. vLLM and the plugin are in the system site-packages (`/usr/bin/python3`, `VLLM_PYTHON_PATH` in `runner.py`). The packages of this directory have their own versions of torch and other libraries in `packages/api/.venv`.
- The `base` stage ends with a check that fails the build when the image is not the expected one: `vllm.__version__` starts with `ARG EXPECTED_VLLM_VERSION`, the plugin has a shim for this vLLM and the fork files are in place. The plugin version is `ARG GONKA_POC_REF`, a commit or a tag.
- The `builder` stage creates `packages/api/.venv` and installs into it with `poetry install` (the Poetry version is `POETRY_VERSION` in the same stage); the `app` stage copies it with the sources of `api`, `pow` and `common`, sets `PYTHONPATH` and the entrypoint `entrypoint.sh`; the `test` stage is what the compose services for unit and integration tests use. The `pow` Dockerfile is separate and still starts from `ghcr.io/gonka-ai/vllm:v0.9.1-poc-v2-post6-blackwell-sm120`.
- `ENV MLNODE_VLLM_MODULE` in the `app` stage selects which module `VLLMRunner` starts with `python -m` (`packages/api/src/api/inference/vllm/runner.py`); it is `vllm.entrypoints.openai.api_server`, which is also the runner's default. The runner also passes `--worker-extension-cls gonka_poc.worker.PoCWorkerExtension` (`WORKER_EXTENSION_CLASS`) and `--scheduling-policy priority` unless the caller already gave them.

Build and run the image from `mlnode/`; a build needs Docker with BuildKit and pulls the official vLLM image from Docker Hub and the fork and the plugin from GitHub, running it needs an NVIDIA GPU:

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

- A new vLLM minor version: rebase the fork's residual on the commit of the official image; the plugin needs a `_compat/v0_<minor>.py` shim registered in `_DISPATCH` (`src/gonka_poc/_compat/__init__.py`, which raises on an unlisted minor) and a new `vllm` range in its `pyproject.toml`. Then set `VLLM_BASE_IMAGE`, `VLLM_FORK_REF`, `EXPECTED_VLLM_VERSION` and `GONKA_POC_REF` and run the build. The list of copied files in the build log must be the list of files the fork changes; a longer list means that the fork starts at another commit than the image.
- A new fork commit or plugin version only: change `VLLM_FORK_REF` or `GONKA_POC_REF`.
- If the plugin renames its worker extension or router module, change `WORKER_EXTENSION_CLASS` in `runner.py` and `MLNODE_VLLM_MODULE` in the Dockerfile with it. If a bump changes vLLM flags or metrics the runner uses, change `runner.py` and its tests under `packages/api/tests/unit/` in the same pull request.
- A bump changes what PoC computes or inference output, so it is a protocol change under the rules below.
- The `packages/pow` image is not part of this: it keeps its `v0.9.1` base image until someone moves it.

## Rules and pitfalls

- A change to what PoC computes, its numeric precision or its output format changes what validators accept, so it is a protocol change: it MUST link a proposal and state in the PR how hosts on the old and new versions are validated during the rollout. The same holds for inference output that validators compare.
- The API the API node calls is versioned, and an old and a new ML node version are deployed side by side during a rollout. A change to an endpoint MUST keep the previous version working; `packages/api/tests/unit/test_backward_compatibility.py` holds the existing compatibility tests.
- Protobuf definitions shared with the chain and the API node (`network_node.proto`) are not edited here alone; `CONTRIBUTING.md`, "Protobufs", describes where they live and how they are copied.
- You MUST NOT run the release targets (`make release`, `make push-release`, `make push-latest`) unless the person running you asked for a release; they push images and tags.
