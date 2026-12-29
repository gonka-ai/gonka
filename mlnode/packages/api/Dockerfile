# syntax=docker/dockerfile:1.4
################################################################################
# Python 3.14, CUDA 13.2. The commit it is built from is the base of VLLM_FORK_REF.
ARG VLLM_BASE_IMAGE=vllm/vllm-openai:v0.36.0@sha256:690e6f539ad5745f0637f6eb0aff180733778e80c3a15fbed66952b131456aa2
ARG MLNODE_RELEASE_VERSION=unknown
ARG EXPECTED_VLLM_VERSION=0.36.0
FROM ${VLLM_BASE_IMAGE} AS base
ARG EXPECTED_VLLM_VERSION

# Do not install python3-pip: it moves /usr/bin/python3 away from the Python of vLLM.
RUN --mount=type=cache,target=/var/lib/apt/lists \
    apt-get update && apt-get install -y --no-install-recommends \
    curl \
    build-essential \
    zlib1g-dev \
    && rm -rf /var/lib/apt/lists/* \
    && curl -fLO https://github.com/openssl/openssl/releases/download/OpenSSL_1_1_1u/openssl-1.1.1u.tar.gz \
    && tar -xzf openssl-1.1.1u.tar.gz \
    && cd openssl-1.1.1u \
    && ./config --prefix=/usr/local/openssl-1.1 \
                --openssldir=/usr/local/openssl-1.1/ssl \
    && make -j"$(nproc)" \
    && make install \
    && cd .. \
    && rm -rf openssl-1.1.1u.tar.gz openssl-1.1.1u

ENV PATH="/usr/local/openssl-1.1/bin:${PATH}" \
    LD_LIBRARY_PATH="/usr/local/openssl-1.1/lib:$LD_LIBRARY_PATH"

# The .py files that gonka-ai/vllm, branch release/v0.36-decode-int, changes over vLLM 0.36.0.
ARG VLLM_FORK_REF=c3355d28d72d601cb6e98ca5ffadd14e00c00d8a
RUN SITE=$(python3 -c "import sysconfig; print(sysconfig.get_path('platlib'))") \
    && mkdir /tmp/fork \
    && curl -fsSL "https://codeload.github.com/gonka-ai/vllm/tar.gz/${VLLM_FORK_REF}" \
       | tar -xz -C /tmp/fork --strip-components=1 --wildcards '*/vllm/*.py' \
    && cd /tmp/fork \
    && find vllm -name '*.py' | while read -r f; do \
         cmp -s "$f" "$SITE/$f" || { echo "fork: $f"; install -Dm644 "$f" "$SITE/$f" || exit 1; }; \
       done \
    && rm -rf /tmp/fork

# Deeper shm broadcast rings (~1.3 GiB more /dev/shm per engine).
ENV VLLM_MQ_MAX_CHUNKS=64

# Decode PoC artifacts depend on this version: nodes that validate each other need compatible ones.
ARG GONKA_POC_REF=d979c106644455b983b756b421caa1edba3c7357
RUN python3 -m pip install --no-cache-dir --no-deps \
      "gonka-poc @ https://github.com/gonka-ai/gonka-vllm-plugins/archive/${GONKA_POC_REF}.tar.gz" \
    && python3 -m pip install --no-cache-dir "aiohttp>=3.9" "scipy>=1.10"

# vLLM pins llguidance below 1.8. Those versions expand the bounds of JSON-schema arrays in memory
# while the server validates a request, so one request with a large minItems stops the server.
RUN python3 -m pip install --no-cache-dir --no-deps llguidance==1.9.1

RUN python3 -c "import vllm; assert vllm.__version__.startswith('${EXPECTED_VLLM_VERSION}'), vllm.__version__" \
    && python3 -c "from gonka_poc.worker import PoCWorkerExtension; from gonka_poc._compat import current; current()" \
    && python3 -c "import vllm.v1.worker.gpu.sample.enforced_tokens"

################################################################################
FROM base AS builder

ENV POETRY_VERSION=2.5.4 \
    PYTHONUNBUFFERED=1 \
    POETRY_NO_INTERACTION=1 \
    DEBIAN_FRONTEND=noninteractive

RUN python3 -m venv /opt/poetry \
    && /opt/poetry/bin/pip install "poetry==$POETRY_VERSION"

WORKDIR /app

COPY packages/pow/pyproject.toml packages/pow/poetry.lock packages/pow/README.md \
    /app/packages/pow/
COPY packages/api/pyproject.toml packages/api/poetry.lock packages/api/README.md \
    /app/packages/api/
COPY packages/common/pyproject.toml packages/common/poetry.lock packages/common/README.md \
    /app/packages/common/

RUN mkdir -p /app/packages/api/src/api \
        && touch /app/packages/api/src/api/__init__.py \
    && mkdir -p /app/packages/pow/src/pow \
        && touch /app/packages/pow/src/pow/__init__.py \
    && mkdir -p /app/packages/common/src/common \
        && touch /app/packages/common/src/common/__init__.py

RUN --mount=type=cache,target=/root/.cache/pip \
    --mount=type=cache,target=/root/.cache/pypoetry \
    python3 -m venv /app/packages/api/.venv \
    && . /app/packages/api/.venv/bin/activate \
    && cd /app/packages/api \
    && /opt/poetry/bin/poetry install --no-interaction

################################################################################
FROM base AS app
ARG MLNODE_RELEASE_VERSION
COPY --from=builder /app/packages/api/.venv /app/packages/api/.venv

COPY packages/api/src /app/packages/api/src

COPY packages/pow/src /app/packages/pow/src
COPY packages/pow/resources /app/packages/pow/resources
COPY packages/pow/scripts /app/packages/pow/scripts

COPY packages/common/src /app/packages/common/src

ENV PYTHONPATH="/app:/app/packages/api/src" \
    MLNODE_RELEASE_VERSION="${MLNODE_RELEASE_VERSION}" \
    LD_LIBRARY_PATH="/lib/x86_64-linux-gnu:${LD_LIBRARY_PATH}" \
    MLNODE_VLLM_MODULE="vllm.entrypoints.openai.api_server" \
    TRITON_PTXAS_PATH="/usr/local/cuda/bin/ptxas" \
    VLLM_RUNNER_TIMEOUT=3600 \
    VLLM_V1_OUTPUT_PROC_CHUNK_SIZE=32

LABEL org.opencontainers.image.version="${MLNODE_RELEASE_VERSION}"

COPY packages/api/entrypoint.sh /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh
WORKDIR /app

ENTRYPOINT ["/app/entrypoint.sh"]


################################################################################
FROM builder AS test

RUN --mount=type=cache,target=/root/.cache/pip \
    --mount=type=cache,target=/root/.cache/pypoetry \
    . /app/packages/api/.venv/bin/activate \
    && cd /app/packages/api/ \
    && /opt/poetry/bin/poetry install --with dev

COPY packages/api/src /app/packages/api/src
COPY packages/pow/src /app/packages/pow/src
COPY packages/pow/resources /app/packages/pow/resources
COPY packages/pow/scripts /app/packages/pow/scripts

COPY packages/common/src /app/packages/common/src

COPY packages/api/tests /app/packages/api/tests
COPY packages/pow/tests /app/packages/pow/tests

ENV PYTHONPATH="${PYTHONPATH}:/app/packages/api/src"

COPY packages/api/entrypoint.sh /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh
WORKDIR /app

ENTRYPOINT ["/app/entrypoint.sh"]
