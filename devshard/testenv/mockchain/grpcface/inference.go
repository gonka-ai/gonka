package grpcface

import (
	"context"
	"strconv"

	p2p "github.com/cometbft/cometbft/proto/tendermint/p2p"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"devshard/testenv/mockchain/rpcface"
	"devshard/testenv/mockchain/store"
)

// InferenceServer implements the inference module Query gRPC surface needed for Phase 3a.
type InferenceServer struct {
	inferencetypes.UnimplementedQueryServer
	store *store.Store
}

// NewInferenceServer returns a QueryServer backed by store.
func NewInferenceServer(st *store.Store) *InferenceServer {
	return &InferenceServer{store: st}
}

func (s *InferenceServer) Params(_ context.Context, _ *inferencetypes.QueryParamsRequest) (*inferencetypes.QueryParamsResponse, error) {
	return &inferencetypes.QueryParamsResponse{Params: s.store.GetParams()}, nil
}

func (s *InferenceServer) EpochInfo(_ context.Context, _ *inferencetypes.QueryEpochInfoRequest) (*inferencetypes.QueryEpochInfoResponse, error) {
	epoch := s.store.GetEpoch()
	return &inferencetypes.QueryEpochInfoResponse{
		BlockHeight: s.store.GetBlockHeight(),
		Params:      s.store.GetParams(),
		LatestEpoch: epoch,
	}, nil
}

func (s *InferenceServer) GetCurrentEpoch(_ context.Context, _ *inferencetypes.QueryGetCurrentEpochRequest) (*inferencetypes.QueryGetCurrentEpochResponse, error) {
	return &inferencetypes.QueryGetCurrentEpochResponse{Epoch: s.store.GetEpoch().Index}, nil
}

func (s *InferenceServer) DevshardEscrow(_ context.Context, req *inferencetypes.QueryGetDevshardEscrowRequest) (*inferencetypes.QueryGetDevshardEscrowResponse, error) {
	if s.store.EscrowQueryFaulted() {
		return nil, status.Error(codes.Unavailable, "devshard escrow query faulted (testenv)")
	}
	e := s.store.GetEscrow(req.GetId())
	if e == nil || s.store.EscrowQueryAbsent() {
		return &inferencetypes.QueryGetDevshardEscrowResponse{Found: false}, nil
	}
	return &inferencetypes.QueryGetDevshardEscrowResponse{Escrow: e, Found: true}, nil
}

func (s *InferenceServer) AccountByAddress(_ context.Context, req *inferencetypes.QueryAccountByAddressRequest) (*inferencetypes.QueryAccountByAddressResponse, error) {
	pk := s.store.GetPubkey(req.GetAddress())
	if pk == "" {
		return &inferencetypes.QueryAccountByAddressResponse{}, nil
	}
	return &inferencetypes.QueryAccountByAddressResponse{Pubkey: pk}, nil
}

func (s *InferenceServer) Participant(_ context.Context, req *inferencetypes.QueryGetParticipantRequest) (*inferencetypes.QueryGetParticipantResponse, error) {
	if s.store.ParticipantQueryFaulted() {
		return nil, status.Error(codes.Unavailable, "participant query faulted (testenv)")
	}
	switch s.store.GetParticipantMode(req.GetIndex()) {
	case store.ParticipantModeUnavailable:
		// Not codes.Unavailable: common/chain reads that as "gRPC down" and moves
		// every query to CometBFT RPC for 30 min, which mock-chain does not serve.
		return nil, status.Error(codes.DeadlineExceeded, "participant query unavailable (testenv)")
	case store.ParticipantModeAbsent:
		return nil, status.Errorf(codes.NotFound, "participant %s not found (testenv)", req.GetIndex())
	}
	p := s.store.GetParticipant(req.GetIndex())
	if p == nil {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &inferencetypes.QueryGetParticipantResponse{Participant: *p}, nil
}

func (s *InferenceServer) EpochGroupData(_ context.Context, req *inferencetypes.QueryGetEpochGroupDataRequest) (*inferencetypes.QueryGetEpochGroupDataResponse, error) {
	egd := s.store.GetEpochGroupData(req.GetEpochIndex(), req.GetModelId())
	if egd == nil {
		return &inferencetypes.QueryGetEpochGroupDataResponse{}, nil
	}
	return &inferencetypes.QueryGetEpochGroupDataResponse{EpochGroupData: *egd}, nil
}

func (s *InferenceServer) GranteesByMessageType(_ context.Context, req *inferencetypes.QueryGranteesByMessageTypeRequest) (*inferencetypes.QueryGranteesByMessageTypeResponse, error) {
	grantees := s.store.GetGrantees(req.GetGranterAddress(), req.GetMessageTypeUrl())
	out := make([]*inferencetypes.Grantee, len(grantees))
	for i := range grantees {
		g := grantees[i]
		out[i] = &g
	}
	return &inferencetypes.QueryGranteesByMessageTypeResponse{Grantees: out}, nil
}

func (s *InferenceServer) WarmKeyLog(ctx context.Context, req *inferencetypes.QueryWarmKeyLogRequest) (*inferencetypes.QueryWarmKeyLogResponse, error) {
	if req.GetGranter() == "" {
		return nil, status.Error(codes.InvalidArgument, "invalid granter address")
	}
	entries, height := s.store.GetWarmKeyLogWithHeight(req.GetGranter())
	if err := grpc.SetHeader(ctx, metadata.Pairs("x-cosmos-block-height", strconv.FormatInt(height, 10))); err != nil {
		return nil, err
	}
	return &inferencetypes.QueryWarmKeyLogResponse{Entries: entries}, nil
}

func (s *InferenceServer) WarmKeyEntry(ctx context.Context, req *inferencetypes.QueryWarmKeyEntryRequest) (*inferencetypes.QueryWarmKeyEntryResponse, error) {
	if req.GetGranter() == "" || req.GetId() == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	entry, height := s.store.GetWarmKeyEntryWithHeight(req.GetGranter(), req.GetId())
	if err := grpc.SetHeader(ctx, metadata.Pairs("x-cosmos-block-height", strconv.FormatInt(height, 10))); err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, status.Error(codes.NotFound, "warm-key entry not found")
	}
	return &inferencetypes.QueryWarmKeyEntryResponse{Entry: entry}, nil
}

// CometServer implements cmtservice for GetLatestBlock (Phase 3a) and GetBlockByHeight.
type CometServer struct {
	cmtservice.UnimplementedServiceServer
	store *store.Store
	rpc   *rpcface.Service
}

// NewCometServer returns a cmtservice server backed by store. With rpc set, blocks carry the time and hash the CometBFT RPC serves at the same height; without it GetBlockByHeight is unimplemented.
func NewCometServer(st *store.Store, rpc *rpcface.Service) *CometServer {
	return &CometServer{store: st, rpc: rpc}
}

// GetNodeInfo answers with the chain id as "network"; the gateway reads it before signing anything.
func (s *CometServer) GetNodeInfo(_ context.Context, _ *cmtservice.GetNodeInfoRequest) (*cmtservice.GetNodeInfoResponse, error) {
	return &cmtservice.GetNodeInfoResponse{
		DefaultNodeInfo: &p2p.DefaultNodeInfo{Network: s.store.GetChainID()},
	}, nil
}

func (s *CometServer) GetBlockByHeight(ctx context.Context, req *cmtservice.GetBlockByHeightRequest) (*cmtservice.GetBlockByHeightResponse, error) {
	if s.rpc == nil {
		if s.store.MainnetProofs {
			lb, err := s.store.MainnetLightBlock(ctx, req.Height)
			if err != nil {
				return nil, err
			}
			return &cmtservice.GetBlockByHeightResponse{BlockId: protoBlockID(lb.Commit.BlockID), SdkBlock: sdkBlock(lb.Header)}, nil
		}
		return nil, status.Error(codes.Unimplemented, "mockchain grpc: no block source")
	}
	header, id, err := s.rpc.BlockAt(&req.Height)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &cmtservice.GetBlockByHeightResponse{BlockId: protoBlockID(id), SdkBlock: sdkBlock(header)}, nil
}

func protoBlockID(id cmttypes.BlockID) *cmtproto.BlockID {
	pb := id.ToProto()
	return &pb
}

func sdkBlock(header *cmttypes.Header) *cmtservice.Block {
	return &cmtservice.Block{Header: cmtservice.Header{Height: header.Height, ChainID: header.ChainID, Time: header.Time, ValidatorsHash: header.ValidatorsHash, NextValidatorsHash: header.NextValidatorsHash, AppHash: header.AppHash}}
}

func (s *CometServer) GetLatestBlock(_ context.Context, _ *cmtservice.GetLatestBlockRequest) (*cmtservice.GetLatestBlockResponse, error) {
	if s.rpc != nil {
		header, id, err := s.rpc.BlockAt(nil)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return &cmtservice.GetLatestBlockResponse{BlockId: protoBlockID(id), SdkBlock: sdkBlock(header)}, nil
	}
	height := s.store.GetBlockHeight()
	if lb, err := s.store.MainnetLightBlock(context.Background(), height); err == nil {
		id := lb.Commit.BlockID.ToProto()
		return &cmtservice.GetLatestBlockResponse{BlockId: &id, SdkBlock: &cmtservice.Block{Header: cmtservice.Header{Height: lb.Height, ChainID: lb.ChainID, Time: lb.Time, ValidatorsHash: lb.ValidatorsHash, NextValidatorsHash: lb.NextValidatorsHash, AppHash: lb.AppHash}}}, nil
	}
	return &cmtservice.GetLatestBlockResponse{
		SdkBlock: &cmtservice.Block{
			Header: cmtservice.Header{
				Height:  height,
				ChainID: s.store.GetChainID(),
			},
		},
	}, nil
}
