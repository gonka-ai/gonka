package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/timeouts"
	"devshard/types"
)

type allowanceQuery struct {
	ctx   context.Context
	epoch uint64
	model string
}

type servingAllowanceChain struct {
	settledChain
	replies  []allowanceReply
	attempts []allowanceQuery
	stalling chan struct{}
}

type allowanceReply struct {
	value types.UsageAllowance
	err   error
}

func (c *servingAllowanceChain) GetUsageAllowance(ctx context.Context, epoch uint64, model string) (types.UsageAllowance, error) {
	c.attempts = append(c.attempts, allowanceQuery{ctx, epoch, model})
	if c.stalling != nil {
		select {
		case c.stalling <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return types.UsageAllowance{}, ctx.Err()
	}
	if len(c.attempts) > len(c.replies) {
		return types.UsageAllowance{}, errors.New("unexpected allowance query")
	}
	reply := c.replies[len(c.attempts)-1]
	return reply.value, reply.err
}

func TestServingSessionReadsAndPinsUsageAllowance(t *testing.T) {
	const epoch = 41
	value := types.UsageAllowance{ServiceTokens: 7, ToolCallHeader: 11, PromptTemplate: 19}
	success := allowanceReply{value: value}
	unavailable := allowanceReply{value: value, err: errors.New("chain unavailable")}
	for _, tc := range []struct {
		name        string
		replies     []allowanceReply
		want        types.UsageAllowance
		shouldWarn  bool
		escrowEnded bool
	}{
		{name: "escrow epoch and record model", replies: []allowanceReply{success}, want: value},
		{name: "retry succeeds", replies: []allowanceReply{unavailable, success}, want: value},
		{name: "unknown model", replies: []allowanceReply{{}}},
		{name: "both queries fail", replies: []allowanceReply{unavailable, unavailable}, shouldWarn: true},
		{name: "settled escrow", escrowEnded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newHeaderTimeFixture(t)
			fixture.chain.escrow.EpochID = epoch
			fixture.chain.escrow.ModelID = "different-chain-model"
			fixture.chain.escrow.Settled = tc.escrowEnded
			chain := &servingAllowanceChain{settledChain: fixture.chain, replies: tc.replies}
			logs := logcapture.Install(t)
			ctx := t.Context()
			open := servingSessions(fixture.rows, fixture.storageRoot, chain, config.HeightSync{}, nil, nil, nil, "/devshard/v7", nil, nil)
			handle, err := open(ctx, headerTimeEscrowID)
			if tc.escrowEnded {
				require.ErrorIs(t, err, bridge.ErrEscrowSettled)
				require.Nil(t, handle)
				require.Empty(t, chain.attempts)
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, handle.Close()) })
			require.Len(t, chain.attempts, len(tc.replies))
			for _, attempt := range chain.attempts {
				require.Equal(t, allowanceQuery{ctx, epoch, fixture.rows[0].Model}, attempt)
			}
			for range 2 {
				require.Equal(t, tc.want, handle.UsageAllowance())
			}
			require.Len(t, chain.attempts, len(tc.replies), "using the handle must not query the chain again")
			warning, warned := logs.Find("escrow usage allowance unavailable")
			require.Equal(t, tc.shouldWarn, warned)
			if warned {
				require.Equal(t, "warn", warning.Level)
				require.Equal(t, headerTimeEscrowID, logcapture.Field(warning, logkey.Escrow))
				require.Equal(t, fixture.rows[0].Model, logcapture.Field(warning, logkey.Model))
				require.Equal(t, uint64(epoch), logcapture.Field(warning, logkey.Epoch))
			}
		})
	}
}

func TestPublishingEscrowReadsUsageAllowanceOnlyForUsageChallenge(t *testing.T) {
	value := types.UsageAllowance{ServiceTokens: 7, ToolCallHeader: 11, PromptTemplate: 19}
	for _, tc := range []struct {
		version string
		reads   int
		want    types.UsageAllowance
	}{
		{version: "v6"},
		{version: "v7", reads: 1, want: value},
	} {
		t.Run(tc.version, func(t *testing.T) {
			fixture := newHeaderTimeFixture(t)
			row := &fixture.rows[0]
			row.RoutePrefix = "/devshard/" + tc.version
			allowanceChain := &servingAllowanceChain{settledChain: fixture.chain, replies: []allowanceReply{{value: value}}}
			escrows := registry.New(registry.Deps{
				ServingSessions: servingSessions(fixture.rows, fixture.storageRoot, allowanceChain, config.HeightSync{}, nil, nil, nil, "/devshard/v7", nil, nil),
			})
			t.Cleanup(func() { require.NoError(t, escrows.Close()) })

			require.NoError(t, escrows.Add(t.Context(), row.EscrowID, row.Model))
			session, published := escrows.RoutableSession(row.EscrowID)
			require.True(t, published)
			require.Equal(t, tc.version, session.ProtocolVersion())
			require.Len(t, allowanceChain.attempts, tc.reads, "model allowance queries on route publication")
			require.Equal(t, tc.want, session.UsageAllowance())
			allowanceChain.replies[0].value = types.UsageAllowance{ServiceTokens: 99}
			require.Equal(t, tc.want, session.UsageAllowance(), "the route retains the opening allowance")
			require.Len(t, allowanceChain.attempts, tc.reads)
		})
	}
}

func TestRetiredEscrowSweepDoesNotWaitForUsageAllowance(t *testing.T) {
	fixture := newHeaderTimeFixture(t)
	row := fixture.rows[0]
	allowanceChain := &servingAllowanceChain{
		settledChain: fixture.chain,
		replies:      []allowanceReply{{value: types.UsageAllowance{ServiceTokens: 7}}},
	}
	rehydrated := make(chan types.UsageAllowance, 1)
	escrows := registry.New(registry.Deps{
		ServingSessions: servingSessions(fixture.rows, fixture.storageRoot, allowanceChain, config.HeightSync{}, nil, nil, nil, "/devshard/v7", nil, nil),
		Timeouts:        timeouts.New(timeouts.Config{}),
		Rehydrated: func(_ string, session registry.EscrowSession) {
			rehydrated <- session.UsageAllowance()
		},
	})
	t.Cleanup(func() { require.NoError(t, escrows.Close()) })
	escrows.ShareChainMaxNonce(10_000)
	require.NoError(t, escrows.Add(t.Context(), row.EscrowID, row.Model))
	require.NoError(t, escrows.Retire(row.EscrowID))
	require.False(t, escrows.HoldsSession(row.EscrowID))

	allowanceChain.attempts = nil
	allowanceChain.stalling = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, _, err := escrows.SweepBeforeFinalize(ctx, row.EscrowID, 8)
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-allowanceChain.stalling:
		cancel()
		err = <-done
	}
	require.Empty(t, allowanceChain.attempts, "settlement must not query the model allowance")
	require.NoError(t, err)
	require.Len(t, rehydrated, 1)
	require.Zero(t, <-rehydrated)
	require.False(t, escrows.HoldsSession(row.EscrowID))
}
