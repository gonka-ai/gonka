package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

// MultiConfigOpts customizes WriteMultiConfig skeletons.
// ValidationRate 0 omits the field so gencompose/ApplyDefaults use the
// testenv default (6000 bps). Pass a non-zero value (e.g. 10000) per scenario.
type MultiConfigOpts struct {
	Hosts          int
	EscrowSlots    int
	Escrows        int    // 0 = one seeded escrow
	MaxNonce       uint32 // 0 = default; else params.max_nonce
	EscrowAmount   uint64 // 0 = default; else the seed escrow's balance (gencompose default: 1_000_000)
	ValidationRate uint32 // 0 = default; else params + seed escrow snapshot
	MLNodes        int    // 0 = default (1); >1 boots a multi mock-openai pool
	VersionName    string // empty keeps the standard v2 profile
	BinaryVersion  string // empty keeps the standard testenv build
	// PostgresPerParticipant gives every on-chain identity its own Postgres, as
	// separate operators have; false keeps one instance for the whole stack.
	PostgresPerParticipant bool
	// RefusalTimeout and ExecutionTimeout are seconds; 0 = default. Both reach
	// params and the seed escrow, so the escrow live at boot already has them.
	RefusalTimeout   int64
	ExecutionTimeout int64
	// HeightsyncTimeoutClock nil leaves the seed on the legacy wall clock.
	// A set value is written on params and the seed escrow together.
	HeightsyncTimeoutClock *bool
}

// WriteStackConfig writes the standard two-versiond stack config.
// Service ports are selected at runtime and published on Docker-assigned
// localhost ports, so citest can coexist with local-test-net and dev stacks.
// It uses the default validation_rate rather than the lease-race 100% rate.
func WriteStackConfig(t *testing.T, dir string) {
	t.Helper()
	WriteMultiConfig(t, dir, MultiConfigOpts{Hosts: 2, EscrowSlots: 2})
}

// WriteValidationLeaseRaceConfig writes a three-host validation lease config:
// hosts[0]+hosts[1] = HA same KEY_NAME; hosts[2] = solo executor participant.
// Seeds validation_rate=10000 (100%) for dense lease races.
func WriteValidationLeaseRaceConfig(t *testing.T, dir string) {
	t.Helper()
	WriteMultiConfig(t, dir, MultiConfigOpts{
		Hosts:          3,
		EscrowSlots:    4,
		ValidationRate: 10000,
	})
}

// WritePayloadWithholdingConfig writes HA pair + two solo participants (3
// distinct addresses) so a Phase-A false vote can still reach VoteThreshold in
// Phase B. Seeds validation_rate=10000.
func WritePayloadWithholdingConfig(t *testing.T, dir string) {
	t.Helper()
	WriteMultiConfig(t, dir, MultiConfigOpts{
		Hosts:          4,
		EscrowSlots:    3,
		ValidationRate: 10000,
	})
}

// WriteMultiConfig writes a multi-versiond citest skeleton with the given opts.
func WriteMultiConfig(t *testing.T, dir string, opts MultiConfigOpts) {
	t.Helper()
	if opts.Hosts < 2 {
		opts.Hosts = 2
	}
	if opts.EscrowSlots <= 0 {
		opts.EscrowSlots = opts.Hosts
	}
	if opts.Escrows <= 0 {
		opts.Escrows = 1
	}
	if opts.MLNodes <= 0 {
		opts.MLNodes = 1
	}
	if opts.VersionName == "" {
		opts.VersionName = config.DefaultVersionName
	}
	if opts.BinaryVersion == "" {
		opts.BinaryVersion = config.DefaultBinaryVersion
	}

	chainGRPC := pickFreePort(t)
	chainRPC := pickFreePort(t)
	chainTestenv := pickFreePort(t)
	dapiGRPC := pickFreePort(t)
	dapiHTTP := pickFreePort(t)
	openAIHTTP := pickFreePort(t)
	routerPort := pickFreePort(t)
	gatewayPort := pickFreePort(t)

	paramsExtra := ""
	escrowExtra := ""
	escrowAmount := ""
	if opts.ValidationRate > 0 {
		paramsExtra = fmt.Sprintf("\n  validation_rate: %d", opts.ValidationRate)
		escrowExtra = fmt.Sprintf("\n    validation_rate: %d", opts.ValidationRate)
	}
	if opts.EscrowAmount > 0 {
		escrowAmount = fmt.Sprintf("\n    amount: %d", opts.EscrowAmount)
	}
	if opts.MaxNonce > 0 {
		paramsExtra += fmt.Sprintf("\n  max_nonce: %d", opts.MaxNonce)
	}
	if opts.RefusalTimeout > 0 {
		paramsExtra += fmt.Sprintf("\n  refusal_timeout: %d", opts.RefusalTimeout)
		escrowExtra += fmt.Sprintf("\n    refusal_timeout: %d", opts.RefusalTimeout)
	}
	if opts.ExecutionTimeout > 0 {
		paramsExtra += fmt.Sprintf("\n  execution_timeout: %d", opts.ExecutionTimeout)
		escrowExtra += fmt.Sprintf("\n    execution_timeout: %d", opts.ExecutionTimeout)
	}
	if opts.HeightsyncTimeoutClock != nil {
		paramsExtra += fmt.Sprintf("\n  heightsync_timeout_clock: %t", *opts.HeightsyncTimeoutClock)
		escrowExtra += fmt.Sprintf("\n    heightsync_timeout_clock: %t", *opts.HeightsyncTimeoutClock)
	}
	var escrows strings.Builder
	for id := 1; id <= opts.Escrows; id++ {
		fmt.Fprintf(&escrows, "  - id: %d\n    model_id: test-model%s%s\n", id, escrowAmount, escrowExtra)
	}

	var hosts strings.Builder
	for i := 0; i < opts.Hosts; i++ {
		hosts.WriteString(fmt.Sprintf("  - id: versiond-%d\n    private_key_hex: TODO\n", i))
	}

	skeleton := fmt.Sprintf(`chain_id: gonka-test
block_height: 150
epoch:
  index: 1
  poc_start_block_height: 100
  epoch_length: 400
params:
  devshard_requests_enabled: true%s
mock_chain:
  grpc_port: %d
  rpc_port: %d
  testenv_port: %d
mock_dapi:
  grpc_port: %d
  http_port: %d
mock_openai:
  http_port: %d
ml_nodes: %d
versiond:
  mode: multi
  version_name: %s
  binary_version: %s
versiond_router:
  port: %d
gateway:
  port: %d
postgres:
  enabled: true
  per_participant: %t
network:
  subnet: 172.31.0.0/24
  base_ip: 172.31.0
escrow:
  slots: %d
hosts:
%suser:
  private_key_hex: TODO
warm_grantee:
  private_key_hex: TODO
escrows:
%sgrantees:
  - granter_address: ""
    message_type_url: /inference.inference.MsgStartInference
    grantees: [""]
`, paramsExtra, chainGRPC, chainRPC, chainTestenv, dapiGRPC, dapiHTTP, openAIHTTP, opts.MLNodes, opts.VersionName, opts.BinaryVersion, routerPort, gatewayPort, opts.PostgresPerParticipant, opts.EscrowSlots, hosts.String(), escrows.String())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(skeleton), 0o644))
}

// WriteSingleVersiondConfig writes a single-host config for the gateway smoke test.
func WriteSingleVersiondConfig(t *testing.T, dir string) {
	t.Helper()
	skeleton := strings.TrimPrefix(`chain_id: gonka-test
block_height: 150
epoch:
  index: 1
  poc_start_block_height: 100
params:
  devshard_requests_enabled: true
versiond:
  mode: single
  version_name: v2
  binary_version: 0.2.13-v2-r2
postgres:
  enabled: false
escrow:
  slots: 1
hosts:
  - id: versiond-0
    private_key_hex: TODO
user:
  private_key_hex: TODO
warm_grantee:
  private_key_hex: TODO
escrows:
  - id: 1
    model_id: test-model
grantees:
  - granter_address: ""
    message_type_url: /inference.inference.MsgStartInference
    grantees: [""]
`, "\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(skeleton), 0o644))
}
