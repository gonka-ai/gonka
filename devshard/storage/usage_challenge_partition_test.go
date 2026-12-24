package storage

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type missingVotePartitionTracer struct {
	missing chan struct{}
	resume  chan struct{}
}

func (tracer *missingVotePartitionTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (tracer *missingVotePartitionTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	var failure *pgconn.PgError
	if errors.As(data.Err, &failure) && failure.Code == pgCheckViolation {
		select {
		case tracer.missing <- struct{}{}:
			select {
			case <-tracer.resume:
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
	}
}

// Test flow:
//  1. Remove the vote partition of an existing session and pause its writer after the failed insert.
//  2. Prune that epoch from a second store before allowing the writer to repair the missing partition.
//  3. Check both pruning paths leave the session and vote partitions absent and retain a later answer.
func TestPostgresUsageChallengeRepairCannotRecreatePrunedPartitions(t *testing.T) {
	const (
		expiredEpoch  = 8
		retainedEpoch = expiredEpoch + 1
		expiredID     = "expired"
		retainedID    = "retained"
		inferenceID   = 12
		voterSlot     = 1
	)
	for _, testCase := range []struct {
		name  string
		prune func(*Postgres) error
	}{
		{"single epoch", func(store *Postgres) error { return store.PruneEpoch(expiredEpoch) }},
		{"range", func(store *Postgres) error { return store.pruneBefore(retainedEpoch) }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := t.Context()
			tracer := &missingVotePartitionTracer{missing: make(chan struct{}), resume: make(chan struct{})}
			pool, cleanup := setupDevshardPostgresPool(t, tracer)
			t.Cleanup(cleanup)
			require.NoError(t, MigratePostgres(ctx, pool))
			writer := &Postgres{pool: pool, knownEpochs: make(map[uint64]struct{}), escrowIdx: make(map[string]uint64)}
			markPostgresIndexReadyForTest(writer)
			require.NoError(t, writer.CreateSession(paramsForEpoch(expiredID, expiredEpoch)))
			require.NoError(t, writer.CreateSession(paramsForEpoch(retainedID, retainedEpoch)))
			pruner := openUsageChallengePostgres(t)
			answer := usageChallengeVoteBytes(t, voterSlot)
			_, err := writer.StoreUsageChallengeVote(ctx, retainedID, inferenceID, retainedEpoch, answer)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, fmt.Sprintf("DROP TABLE %s", pgUsageChallengeVotesPartition(expiredEpoch)))
			require.NoError(t, err)
			completed := make(chan error, 1)
			go func() {
				_, err := writer.StoreUsageChallengeVote(ctx, expiredID, inferenceID, expiredEpoch, answer)
				completed <- err
			}()
			select {
			case <-tracer.missing:
			case err := <-completed:
				t.Fatalf("StoreUsageChallengeVote() = %v, want missing partition before repair", err)
			}
			pruneError := testCase.prune(pruner)
			close(tracer.resume)
			writeError := <-completed
			require.NoError(t, pruneError)
			require.ErrorIs(t, writeError, ErrSessionNotFound)
			partitions := listDevshardPartitions(t, pool)
			require.NotContains(t, partitions, pgSessionsPartition(expiredEpoch))
			require.NotContains(t, partitions, pgUsageChallengeVotesPartition(expiredEpoch))
			retained, err := pruner.LoadUsageChallengeVote(ctx, retainedID, inferenceID)
			require.NoError(t, err)
			require.Equal(t, answer, retained)
		})
	}
}

type votePartitionDropTracer struct {
	missingVotePartitionTracer
	partition string
	dropped   chan struct{}
	proceed   chan struct{}
}

func (tracer *votePartitionDropTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if data.SQL == "DROP TABLE IF EXISTS "+tracer.partition {
		return context.WithValue(ctx, tracer, true)
	}
	return ctx
}

func (tracer *votePartitionDropTracer) TraceQueryEnd(ctx context.Context, connection *pgx.Conn, data pgx.TraceQueryEndData) {
	if ctx.Value(tracer) == true && data.Err == nil {
		close(tracer.dropped)
		select {
		case <-tracer.proceed:
		case <-ctx.Done():
		}
		return
	}
	tracer.missingVotePartitionTracer.TraceQueryEnd(ctx, connection, data)
}

// Test flow:
//  1. Pause a writer on a missing vote partition and replace the partition before pruning starts.
//  2. Pause each pruning path just after the vote partition drops and before the index row is deleted.
//  3. Resume repair and require a missing session and no vote partition while the index still points to the epoch.
func TestPostgresUsageChallengeRepairDuringPrune(t *testing.T) {
	const (
		epoch     = 8
		escrow    = "expired"
		inference = 12
		slot      = 1
	)
	for _, testCase := range []struct {
		name  string
		prune func(*Postgres) error
	}{
		{"single epoch", func(store *Postgres) error { return store.PruneEpoch(epoch) }},
		{"range", func(store *Postgres) error { return store.pruneBefore(epoch + 1) }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx := t.Context()
			tracer := &votePartitionDropTracer{
				missingVotePartitionTracer: missingVotePartitionTracer{missing: make(chan struct{}), resume: make(chan struct{})},
				partition:                  pgUsageChallengeVotesPartition(epoch),
				dropped:                    make(chan struct{}),
				proceed:                    make(chan struct{}),
			}
			pool, cleanup := setupDevshardPostgresPool(t, tracer)
			t.Cleanup(cleanup)
			require.NoError(t, MigratePostgres(ctx, pool))
			writer := &Postgres{pool: pool, knownEpochs: make(map[uint64]struct{}), escrowIdx: make(map[string]uint64)}
			markPostgresIndexReadyForTest(writer)
			require.NoError(t, writer.CreateSession(paramsForEpoch(escrow, epoch)))
			pruner := &Postgres{pool: pool, knownEpochs: make(map[uint64]struct{}), escrowIdx: make(map[string]uint64)}
			markPostgresIndexReadyForTest(pruner)
			_, err := pool.Exec(ctx, fmt.Sprintf("DROP TABLE %s", tracer.partition))
			require.NoError(t, err)
			answer := usageChallengeVoteBytes(t, slot)
			completed := make(chan error, 1)
			go func() {
				_, err := writer.StoreUsageChallengeVote(ctx, escrow, inference, epoch, answer)
				completed <- err
			}()
			select {
			case <-tracer.missing:
			case err := <-completed:
				t.Fatalf("StoreUsageChallengeVote() = %v, want missing partition before repair", err)
			}
			pruned := make(chan error, 1)
			go func() {
				if err := pruner.ensurePartition(ctx, epoch); err != nil {
					pruned <- err
					return
				}
				pruned <- testCase.prune(pruner)
			}()
			select {
			case <-tracer.dropped:
			case err := <-pruned:
				close(tracer.resume)
				<-completed
				t.Fatalf("prune = %v, want vote partition drop", err)
			}
			defer func() {
				close(tracer.proceed)
				require.NoError(t, <-pruned)
			}()
			close(tracer.resume)
			require.ErrorIs(t, <-completed, ErrSessionNotFound)
			partitions := listDevshardPartitions(t, pool)
			require.Equal(t, 1, countSessionIndexRows(t, pool, epoch))
			require.NotContains(t, partitions, pgSessionsPartition(epoch))
			require.NotContains(t, partitions, tracer.partition)
		})
	}
}
