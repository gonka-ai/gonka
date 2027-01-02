package runtimeparams

import (
	devshardpkg "devshard"
	"devshard/heightsync"
	"devshard/runtimeconfig"
)

type SnapshotSource interface {
	Snapshot() runtimeconfig.Snapshot
}

type Provider interface {
	SessionParams() SessionParams
}

type SessionParams struct {
	RefusalTimeout   int64
	ExecutionTimeout int64
	MaxNonce         uint32
	Heartbeat        heightsync.HeartbeatConfig
	Repair           heightsync.RepairConfig
}

type snapshotProvider struct {
	source SnapshotSource
}

func FromSnapshot(source SnapshotSource) Provider {
	return snapshotProvider{source: source}
}

func (p snapshotProvider) SessionParams() SessionParams {
	snap := p.source.Snapshot()
	return SessionParams{
		RefusalTimeout:   snap.RefusalTimeout,
		ExecutionTimeout: snap.ExecutionTimeout,
		MaxNonce:         snap.MaxNonce,
		Heartbeat:        heightsync.HeartbeatConfigFromSnapshot(snap),
		Repair:           heightsync.RepairConfigFromSnapshot(snap),
	}
}

type maxNonceProvider struct {
	source SnapshotSource
}

func MaxNonceFromSnapshot(source SnapshotSource) devshardpkg.MaxNonceProvider {
	return maxNonceProvider{source: source}
}

func (p maxNonceProvider) MaxNonce() uint32 {
	return p.source.Snapshot().MaxNonce
}
