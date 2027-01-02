package grpcface

import (
	"context"
	"fmt"
	"net"

	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc"

	"devshard/testenv/mockchain/rpcface"
	"devshard/testenv/mockchain/store"
	"devshard/testenv/mockchain/txledger"
)

type Deps struct {
	Store  *store.Store
	RPC    *rpcface.Service
	Ledger *txledger.Ledger
}

func (d Deps) ledger() *txledger.Ledger {
	if d.Ledger != nil {
		return d.Ledger
	}
	if d.RPC != nil {
		return txledger.New()
	}
	return nil
}

func Register(srv *grpc.Server, deps Deps) {
	if deps.Store == nil {
		panic("mockchain grpc: nil store")
	}
	inferencetypes.RegisterQueryServer(srv, NewInferenceServer(deps.Store))
	cmtservice.RegisterServiceServer(srv, NewCometServer(deps.Store, deps.RPC))
	if deps.RPC != nil {
		ledger := deps.ledger()
		authtypes.RegisterQueryServer(srv, newAuthServer(deps.Store))
		banktypes.RegisterQueryServer(srv, &BankServer{})
		txtypes.RegisterServiceServer(srv, newTxServer(deps.Store, deps.RPC, ledger))
	}
}

func Serve(ctx context.Context, addr string, deps Deps) error {
	if deps.Store == nil {
		return fmt.Errorf("mockchain grpc: nil store")
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("mockchain grpc listen %s: %w", addr, err)
	}
	srv := grpc.NewServer()
	Register(srv, deps)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(lis)
	}()

	select {
	case <-ctx.Done():
		srv.GracefulStop()
		return ctx.Err()
	case err := <-errCh:
		if err == grpc.ErrServerStopped {
			return nil
		}
		return err
	}
}

func NewInProcessServer(deps Deps) (*grpc.Server, net.Listener, error) {
	if deps.Store == nil {
		return nil, nil, fmt.Errorf("mockchain grpc: nil store")
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	srv := grpc.NewServer()
	Register(srv, deps)
	go func() { _ = srv.Serve(lis) }()
	return srv, lis, nil
}
