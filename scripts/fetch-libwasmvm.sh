#!/bin/sh
set -eu

# Official CosmWasm wasmvm v2.2.11 (Wasmer 7.6.0: Singlepass compile-stall fix,
# GHSA-w8cf-q8hp-4933). Checksums from the release's checksums.txt.
LIBWASMVM_AARCH64_URL=https://github.com/CosmWasm/wasmvm/releases/download/v2.2.11/libwasmvm_muslc.aarch64.a
LIBWASMVM_AARCH64_SHA256=02b482476754fc1c7ad04f98710de840b2b2d48eb08d427243b1580780fa4200
LIBWASMVM_X64_URL=https://github.com/CosmWasm/wasmvm/releases/download/v2.2.11/libwasmvm_muslc.x86_64.a
LIBWASMVM_X64_SHA256=fddb681e52fcc409b2bd51af1f4e9692506d0617ce6095f37a8fc66f1b5cf3b6
LIBWASMVM_DARWIN_URL=https://github.com/CosmWasm/wasmvm/releases/download/v2.2.11/libwasmvmstatic_darwin.a
LIBWASMVM_DARWIN_SHA256=c1d76c90ebd51427eb505a6d084bbfeec7f2d0613525dfd24670000096c8ba74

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
else
  wget -O /lib/libwasmvm_muslc.x86_64.a "$LIBWASMVM_X64_URL"
  echo "$LIBWASMVM_X64_SHA256 /lib/libwasmvm_muslc.x86_64.a" | sha256sum -c
  ln -sf /lib/libwasmvm_muslc.x86_64.a /lib/libwasmvm_muslc.a
fi
