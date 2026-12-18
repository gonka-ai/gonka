#!/bin/sh
set -eu

# Official CosmWasm wasmvm v3.0.10 (Wasmer 7.6.0: Singlepass compile-stall fix,
# GHSA-w8cf-q8hp-4933). Checksums from the release's checksums.txt.
LIBWASMVM_AARCH64_URL=https://github.com/CosmWasm/wasmvm/releases/download/v3.0.10/libwasmvm_muslc.aarch64.a
LIBWASMVM_AARCH64_SHA256=c580240c4c81862687bd3e28722d046511d74c3c73544d1df2886f6b13e89690
LIBWASMVM_X64_URL=https://github.com/CosmWasm/wasmvm/releases/download/v3.0.10/libwasmvm_muslc.x86_64.a
LIBWASMVM_X64_SHA256=6b61a55dc23ce9d045faf0e1e36c3b8d78c45e957be9c6be94eb51c9f18a4406
LIBWASMVM_DARWIN_URL=https://github.com/CosmWasm/wasmvm/releases/download/v3.0.10/libwasmvmstatic_darwin.a
LIBWASMVM_DARWIN_SHA256=a0bc4dd9e41be82deb18517914cba47eacb01701c3b733cf9f926ad8a8904a5a

if [ "${1:-}" = "print" ]; then
  case "${2:-}" in
    LIBWASMVM_AARCH64_URL) printf '%s\n' "$LIBWASMVM_AARCH64_URL" ;;
    LIBWASMVM_AARCH64_SHA256) printf '%s\n' "$LIBWASMVM_AARCH64_SHA256" ;;
    LIBWASMVM_X64_URL) printf '%s\n' "$LIBWASMVM_X64_URL" ;;
    LIBWASMVM_X64_SHA256) printf '%s\n' "$LIBWASMVM_X64_SHA256" ;;
    LIBWASMVM_DARWIN_URL) printf '%s\n' "$LIBWASMVM_DARWIN_URL" ;;
    LIBWASMVM_DARWIN_SHA256) printf '%s\n' "$LIBWASMVM_DARWIN_SHA256" ;;
    *) echo "unknown libwasmvm pin: ${2:-}" >&2; exit 1 ;;
  esac
  exit 0
fi

if [ "${GOARCH:-}" = "arm64" ]; then
  wget -O /lib/libwasmvm_muslc.aarch64.a "$LIBWASMVM_AARCH64_URL"
  echo "$LIBWASMVM_AARCH64_SHA256 /lib/libwasmvm_muslc.aarch64.a" | sha256sum -c
  ln -sf /lib/libwasmvm_muslc.aarch64.a /lib/libwasmvm_muslc.a
  rm -f "/go/pkg/mod/github.com/!cosm!wasm/wasmvm/v3@v3.0.9/internal/api/libwasmvm.aarch64.so"
else
  wget -O /lib/libwasmvm_muslc.x86_64.a "$LIBWASMVM_X64_URL"
  echo "$LIBWASMVM_X64_SHA256 /lib/libwasmvm_muslc.x86_64.a" | sha256sum -c
  ln -sf /lib/libwasmvm_muslc.x86_64.a /lib/libwasmvm_muslc.a
  rm -f "/go/pkg/mod/github.com/!cosm!wasm/wasmvm/v3@v3.0.9/internal/api/libwasmvm.x86_64.so"
fi
