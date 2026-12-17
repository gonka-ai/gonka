package types

import (
	"strings"
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/productscience/inference/testutil/sample"
	"github.com/stretchr/testify/require"
)

// The keeper stores strings.TrimSpace(msg.Url) (#2038), so ValidateBasic must
// check the trimmed value. strings.TrimSpace also strips Unicode spaces
// (U+00A0, U+2003, U+3000, U+0085). url.Parse accepts those bytes inside a host,
// so a check on the raw string sees a non-IP host name while the stored URL is
// a private IP literal.
func TestMsgSubmitNewParticipant_ValidateBasic_ChecksTrimmedUrl(t *testing.T) {
	creator := sample.AccAddress()
	for _, host := range []string{"10.0.0.1", "169.254.169.254", "192.168.1.10", "[fd00::1]"} {
		for _, sp := range []string{" ", " ", "　", "\u0085"} {
			raw := "http://" + host + sp
			require.Equal(t, "http://"+host, strings.TrimSpace(raw))

			msg := MsgSubmitNewParticipant{Creator: creator, Url: raw}
			require.ErrorIs(t, msg.ValidateBasic(), sdkerrors.ErrInvalidRequest, "url %q", raw)

			unfunded := MsgSubmitNewUnfundedParticipant{
				Creator: creator,
				Address: creator,
				Url:     raw,
				PubKey:  sample.ValidSECP256K1AccountKey(),
			}
			require.ErrorIs(t, unfunded.ValidateBasic(), sdkerrors.ErrInvalidRequest, "unfunded url %q", raw)
		}
	}
}

// Surrounding whitespace around a public URL is accepted; the keeper stores the
// trimmed value.
func TestMsgSubmitNewParticipant_ValidateBasic_AcceptsPaddedPublicUrl(t *testing.T) {
	creator := sample.AccAddress()
	for _, raw := range []string{"https://example.com ", " https://example.com", "https://example.com "} {
		msg := MsgSubmitNewParticipant{Creator: creator, Url: raw}
		require.NoError(t, msg.ValidateBasic(), "url %q", raw)
	}
}
