package bridge_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"common/chain"
	"devshard/bridge"
	hostbridge "devshard/cmd/devshardd/bridge"
	"devshard/types"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestBridgesReadUsageAllowanceFromEpochModel(t *testing.T) {
	const knownModel = "deepseek-ai/DeepSeek-V4-Flash-0731"
	const newModel = "org/new-model"
	const epochID = 42
	onChain := &inferencetypes.UsageAllowance{
		ServiceTokens: 5, ToolCallHeader: 6, ArgumentHeader: 7, PromptTemplate: 8,
		InputSpread: 9, ThinkingKwarg: "enable_thinking",
	}
	chainAllowance := types.UsageAllowance{
		ServiceTokens: 5, ToolCallHeader: 6, ArgumentHeader: 7, PromptTemplate: 8,
		InputSpread: 9, ThinkingKwarg: "enable_thinking",
	}
	defaults, found := types.UsageAllowanceFor(knownModel)
	require.True(t, found)
	unavailable := errors.New("chain query failed")
	for _, tt := range []struct {
		name     string
		model    string
		snapshot *inferencetypes.Model
		queryErr error
		wantErr  bool
		want     types.UsageAllowance
	}{
		{name: "chain overrides table", model: knownModel, snapshot: &inferencetypes.Model{UsageAllowance: onChain}, want: chainAllowance},
		{name: "chain supplies a new model", model: newModel, snapshot: &inferencetypes.Model{UsageAllowance: onChain}, want: chainAllowance},
		{name: "unset uses table", model: knownModel, snapshot: &inferencetypes.Model{}, want: defaults},
		{name: "unset and no table row", model: newModel, snapshot: &inferencetypes.Model{}},
		{name: "zero service tokens use table", model: knownModel, snapshot: &inferencetypes.Model{UsageAllowance: &inferencetypes.UsageAllowance{InputSpread: 1}}, want: defaults},
		{name: "zero service tokens and no table row", model: newModel, snapshot: &inferencetypes.Model{UsageAllowance: &inferencetypes.UsageAllowance{InputSpread: 1}}},
		{name: "missing snapshot", model: knownModel, wantErr: true},
		{name: "no chain answer", model: knownModel, queryErr: unavailable, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, name := range []string{"gateway", "host"} {
				t.Run(name, func(t *testing.T) {
					conn := usageAllowanceConn{invoke: func(ctx context.Context, req *inferencetypes.QueryGetEpochGroupDataRequest) (*inferencetypes.QueryGetEpochGroupDataResponse, error) {
						require.EqualValues(t, epochID, req.EpochIndex)
						require.Equal(t, tt.model, req.ModelId)
						deadline, ok := ctx.Deadline()
						require.True(t, ok)
						require.Positive(t, time.Until(deadline))
						require.LessOrEqual(t, time.Until(deadline), 10*time.Second)
						return &inferencetypes.QueryGetEpochGroupDataResponse{
							EpochGroupData: inferencetypes.EpochGroupData{ModelSnapshot: tt.snapshot},
						}, tt.queryErr
					}}
					client := chain.NewFromConn(conn)
					read := bridge.NewGRPCBridge(client).GetUsageAllowance
					if name == "host" {
						read = hostbridge.NewChainBridge(client, nil).GetUsageAllowance
					}
					got, err := read(t.Context(), epochID, tt.model)
					if tt.wantErr {
						require.Error(t, err)
						if tt.queryErr != nil {
							require.ErrorIs(t, err, tt.queryErr)
						}
					} else {
						require.NoError(t, err)
					}
					require.Equal(t, tt.want, got)
				})
			}
		})
	}
}

func TestBridgesUseCallerDeadlineForUsageAllowance(t *testing.T) {
	for _, name := range []string{"gateway", "host"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			want, _ := ctx.Deadline()
			conn := usageAllowanceConn{invoke: func(ctx context.Context, _ *inferencetypes.QueryGetEpochGroupDataRequest) (*inferencetypes.QueryGetEpochGroupDataResponse, error) {
				got, ok := ctx.Deadline()
				require.True(t, ok)
				require.Equal(t, want, got)
				return &inferencetypes.QueryGetEpochGroupDataResponse{}, nil
			}}
			client := chain.NewFromConn(conn)
			read := bridge.NewGRPCBridge(client).GetUsageAllowance
			if name == "host" {
				read = hostbridge.NewChainBridge(client, nil).GetUsageAllowance
			}
			_, err := read(ctx, 42, "org/model")
			require.Error(t, err)
		})
	}
}

func TestQueryUsageAllowanceRequiresReply(t *testing.T) {
	_, err := bridge.QueryUsageAllowance(t.Context(), missingUsageAllowanceReply{}, 42, "deepseek-ai/DeepSeek-V4-Flash-0731")
	require.Error(t, err)
}

type missingUsageAllowanceReply struct{}

func (missingUsageAllowanceReply) EpochGroupData(context.Context, *inferencetypes.QueryGetEpochGroupDataRequest, ...grpc.CallOption) (*inferencetypes.QueryGetEpochGroupDataResponse, error) {
	return nil, nil
}

type usageAllowanceConn struct {
	grpc.ClientConnInterface
	invoke func(context.Context, *inferencetypes.QueryGetEpochGroupDataRequest) (*inferencetypes.QueryGetEpochGroupDataResponse, error)
}

func (c usageAllowanceConn) Invoke(ctx context.Context, _ string, args, reply any, _ ...grpc.CallOption) error {
	result, err := c.invoke(ctx, args.(*inferencetypes.QueryGetEpochGroupDataRequest))
	if err != nil {
		return err
	}
	*reply.(*inferencetypes.QueryGetEpochGroupDataResponse) = *result
	return nil
}
