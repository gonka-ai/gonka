package heights

import (
	"context"
	"errors"
	"strings"
	"time"

	"common/chain"
	"common/chainoracle/blocks"
	"common/chainoracle/blocks/observer"
	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	ctypes "github.com/cometbft/cometbft/rpc/core/types"

	"devshard/chainoracle/blocks/direct"
	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/logging"
)

const rpcProbeTimeout = 3 * time.Second

type proofTipReader interface {
	LatestForProof(context.Context) (*blocks.Header, error)
}

type cometVerifier struct {
	*observer.Oracle
	header func(context.Context, *int64) (*ctypes.ResultHeader, error)
}

func (verifier *cometVerifier) LatestForProof(ctx context.Context) (*blocks.Header, error) {
	result, err := verifier.header(ctx, nil)
	if err != nil {
		return nil, errors.New("latest CometBFT header unavailable")
	}
	return observer.HeaderFromResultHeader(result)
}

func commitObserver(verified blocks.BlockOracle) *observer.Oracle {
	if verifier, ok := verified.(*cometVerifier); ok {
		return verifier.Oracle
	}
	oracle, _ := verified.(*observer.Oracle)
	return oracle
}

// NewHeaderTimes supplies historical headers and the live proof target to both session kinds.
func NewHeaderTimes(follower *Oracle, chainClient *chain.Client, verified blocks.BlockOracle) *headertime.Source {
	options := []headertime.Option{headertime.WithGateway()}
	var live blocks.BlockOracle
	if follower != nil && follower.BlockOracle != nil {
		live = follower.BlockOracle
	} else if _, readsLiveTip := verified.(proofTipReader); !readsLiveTip && chainClient != nil {
		live = direct.NewFromChain(chainClient)
	}
	proof := verified
	if proof == nil {
		logging.Warn("header times are not signature-verified", logkey.Subsystem, "heightsync")
		proof = live
	} else if live != nil {
		options = append(options, headertime.WithLatestOracle(live))
	}
	if proof != nil {
		options = append(options,
			headertime.WithProofOracle(proof),
			headertime.WithFiller(headertime.OracleFiller(proof, headertime.OriginChain, verified != nil)),
		)
	}
	source := headertime.New(options...)
	if oracle := commitObserver(verified); oracle != nil {
		oracle.SetPublish(publishVerified(source))
		oracle.SetPendingFloor(func() int64 { return int64(source.Floor()) })
	}
	return source
}

// CommitVerifiedOracle builds the commit verifier for the configured or derived CometBFT endpoint.
func CommitVerifiedOracle(grpcURL, rpcURL string) blocks.BlockOracle {
	return commitVerifiedOracle(grpcURL, rpcURL, newCommitVerifier)
}

func commitVerifiedOracle(grpcURL, rpcURL string, build func(cometRPC string) (blocks.BlockOracle, error)) blocks.BlockOracle {
	cometRPC := chain.ResolveRPCURL(grpcURL, rpcURL)
	if cometRPC == "" {
		return nil
	}
	verified, err := build(cometRPC)
	if err != nil {
		logging.Warn("the commit-verifying header source is unavailable", logkey.Subsystem, "heightsync")
		return nil
	}
	return probedVerifiedOracle(verified, strings.TrimSpace(rpcURL) == "")
}

// newCommitVerifier drops the client's error: it quotes the endpoint, which can carry credentials.
func newCommitVerifier(cometRPC string) (blocks.BlockOracle, error) {
	rpc, err := rpchttp.NewWithTimeout(cometRPC, "/websocket", uint(observer.DefaultRPCTimeout/time.Second))
	if err != nil {
		return nil, errors.New("the RPC client cannot be built")
	}
	verifier, err := observer.NewTendermint(observer.TendermintConfig{RPCURL: cometRPC, VerifyCommits: true})
	if err != nil {
		return nil, errors.New("the RPC client cannot be built")
	}
	return &cometVerifier{Oracle: verifier, header: rpc.Header}, nil
}

func probedVerifiedOracle(verified blocks.BlockOracle, derived bool) blocks.BlockOracle {
	ctx, cancel := context.WithTimeout(context.Background(), rpcProbeTimeout)
	defer cancel()
	if _, err := verified.Latest(ctx); err == nil {
		return verified
	}
	if derived {
		logging.Warn("the CometBFT RPC endpoint derived from the gRPC host does not answer, header times fall back to the unverified read; set DEVSHARD_CHAIN_RPC to verify them",
			logkey.Subsystem, "heightsync")
		return nil
	}
	logging.Warn("the CometBFT RPC endpoint in DEVSHARD_CHAIN_RPC does not answer, header lookups stay pending until it does",
		logkey.Subsystem, "heightsync")
	return verified
}
