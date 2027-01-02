package main

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

	"common/chain"
	"common/chainoracle/blocks"

	"devshard/chainoracle/blocks/direct"
	"devshard/chainoracle/blocks/headertime"
	"devshard/state"
)

const headerFollowInterval = 500 * time.Millisecond

const headerBackfillLimit = 2048

const headerBackfillBudget = 30 * time.Second

// See devshard/docs/devshardd.md#devshard-host.
func chainOracleFromEnv(ctx context.Context) (blocks.BlockOracle, state.HeaderTimeSource) {
	rpc := strings.TrimSpace(os.Getenv("NODE_RPC_URL"))
	if rpc == "" {
		rpc = strings.TrimSpace(os.Getenv("DEVSHARD_CHAIN_RPC"))
	}
	grpcURL := strings.TrimSpace(os.Getenv("NODE_GRPC_URL"))
	if rpc == "" && grpcURL == "" {
		return nil, nil
	}
	if grpcURL == "" {
		grpcURL = grpcURLFromRPC(rpc)
	}
	client, err := chain.NewWithQueryFallback(grpcURL, rpc)
	if err != nil {
		log.Printf("chain oracle: %v", err)
		return nil, nil
	}
	oracle := direct.NewFromChain(client)
	src := headertime.New()
	seedCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var last int64
	if hdr, err := oracle.Latest(seedCtx); err != nil || hdr == nil || hdr.Height <= 0 || len(hdr.BlockHash) == 0 {
		log.Printf("chain oracle: latest header unavailable: %v", err)
	} else {
		src.Observe(hdr, headertime.OriginChain, false)
		last = hdr.Height
		log.Printf("chain oracle: seeded header height=%d", hdr.Height)
		fillCtx, fillCancel := context.WithTimeout(ctx, headerBackfillBudget)
		backfillChainHeaders(fillCtx, oracle, src, last)
		fillCancel()
	}
	go followChainHeaders(ctx, oracle, src, last)
	return oracle, src
}

func backfillChainHeaders(ctx context.Context, oracle blocks.BlockOracle, src *headertime.Source, tip int64) {
	if oracle == nil || src == nil || tip <= 1 {
		return
	}
	from := tip - headerBackfillLimit
	if from < 1 {
		from = 1
	}
	stored := 0
	for h := tip - 1; h >= from; h-- {
		if ctx.Err() != nil {
			break
		}
		mid, err := oracle.At(ctx, h)
		if err != nil || mid == nil || mid.Height <= 0 || len(mid.BlockHash) == 0 {
			continue
		}
		src.Observe(mid, headertime.OriginChain, false)
		stored++
	}
	if stored > 0 {
		log.Printf("chain oracle: backfilled %d headers below height %d", stored, tip)
	}
}

func followChainHeaders(ctx context.Context, oracle blocks.BlockOracle, src *headertime.Source, last int64) {
	if oracle == nil || src == nil {
		return
	}
	ticker := time.NewTicker(headerFollowInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			last = observeChainProgress(ctx, oracle, src, last)
		}
	}
}

func observeChainProgress(ctx context.Context, oracle blocks.BlockOracle, src *headertime.Source, last int64) int64 {
	if oracle == nil || src == nil {
		return last
	}
	hdr, err := oracle.Latest(ctx)
	if err != nil || hdr == nil || hdr.Height <= 0 || len(hdr.BlockHash) == 0 {
		return last
	}
	if hdr.Height <= last {
		return last
	}
	for h := last + 1; h < hdr.Height; h++ {
		mid, midErr := oracle.At(ctx, h)
		if midErr != nil || mid == nil || mid.Height <= 0 || len(mid.BlockHash) == 0 {
			continue
		}
		src.Observe(mid, headertime.OriginChain, false)
	}
	src.Observe(hdr, headertime.OriginChain, false)
	return hdr.Height
}

func grpcURLFromRPC(rpc string) string {
	u := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rpc), "https://"), "http://")
	return strings.Replace(u, ":26657", ":9090", 1)
}
