package types

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
)

func TestClaimRewardsMarker(t *testing.T) {
	msg := &MsgClaimRewards{Creator: sdk.AccAddress(make([]byte, 20)).String(), EpochIndex: 1}
	require.Equal(t, WarmKeyGrantMarkerTypeURL, sdk.MsgTypeURL(msg))
	require.ErrorIs(t, msg.ValidateBasic(), ErrAutomaticRewards)
}
