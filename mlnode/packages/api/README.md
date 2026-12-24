# MLNode

IMPORTNAT NOTE: Repo is originally named pow. Right after cloning, rename directory to mlnode.

## Setup

1. Set up .env in root, packages/api, packages/pow, packages/train with the following (path below is an example):
```
PROJECT_ROOT=/mnt/ramdisk/tamaz/mlnode
```

2. Set up env variables in packages/train/.env:
```
HF_TOKEN=
WANDB_API_KEY=
WANDB_ENTITY=
ZERO_BAND_LOG_LEVEL=DEBUG
ZERO_BAND_LOG_ALL_RANK=true
```

3. Build docker image from root

```
source .env
docker build $PROJECT_ROOT/ -t comb-test -f $PROJECT_ROOT/packages/api/Dockerfile
```

4. Run server and then tests

```
docker compose run server
```

```
docker compose run pow-api-test
```

```
docker compose run train-api-test
```

## Render endpoint for usage checks

CPU verifiers call `POST /v1/chat/completions/render` to count tokens. At API startup the runner checks the installed vLLM version once per interpreter path (`VLLM_PYTHON_PATH`, default `/usr/bin/python3.12`) and caches the result, including a failed probe, for the life of the API process. For vLLM 0.30 and later it removes `--enable-scale-out`, `--no-enable-scale-out` and `--disable-scale-out` from `models.<model-id>.args`, including the underscore spellings, and supplies `--enable-scale-out` once. Older versions keep their configured arguments and reject the flag.

If the log says `Could not determine vLLM version`, the runner leaves the arguments unchanged. Check the interpreter and its installed vLLM package before adding the flag manually. Only add it for vLLM 0.30 or later. Use the [render request](../../../devshard/docs/upgrade.md#mlnode-render-for-cpu-usage-checks) to check the route and model.







