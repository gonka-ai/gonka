package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"cosmossdk.io/math"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	cmtbytes "github.com/cometbft/cometbft/libs/bytes"
	rpcclient "github.com/cometbft/cometbft/rpc/client"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	sdkclient "github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	"github.com/cosmos/gogoproto/proto"
	"github.com/labstack/echo/v4"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"decentralized-api/cosmosclient"
)

type setupBankQuery struct {
	banktypes.UnimplementedQueryServer
	calls     atomic.Int32
	spendable sdk.Coins
	err       error
}

func (q *setupBankQuery) SpendableBalances(_ context.Context, req *banktypes.QuerySpendableBalancesRequest) (*banktypes.QuerySpendableBalancesResponse, error) {
	q.calls.Add(1)
	if req.Address != "cold" {
		return nil, status.Error(codes.InvalidArgument, "must query the cold payer")
	}
	return &banktypes.QuerySpendableBalancesResponse{Balances: q.spendable}, q.err
}

type setupAllowanceQuery struct {
	feegrant.UnimplementedQueryServer
	calls atomic.Int32
	grant *feegrant.Grant
	err   error
}

func (q *setupAllowanceQuery) Allowance(_ context.Context, req *feegrant.QueryAllowanceRequest) (*feegrant.QueryAllowanceResponse, error) {
	q.calls.Add(1)
	if req.Granter != "cold" || req.Grantee != "warm" {
		return nil, status.Error(codes.InvalidArgument, "must query cold-to-warm grant")
	}
	return &feegrant.QueryAllowanceResponse{Allowance: q.grant}, q.err
}

func setupFeegrantServer(t *testing.T, bank *setupBankQuery, grant *setupAllowanceQuery, coldSigner bool) (*Server, *mockInferenceQueryClient) {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	banktypes.RegisterQueryServer(server, bank)
	feegrant.RegisterQueryServer(server, grant)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := grpc.NewClient("passthrough:///setup-report", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	recorder := &cosmosclient.MockCosmosMessageClient{}
	qc := &mockInferenceQueryClient{}
	s := &Server{recorder: recorder, cdc: getCodec(), e: echo.New()}
	s.e.GET("/admin/v1/setup/report", s.getSetupReport)
	s.e.GET("/admin/v1/epoch-fee-budget", s.getEpochFeeBudget)
	recorder.On("GetAccountAddress").Return("cold")
	signer := "warm"
	if coldSigner {
		signer = "cold"
	}
	recorder.On("GetSignerAddress").Return(signer)
	recorder.On("GetClientContext").Return(sdkclient.Context{}.WithCodec(s.cdc).WithGRPCClient(conn))
	recorder.On("NewInferenceQueryClient").Return(qc)
	// No BankBalances expectation: total balance may include vesting funds and
	// must never rescue an unsuccessful spendable-balance query in this check.
	return s, qc
}

func setupTestGrant(t *testing.T, allowance feegrant.FeeAllowanceI) *feegrant.Grant {
	t.Helper()
	value, err := codectypes.NewAnyWithValue(allowance.(proto.Message))
	require.NoError(t, err)
	return &feegrant.Grant{Granter: "cold", Grantee: "warm", Allowance: value}
}

func setupFeeParams() types.Params {
	params := types.DefaultParams()
	params.FeeParams.EnabledFeeGroups = []string{types.FeeGroupEpoch}
	params.FeeParams.GroupByName(types.FeeGroupEpoch).MinGasPrice = 1
	params.ConfirmationPocParams = &types.ConfirmationPoCParams{}
	return params
}

func TestCheckFeegrant_EpochAffordability(t *testing.T) {
	params := setupFeeParams()
	budget := epochFeeBudgetNgonka(params.FeeParams, params.EpochParams, params.ConfirmationPocParams, 10, 2)
	coins := func(n math.Int) sdk.Coins { return sdk.NewCoins(sdk.NewCoin(types.BaseCoin, n)) }
	// Keep the grant expiry non-UTC even on CI to exercise protobuf UTC normalization.
	soon := time.Now().In(time.FixedZone("test-non-UTC", 2*60*60)).Add(time.Hour)
	for _, tc := range []struct {
		name       string
		spendable  math.Int
		allowance  feegrant.FeeAllowanceI
		coldSigner bool
		unknown    bool
		feesOff    bool
		want       CheckStatus
	}{
		{"zero cold balance with unlimited grant", math.ZeroInt(), &feegrant.BasicAllowance{}, false, false, false, FAIL},
		{"one below budget", budget.SubRaw(1), &feegrant.BasicAllowance{}, false, false, false, FAIL},
		{"exact budget", budget, &feegrant.BasicAllowance{}, false, false, false, PASS},
		{"above budget", budget.AddRaw(1), &feegrant.BasicAllowance{}, false, false, false, PASS},
		{"allowance caps usable funds", budget.MulRaw(2), &feegrant.BasicAllowance{SpendLimit: coins(budget.SubRaw(1))}, false, false, false, FAIL},
		{"allowance equals budget", budget.MulRaw(2), &feegrant.BasicAllowance{SpendLimit: coins(budget)}, false, false, false, PASS},
		{"expiring grant cannot bypass balance check", math.ZeroInt(), &feegrant.BasicAllowance{Expiration: &soon}, false, false, false, FAIL},
		{"cold signer without grant empty", math.ZeroInt(), nil, true, false, false, FAIL},
		{"cold signer without grant funded", budget, nil, true, false, false, PASS},
		{"unknown count positive funds", math.OneInt(), &feegrant.BasicAllowance{}, false, true, false, PASS},
		{"unknown count preserves expiry warning", math.OneInt(), &feegrant.BasicAllowance{Expiration: &soon}, false, true, false, PASS},
		{"unknown count zero funds", math.ZeroInt(), &feegrant.BasicAllowance{}, false, true, false, FAIL},
		{"fees disabled", math.ZeroInt(), &feegrant.BasicAllowance{}, false, false, true, PASS},
		{"cold signer fees disabled", math.ZeroInt(), nil, true, false, true, PASS},
		{"periodic remaining caps balance", budget.MulRaw(2), &feegrant.PeriodicAllowance{Period: time.Hour, PeriodSpendLimit: coins(budget), PeriodCanSpend: coins(budget.SubRaw(1)), PeriodReset: soon}, false, false, false, FAIL},
		{"periodic allowance resets", budget, &feegrant.PeriodicAllowance{Period: time.Hour, PeriodSpendLimit: coins(budget), PeriodCanSpend: coins(math.ZeroInt()), PeriodReset: time.Now().Add(-time.Hour)}, false, false, false, PASS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := &setupAllowanceQuery{}
			if tc.allowance != nil {
				grant.grant = setupTestGrant(t, tc.allowance)
			}
			bank := &setupBankQuery{spendable: coins(tc.spendable)}
			s, qc := setupFeegrantServer(t, bank, grant, tc.coldSigner)
			p := setupFeeParams()
			if tc.feesOff {
				p.FeeParams.EnabledFeeGroups = nil
			}
			qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: p, LatestEpoch: types.Epoch{PocStartBlockHeight: 123}}, nil)
			commits := []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "a", Count: 6, ModelId: "m1"}, {ParticipantAddress: "a", Count: 4, ModelId: "m2"}, {ParticipantAddress: "b", Count: 8, ModelId: "m1"}}
			if tc.unknown {
				commits = nil
			}
			qc.On("AllPoCV2StoreCommitsForStage", mock.Anything, &types.QueryAllPoCV2StoreCommitsForStageRequest{PocStageStartBlockHeight: 123}).Return(&types.QueryAllPoCV2StoreCommitsForStageResponse{Commits: commits}, nil)

			check := s.checkFeegrant(context.Background())
			require.Equal(t, "feegrant_allowance", check.ID)
			require.Equal(t, tc.want, check.Status, check.Message)
			if tc.coldSigner {
				require.Zero(t, grant.calls.Load())
			} else {
				require.Equal(t, int32(1), grant.calls.Load())
			}
			if tc.feesOff {
				require.Zero(t, bank.calls.Load())
			} else {
				require.Equal(t, int32(1), bank.calls.Load())
			}
			if tc.name == "unknown count preserves expiry warning" {
				require.Equal(t, "Fee allowance present, expiring soon at "+soon.UTC().Format(time.RFC3339)+". Usable cold balance is positive, but the one-epoch budget is unknown without the required StoreCommit data.", check.Message)
			}
			if !tc.feesOff {
				details := check.Details.(map[string]interface{})
				require.Equal(t, !tc.unknown, details["budget_known"])
				if tc.unknown {
					require.Equal(t, countSourceNone, details["count_source"])
				} else {
					require.Equal(t, uint64(10), details["count"])
					require.Equal(t, uint64(2), details["serving_models"])
					require.Equal(t, countSourceTopParticipant, details["serving_models_source"])
					require.Equal(t, budget.String(), details["budget_balance"])
				}
			}
			if tc.name == "exact budget" {
				// The independently served budget endpoint must agree with the check.
				rw := httptest.NewRecorder()
				s.e.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/admin/v1/epoch-fee-budget", nil))
				require.Equal(t, http.StatusOK, rw.Code, rw.Body.String())
				var endpoint epochFeeBudgetResponse
				require.NoError(t, json.Unmarshal(rw.Body.Bytes(), &endpoint))
				require.Equal(t, budget.String(), endpoint.BudgetBalance)
				require.True(t, endpoint.SpendableCoversBudget)
			}
		})
	}
}

func TestCheckFeegrant_HighestCostParticipantMatchesBudgetEndpoint(t *testing.T) {
	p := setupFeeParams()
	addStoreCommitStatic(p.FeeParams, types.StoreCommitGasPerNewKey)
	budget := epochFeeBudgetNgonka(p.FeeParams, p.EpochParams, p.ConfirmationPocParams, 30, 3)
	cheaper := epochFeeBudgetNgonka(p.FeeParams, p.EpochParams, p.ConfirmationPocParams, 100, 1)
	require.True(t, budget.GT(cheaper))
	bank := &setupBankQuery{spendable: sdk.NewCoins(sdk.NewCoin(types.BaseCoin, cheaper))}
	s, qc := setupFeegrantServer(t, bank, &setupAllowanceQuery{}, true)
	qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: p, LatestEpoch: types.Epoch{PocStartBlockHeight: 123}}, nil)
	commits := []*types.PoCV2StoreCommitWithAddress{
		{ParticipantAddress: "a", Count: 100, ModelId: "m1"},
		{ParticipantAddress: "b", Count: 10, ModelId: "m1"},
		{ParticipantAddress: "b", Count: 10, ModelId: "m2"},
		{ParticipantAddress: "b", Count: 10, ModelId: "m3"},
		{ParticipantAddress: "b", Count: 4, ModelId: "m1"},
	}
	qc.On("AllPoCV2StoreCommitsForStage", mock.Anything, &types.QueryAllPoCV2StoreCommitsForStageRequest{PocStageStartBlockHeight: 123}).Return(&types.QueryAllPoCV2StoreCommitsForStageResponse{Commits: commits}, nil).Twice()

	check := s.checkFeegrant(context.Background())
	require.Equal(t, FAIL, check.Status, check.Message)
	details := check.Details.(map[string]interface{})
	require.Equal(t, uint64(30), details["count"])
	require.Equal(t, uint64(3), details["serving_models"])
	require.Equal(t, budget.String(), details["budget_balance"])
	get := func(query string) epochFeeBudgetResponse {
		rw := httptest.NewRecorder()
		s.e.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/admin/v1/epoch-fee-budget"+query, nil))
		require.Equal(t, http.StatusOK, rw.Code, rw.Body.String())
		var resp epochFeeBudgetResponse
		require.NoError(t, json.Unmarshal(rw.Body.Bytes(), &resp))
		return resp
	}
	resp := get("")
	require.Equal(t, details["count"], resp.Count)
	require.Equal(t, details["serving_models"], resp.ServingModels)
	require.Equal(t, details["budget_balance"], resp.BudgetBalance)
	require.True(t, resp.BudgetKnown)
	require.False(t, resp.SpendableCoversBudget)

	// Neither explicit input should cause a missing counterpart to be inferred.
	for _, query := range []string{"?count=0", "?serving_models=0"} {
		require.False(t, get(query).BudgetKnown, query)
	}
	require.True(t, get("?count=0&serving_models=0").BudgetKnown)
	qc.AssertExpectations(t)
}

func TestCheckFeegrant_StaticFeeNeedsObservedModels(t *testing.T) {
	p := setupFeeParams()
	_, rule := p.FeeParams.RuleForTypeURL(sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{}))
	require.NotNil(t, rule.GetStoredDelta())
	rule.GetStoredDelta().GasPerUnit = 0
	addStoreCommitStatic(p.FeeParams, types.StoreCommitGasPerNewKey)
	s, qc := setupFeegrantServer(t, &setupBankQuery{spendable: sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 1))}, &setupAllowanceQuery{}, true)
	qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: p}, nil)
	check := s.checkFeegrant(context.Background())
	require.Equal(t, PASS, check.Status, check.Message)
	details := check.Details.(map[string]interface{})
	require.Equal(t, countSourceNone, details["serving_models_source"])
	require.Equal(t, false, details["budget_known"])
	require.Equal(t, false, details["spendable_covers_budget"])
}

func TestCheckFeegrant_DenominationsAndWrappedCap(t *testing.T) {
	params := setupFeeParams()
	budget := epochFeeBudgetNgonka(params.FeeParams, params.EpochParams, params.ConfirmationPocParams, 10, 1)
	coins := func(denom string, amount math.Int) sdk.Coins {
		return sdk.NewCoins(sdk.NewCoin(denom, amount))
	}
	capped := setupTestGrant(t, &feegrant.BasicAllowance{SpendLimit: coins(types.BaseCoin, budget.SubRaw(1))}).Allowance
	for _, tc := range []struct {
		name      string
		spendable sdk.Coins
		allowance feegrant.FeeAllowanceI
		usable    math.Int
	}{
		{"foreign allowance denomination", coins(types.BaseCoin, budget.MulRaw(2)), &feegrant.BasicAllowance{SpendLimit: coins("other", budget.MulRaw(2))}, math.ZeroInt()},
		{"foreign balance denomination", coins("other", budget.MulRaw(2)), &feegrant.BasicAllowance{}, math.ZeroInt()},
		{"wrapped allowance cap", coins(types.BaseCoin, budget.MulRaw(2)), &feegrant.AllowedMsgAllowance{Allowance: capped, AllowedMessages: []string{sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{})}}, budget.SubRaw(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, qc := setupFeegrantServer(t, &setupBankQuery{spendable: tc.spendable}, &setupAllowanceQuery{grant: setupTestGrant(t, tc.allowance)}, false)
			qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: params, LatestEpoch: types.Epoch{PocStartBlockHeight: 123}}, nil)
			qc.On("AllPoCV2StoreCommitsForStage", mock.Anything, mock.Anything).Return(&types.QueryAllPoCV2StoreCommitsForStageResponse{Commits: []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "a", Count: 10, ModelId: "m1"}}}, nil)
			check := s.checkFeegrant(context.Background())
			require.Equal(t, FAIL, check.Status, check.Message)
			details := check.Details.(map[string]interface{})
			require.Equal(t, tc.usable.String(), details["spendable_balance"])
			require.Equal(t, true, details["budget_known"])
			require.Equal(t, false, details["spendable_covers_budget"])
		})
	}
}

func TestCheckFeegrant_NamesTheShortSide(t *testing.T) {
	params := setupFeeParams()
	budget := epochFeeBudgetNgonka(params.FeeParams, params.EpochParams, params.ConfirmationPocParams, 10, 1)
	require.True(t, budget.GT(math.NewInt(2)), "the cases below need a budget above 2")
	coins := func(n math.Int) sdk.Coins { return sdk.NewCoins(sdk.NewCoin(types.BaseCoin, n)) }
	amount := func(n math.Int) string { return n.String() + " " + types.BaseCoin }
	regrant := "rerun grant-ml-ops-permissions for a low basic allowance, or review custom limits and other allowance types manually"
	soon := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name      string
		cold      math.Int
		allowance feegrant.FeeAllowanceI
		limitedBy string
		message   string
	}{
		{"allowance short, cold funded", budget.MulRaw(100), &feegrant.BasicAllowance{SpendLimit: coins(budget.SubRaw(1))}, "fee_allowance",
			"Remaining fee allowance from cold to warm key (" + amount(budget.SubRaw(1)) + ") is below the one-epoch fee budget (" + amount(budget) +
				"), while the cold account holds " + amount(budget.MulRaw(100)) + "; " + regrant},
		{"allowance only in another denom", budget.MulRaw(2), &feegrant.BasicAllowance{SpendLimit: sdk.NewCoins(sdk.NewCoin("other", budget))}, "fee_allowance",
			"Remaining fee allowance from cold to warm key (" + amount(math.ZeroInt()) + ") is below the one-epoch fee budget (" + amount(budget) +
				"), while the cold account holds " + amount(budget.MulRaw(2)) + "; " + regrant},
		{"allowance and cold both short", budget.SubRaw(1), &feegrant.BasicAllowance{SpendLimit: coins(budget.SubRaw(2))}, "fee_allowance",
			"Cold balance (" + amount(budget.SubRaw(1)) + ") and remaining fee allowance from cold to warm key (" + amount(budget.SubRaw(2)) +
				") are both below the one-epoch fee budget (" + amount(budget) + "); fund the cold account, then " + regrant},
		{"cold short, unlimited allowance", budget.SubRaw(1), &feegrant.BasicAllowance{}, "cold_balance",
			"Usable cold balance (" + amount(budget.SubRaw(1)) + ") is below the one-epoch fee budget (" + amount(budget) + ")"},
		{"failure keeps the expiry warning", budget.SubRaw(1), &feegrant.BasicAllowance{Expiration: &soon}, "cold_balance",
			"Usable cold balance (" + amount(budget.SubRaw(1)) + ") is below the one-epoch fee budget (" + amount(budget) +
				"). Fee allowance present, expiring soon at " + soon.UTC().Format(time.RFC3339)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, qc := setupFeegrantServer(t, &setupBankQuery{spendable: coins(tc.cold)}, &setupAllowanceQuery{grant: setupTestGrant(t, tc.allowance)}, false)
			qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: params, LatestEpoch: types.Epoch{PocStartBlockHeight: 123}}, nil)
			qc.On("AllPoCV2StoreCommitsForStage", mock.Anything, mock.Anything).Return(&types.QueryAllPoCV2StoreCommitsForStageResponse{Commits: []*types.PoCV2StoreCommitWithAddress{{ParticipantAddress: "a", Count: 10, ModelId: "m1"}}}, nil)
			check := s.checkFeegrant(context.Background())
			require.Equal(t, FAIL, check.Status, check.Message)
			require.Equal(t, tc.message, check.Message)
			details := check.Details.(map[string]interface{})
			require.Equal(t, tc.limitedBy, details["limited_by"])
			require.Equal(t, tc.cold.String(), details["cold_spendable_balance"])
		})
	}
}

func TestCheckFeegrant_UnavailableAndInvalidGrant(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	expiredInner := setupTestGrant(t, &feegrant.BasicAllowance{Expiration: &expired}).Allowance
	for _, tc := range []struct {
		name     string
		grant    *feegrant.Grant
		grantErr error
		bankErr  error
		epochErr error
		countErr error
		feesOff  bool
		want     CheckStatus
	}{
		{name: "missing grant", want: FAIL},
		{name: "not found grant", grantErr: status.Error(codes.NotFound, "not found"), want: FAIL},
		{name: "expired grant", grant: setupTestGrant(t, &feegrant.BasicAllowance{Expiration: &expired}), want: FAIL},
		{name: "expired grant with fees off", grant: setupTestGrant(t, &feegrant.BasicAllowance{Expiration: &expired}), feesOff: true, want: FAIL},
		{name: "expired wrapped grant with fees off", grant: setupTestGrant(t, &feegrant.AllowedMsgAllowance{Allowance: expiredInner, AllowedMessages: []string{sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{})}}), feesOff: true, want: FAIL},
		{name: "missing grant with fees off", feesOff: true, want: FAIL},
		{name: "missing collections key", grantErr: status.Error(codes.Internal, "collections: not found: key 'cold/warm'"), want: FAIL},
		{name: "transport not found", grantErr: status.Error(codes.Unavailable, "upstream service not found"), want: UNAVAILABLE},
		{name: "empty wrapped grant", grant: setupTestGrant(t, &feegrant.AllowedMsgAllowance{}), want: UNAVAILABLE},
		{name: "empty nested grant", grant: setupTestGrant(t, &feegrant.AllowedMsgAllowance{Allowance: setupTestGrant(t, &feegrant.AllowedMsgAllowance{}).Allowance}), want: UNAVAILABLE},
		{name: "grant query failed", grantErr: status.Error(codes.Unavailable, "offline"), want: UNAVAILABLE},
		{name: "invalid grant encoding", grant: &feegrant.Grant{Allowance: &codectypes.Any{TypeUrl: "/invalid", Value: []byte("bad")}}, want: UNAVAILABLE},
		{name: "missing allowance value", grant: &feegrant.Grant{}, want: UNAVAILABLE},
		{name: "empty allowance value", grant: &feegrant.Grant{Allowance: &codectypes.Any{}}, want: UNAVAILABLE},
		{name: "spendable query failed", grant: setupTestGrant(t, &feegrant.BasicAllowance{}), bankErr: status.Error(codes.Unavailable, "bank offline"), want: UNAVAILABLE},
		{name: "epoch query failed", grant: setupTestGrant(t, &feegrant.BasicAllowance{}), epochErr: errors.New("epoch offline"), want: UNAVAILABLE},
		{name: "count query failed", grant: setupTestGrant(t, &feegrant.BasicAllowance{}), countErr: errors.New("commits offline"), want: UNAVAILABLE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, qc := setupFeegrantServer(t, &setupBankQuery{spendable: sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 1)), err: tc.bankErr}, &setupAllowanceQuery{grant: tc.grant, err: tc.grantErr}, false)
			p := setupFeeParams()
			if tc.feesOff {
				p.FeeParams.EnabledFeeGroups = nil
			}
			qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: p, LatestEpoch: types.Epoch{PocStartBlockHeight: 123}}, tc.epochErr)
			qc.On("AllPoCV2StoreCommitsForStage", mock.Anything, mock.Anything).Return(&types.QueryAllPoCV2StoreCommitsForStageResponse{}, tc.countErr)
			check := s.checkFeegrant(context.Background())
			require.Equal(t, tc.want, check.Status, check.Message)
		})
	}
}

func TestCheckFeegrant_BudgetKnowledge(t *testing.T) {
	for _, tc := range []struct {
		name      string
		zeroPrice bool
		zeroRate  bool
		want      CheckStatus
	}{
		{"no epoch observation with funds", false, false, PASS},
		{"count independent budget with insufficient funds", false, true, FAIL},
		{"enabled group with zero epoch price", true, false, PASS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			balance := int64(1)
			if tc.zeroPrice {
				balance = 0
			}
			s, qc := setupFeegrantServer(t, &setupBankQuery{spendable: sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, balance))}, &setupAllowanceQuery{}, true)
			p := setupFeeParams()
			if tc.zeroPrice {
				p.FeeParams.GroupByName(types.FeeGroupEpoch).MinGasPrice = 0
				p.FeeParams.MinGasPriceNgonka = 1000 // Global price does not enable epoch fees.
			}
			if tc.zeroRate {
				_, rule := p.FeeParams.RuleForTypeURL(sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{}))
				require.NotNil(t, rule.GetStoredDelta())
				rule.GetStoredDelta().GasPerUnit = 0
			}
			// No stage means no StoreCommits query and no known count.
			qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: p}, nil)
			check := s.checkFeegrant(context.Background())
			require.Equal(t, tc.want, check.Status, check.Message)
			require.Equal(t, !tc.zeroPrice, check.Details.(map[string]interface{})["fees_enabled"])
			if !tc.zeroPrice {
				details := check.Details.(map[string]interface{})
				require.Equal(t, countSourceNone, details["count_source"])
				require.Equal(t, tc.zeroRate, details["budget_known"])
			}
		})
	}
}

func TestCheckFeegrant_MissingEpochDataIsUnavailable(t *testing.T) {
	for _, info := range []*types.QueryEpochInfoResponse{nil, {}} {
		s, qc := setupFeegrantServer(t, &setupBankQuery{}, &setupAllowanceQuery{}, true)
		qc.On("EpochInfo", mock.Anything, mock.Anything).Return(info, nil)
		require.Equal(t, UNAVAILABLE, s.checkFeegrant(context.Background()).Status)
	}
}

type setupSpendableRPC struct {
	rpcclient.Client
	cdc    *codec.ProtoCodec
	called bool
}

func (q *setupSpendableRPC) ABCIQueryWithOptions(_ context.Context, path string, data cmtbytes.HexBytes, _ rpcclient.ABCIQueryOptions) (*coretypes.ResultABCIQuery, error) {
	if path != "/cosmos.bank.v1beta1.Query/SpendableBalances" {
		return nil, errors.New("unexpected bank query: " + path)
	}
	var req banktypes.QuerySpendableBalancesRequest
	if err := q.cdc.Unmarshal(data, &req); err != nil {
		return nil, err
	}
	if req.Address != "cold" {
		return nil, errors.New("queried an account other than the cold payer")
	}
	q.called = true
	value, err := q.cdc.Marshal(&banktypes.QuerySpendableBalancesResponse{})
	return &coretypes.ResultABCIQuery{Response: abcitypes.ResponseQuery{Value: value}}, err
}

func TestCheckFeegrant_RPCOnlyUsesSpendableBalance(t *testing.T) {
	recorder := &cosmosclient.MockCosmosMessageClient{}
	qc := &mockInferenceQueryClient{}
	s := &Server{recorder: recorder, cdc: getCodec()}
	rpc := &setupSpendableRPC{cdc: s.cdc}
	recorder.On("GetAccountAddress").Return("cold")
	recorder.On("GetSignerAddress").Return("cold")
	recorder.On("GetClientContext").Return(sdkclient.Context{}.WithCodec(s.cdc).WithClient(rpc))
	recorder.On("NewInferenceQueryClient").Return(qc)
	qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: setupFeeParams()}, nil)
	check := s.checkFeegrant(context.Background())
	require.Equal(t, FAIL, check.Status, check.Message)
	require.True(t, rpc.called)
}

func TestSetupReport_CachedFeeFailureKeepsHTTP200(t *testing.T) {
	s, qc := setupFeegrantServer(t, &setupBankQuery{}, &setupAllowanceQuery{grant: setupTestGrant(t, &feegrant.BasicAllowance{})}, false)
	qc.On("EpochInfo", mock.Anything, mock.Anything).Return(&types.QueryEpochInfoResponse{Params: setupFeeParams()}, nil)
	check := s.checkFeegrant(context.Background())
	require.Equal(t, FAIL, check.Status)
	report := &SetupReport{Checks: []Check{check}, CachedUntil: time.Now().Add(time.Minute)}
	s.generateSummary(report)
	require.Equal(t, FAIL, report.OverallStatus)
	require.Contains(t, report.Summary.Recommendations[0], "cold account")
	require.Contains(t, report.Summary.Recommendations[0], "grant-ml-ops-permissions")
	require.NotContains(t, report.Summary.Recommendations[0], "revoke")
	cachedReportMutex.Lock()
	previous := cachedReport
	cachedReport = report
	cachedReportMutex.Unlock()
	t.Cleanup(func() { cachedReportMutex.Lock(); cachedReport = previous; cachedReportMutex.Unlock() })
	rw := httptest.NewRecorder()
	s.e.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/admin/v1/setup/report", nil))
	require.Equal(t, http.StatusOK, rw.Code, rw.Body.String())
	var body SetupReport
	require.NoError(t, json.Unmarshal(rw.Body.Bytes(), &body))
	require.Equal(t, FAIL, body.OverallStatus)
	require.Equal(t, FAIL, body.Checks[0].Status)
}
