package v0_2_18

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRemovedModuleStores(t *testing.T) {
	deleted := RemovedModuleStores().Deleted
	require.ElementsMatch(t, []string{
		"capability",
		"crisis",
		"feeibc",
		"nft",
		"params",
	}, deleted)

	// circuit holds the x/group proposal block that v0.2.17 writes.
	for _, kept := range []string{"ibc", "transfer", "staking", "inference", "wasm", "auth", "bank", "circuit", "group"} {
		require.NotContains(t, deleted, kept)
	}
}
