package user

import (
	"testing"

	"devshard/transport"

	"github.com/stretchr/testify/require"
)

type stubAdmission struct{}

func (stubAdmission) AllowRequest(string, string) error { return nil }

func (stubAdmission) ObserveResult(string, string, int) {}

func (stubAdmission) ObserveTransportFailure(string, string, error) {}

func TestHostClientConfigCarriesTheRoutePrefixAndParticipant(t *testing.T) {
	config := hostClientConfig(
		HTTPSessionConfig{RequestAdmission: stubAdmission{}},
		"/devshard/v2", "gonka1host", nil,
	)

	require.Equal(t, "/devshard/v2", config.RoutePrefix, "a dropped prefix routes every request into a 404")
	require.Equal(t, "gonka1host", config.ParticipantKey,
		"the admission bucket must key on the same address the rest of the stack uses")
	require.NotNil(t, config.Admission)
}

// Test flow:
// 1. Pass a client config with an empty route prefix.
// 2. Require the prefix to be left for the client to default.
func TestHostClientConfigLeavesAnEmptyPrefixToTheClient(t *testing.T) {
	config := hostClientConfig(HTTPSessionConfig{}, "", "gonka1host", nil)

	require.Empty(t, config.RoutePrefix)
	require.Equal(t, transport.DefaultRoutePrefix(),
		transport.NewHTTPClient("http://127.0.0.1:1", "escrow", nil, config).RoutePrefix())
}
