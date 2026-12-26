.PHONY: generate generate-proto generate-queryapi build test check-gen ci-testenv-runtimeconfig

generate: generate-proto generate-queryapi

generate-proto:
	go generate ./nodemanager/...

generate-queryapi:
	go generate ./queryapi/...

build:
	go build ./...
	cd safemath && go build ./...

test:
	go test ./... -v
	cd safemath && go test ./... -v

# Phase 11 — runtimeconfig server + client unit tests (testenv CI).
ci-testenv-runtimeconfig:
	go test ./runtimeconfig/... ./runtimeconfig/client/... -count=1
	go test ./chain/... -count=1

check-gen: generate
	git diff --exit-code nodemanager/gen/
	git diff --exit-code queryapi/gen/
