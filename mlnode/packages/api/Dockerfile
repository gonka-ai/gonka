# syntax=docker/dockerfile:1.4
################################################################################
ARG VLLM_BASE_IMAGE=ghcr.io/gonka-ai/vllm:v0.30.0-poc-91099f9-e6988c0@sha256:70320ede0db27ce6c2c3ee73bc7397e3953b936ac93606296b9c0e184188cd5e
ARG MLNODE_RELEASE_VERSION=unknown
ARG EXPECTED_VLLM_VERSION=0.30.0
FROM ${VLLM_BASE_IMAGE} AS base
ARG EXPECTED_VLLM_VERSION

RUN --mount=type=cache,target=/var/lib/apt/lists \
    --mount=type=cache,target=/root/.cache/pip \
    apt-get update && apt-get install -y --no-install-recommends \
    curl \
    python3-pip \
    build-essential \
    checkinstall \
    zlib1g-dev \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --upgrade "setuptools<81" pip \
    && pip install --upgrade --ignore-installed wheel \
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

# The vLLM files that gonka-ai/vllm changed after the commit in VLLM_BASE_IMAGE (91099f9).
ARG VLLM_FORK_REF=3a35bbd2e93d0f5ed66719a86bbed05625e906ac
RUN VLLM_DIR=$(python3 -c "import os, vllm; print(os.path.dirname(vllm.__file__))") \
    && for f in \
         entrypoints/openai/chat_completion/serving.py \
         parser/engine/parser_engine.py \
         parser/engine/parser_engine_config.py \
         parser/glm47_moe.py \
         parser/minimax_m2.py \
         v1/engine/output_processor.py \
         v1/worker/gpu_input_batch.py; do \
         curl -fsSL -o "$VLLM_DIR/$f" "https://raw.githubusercontent.com/gonka-ai/vllm/${VLLM_FORK_REF}/vllm/$f" \
           && python3 -m py_compile "$VLLM_DIR/$f" || exit 1; \
       done

# gonka-poc over the one in VLLM_BASE_IMAGE (e6988c0). Decode PoC artifacts depend on this version:
# nodes that validate each other need the same one.
ARG GONKA_POC_REF=v0.2.2
RUN pip install --no-cache-dir --no-deps --force-reinstall \
    "gonka-poc @ https://github.com/gonka-ai/gonka-vllm-plugins/archive/refs/tags/${GONKA_POC_REF}.tar.gz"

RUN ln -sf /usr/local/cuda/targets/x86_64-linux/lib/libnvrtc.so.13 \
        /usr/local/cuda/lib64/libnvrtc.so \
    && ln -sf /usr/local/cuda/targets/x86_64-linux/lib/libnvrtc.so.13 \
        /usr/local/lib/libnvrtc.so \
    && ldconfig \
    && python3 -c "import vllm; assert vllm.__version__.startswith('${EXPECTED_VLLM_VERSION}'), vllm.__version__" \
    && python3 -c "from gonka_poc.worker import PoCWorkerExtension; import vllm.envs as e; assert not e.VLLM_USE_V2_MODEL_RUNNER"

################################################################################
FROM base AS builder

ENV POETRY_VERSION=2.0.1 \
    PYTHONUNBUFFERED=1 \
    POETRY_NO_INTERACTION=1 \
    DEBIAN_FRONTEND=noninteractive

RUN pip install --upgrade pip && \
    pip install "poetry==$POETRY_VERSION"

WORKDIR /app

COPY packages/pow/pyproject.toml packages/pow/poetry.lock packages/pow/README.md \
    /app/packages/pow/
COPY packages/train/pyproject.toml packages/train/poetry.lock packages/train/README.md \
    /app/packages/train/
COPY packages/api/pyproject.toml packages/api/poetry.lock packages/api/README.md \
    /app/packages/api/
COPY packages/common/pyproject.toml packages/common/poetry.lock packages/common/README.md \
    /app/packages/common/

COPY packages/train/third_party /app/packages/train/third_party

RUN mkdir -p /app/packages/api/src/api \
        && touch /app/packages/api/src/api/__init__.py \
    && mkdir -p /app/packages/pow/src/pow \
        && touch /app/packages/pow/src/pow/__init__.py \
    && mkdir -p /app/packages/train/src/zeroband \
        && touch /app/packages/train/src/zeroband/__init__.py \
    && mkdir -p /app/packages/common/src/common \
        && touch /app/packages/common/src/common/__init__.py

RUN --mount=type=cache,target=/root/.cache/pip \
    --mount=type=cache,target=/root/.cache/pypoetry \
    python3 -m venv /app/packages/api/.venv \
    && . /app/packages/api/.venv/bin/activate \
    && cd /app/packages/api \
    && poetry install --no-interaction

################################################################################
FROM base AS app
ARG MLNODE_RELEASE_VERSION
COPY --from=builder /app/packages/api/.venv /app/packages/api/.venv

COPY packages/api/src /app/packages/api/src

COPY packages/pow/src /app/packages/pow/src
COPY packages/pow/resources /app/packages/pow/resources
COPY packages/pow/scripts /app/packages/pow/scripts

COPY packages/train/src /app/packages/train/src
COPY packages/train/scripts /app/packages/train/scripts
COPY packages/train/resources /app/packages/train/resources

COPY packages/common/src /app/packages/common/src

ENV PYTHONPATH="/app:/app/packages/api/src" \
    MLNODE_RELEASE_VERSION="${MLNODE_RELEASE_VERSION}" \
    LD_LIBRARY_PATH="/lib/x86_64-linux-gnu:${LD_LIBRARY_PATH}" \
    MLNODE_VLLM_MODULE="vllm.entrypoints.openai.api_server" \
    TRITON_PTXAS_PATH="/usr/local/cuda/bin/ptxas" \
    VLLM_ALLOW_INSECURE_SERIALIZATION=1 \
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
    cd /app/packages/api/ \
    && poetry install --with dev \
    && . /app/packages/api/.venv/bin/activate

COPY packages/api/src /app/packages/api/src
COPY packages/pow/src /app/packages/pow/src
COPY packages/pow/resources /app/packages/pow/resources
COPY packages/pow/scripts /app/packages/pow/scripts

COPY packages/train/src /app/packages/train/src
COPY packages/train/scripts /app/packages/train/scripts
COPY packages/train/resources /app/packages/train/resources

COPY packages/common/src /app/packages/common/src

COPY packages/api/tests /app/packages/api/tests
COPY packages/pow/tests /app/packages/pow/tests
COPY packages/train/tests /app/packages/train/tests

ENV PYTHONPATH="${PYTHONPATH}:/app/packages/api/src"

COPY packages/api/entrypoint.sh /app/entrypoint.sh
RUN chmod +x /app/entrypoint.sh
WORKDIR /app

ENTRYPOINT ["/app/entrypoint.sh"]
