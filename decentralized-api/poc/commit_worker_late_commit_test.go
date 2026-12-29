package poc

import (
	"fmt"
	"testing"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// A late commit is still in the mempool when the next one is sent. On the chain it lands in
// the same block as the newer one, which is rejected (one commit per model per block).
type scheduledCommit struct {
	sentAt  int64
	lands   int64
	timeout uint64
	entry   *types.PoCV2CommitEntry
}

type fakeCommitChain struct {
	subs        *[]finalWindowSubmission
	late        map[int64]int64
	tolerant    bool
	land        func(model string, count uint32)
	seen        int
	queue       []scheduledCommit
	counts      map[string]uint32
	landedBlock map[string]int64
	rejected    int
}

// mine lands every queued commit due in block: past its timeout it is dropped, a second one
// for a model in the block is rejected (unless the chain accepts a higher count), and a count
// that does not grow is rejected.
func (c *fakeCommitChain) mine(block int64) {
	for ; c.seen < len(*c.subs); c.seen++ {
		sub := (*c.subs)[c.seen]
		for _, entry := range sub.entries {
			c.queue = append(c.queue, scheduledCommit{sub.height, sub.height + 1 + c.late[sub.height], sub.timeout, entry})
		}
	}
	rest := c.queue[:0]
	for _, tx := range c.queue {
		model := tx.entry.ModelId
		sameBlock := c.landedBlock[model] == block
		switch {
		case tx.lands != block:
			rest = append(rest, tx)
		case uint64(block) > tx.timeout:
		case tx.entry.Count <= c.counts[model] || (sameBlock && !c.tolerant):
			c.rejected++
		default:
			c.counts[model] = tx.entry.Count
			c.landedBlock[model] = block
			c.land(model, tx.entry.Count)
		}
	}
	c.queue = rest
}

type commitTimeoutPolicy struct {
	name          string
	timeout       func(height int64, deadline uint64, produced uint64) uint64
	tolerantChain bool
}

// The three policies differ only in the timeout, so the worker's own timeout is replaced.
var commitTimeoutPolicies = []commitTimeoutPolicy{
	{name: "base", timeout: func(h int64, d, _ uint64) uint64 {
		if inFinalCommitWindow(h, d) {
			return d
		}
		return min(uint64(h)+uint64(storeCommitRetryBlocks), d)
	}},
	{name: "author", timeout: func(h int64, d, _ uint64) uint64 {
		if inFinalCommitWindow(h, d) {
			return uint64(h) + 1
		}
		return min(uint64(h)+uint64(storeCommitRetryBlocks), d)
	}},
	{name: "new", timeout: func(_ int64, _, produced uint64) uint64 { return produced }},
	{name: "base+chain-tolerance", tolerantChain: true, timeout: func(h int64, d, _ uint64) uint64 {
		if inFinalCommitWindow(h, d) {
			return d
		}
		return min(uint64(h)+uint64(storeCommitRetryBlocks), d)
	}},
}

type policyStoreRecorder struct {
	*finalWindowRecorder
	policy   commitTimeoutPolicy
	deadline uint64
}

func (r *policyStoreRecorder) SubmitPoCV2StoreCommitWithTimeout(msg *types.MsgPoCV2StoreCommit, timeout uint64) error {
	return r.finalWindowRecorder.SubmitPoCV2StoreCommitWithTimeout(msg, r.policy.timeout(r.worker.blockHeight, r.deadline, timeout))
}

type policyChallengeRecorder struct {
	*challengeFrequencyRecorder
	policy   commitTimeoutPolicy
	deadline uint64
}

func (r *policyChallengeRecorder) SubmitPoCChallengeStoreCommitWithTimeout(msg *types.MsgPoCChallengeStoreCommit, timeout uint64) error {
	return r.challengeFrequencyRecorder.SubmitPoCChallengeStoreCommitWithTimeout(msg, r.policy.timeout(r.worker.blockHeight, r.deadline, timeout))
}

// lateCommitCases name the commit by its distance to the deadline D: D-4 is the last mid-stage
// commit, D-3..D-1 are final-window commits. The map is blocks of delay by sending height.
var lateCommitCases = []struct {
	name string
	late func(deadline int64) map[int64]int64
}{
	{"a all on time", func(int64) map[int64]int64 { return nil }},
	{"b D-2 late", func(d int64) map[int64]int64 { return map[int64]int64{d - 2: 1} }},
	{"c D-2 and D-1 late", func(d int64) map[int64]int64 { return map[int64]int64{d - 2: 1, d - 1: 1} }},
	{"d D-4 lands with D-3", func(d int64) map[int64]int64 { return map[int64]int64{d - 4: 1} }},
	{"e D-1 late", func(d int64) map[int64]int64 { return map[int64]int64{d - 1: 1} }},
}

type lateCommitResult struct {
	count    uint32
	rejected int
}

func runStoreLateCommitCase(t *testing.T, policy commitTimeoutPolicy, late map[int64]int64) lateCommitResult {
	t.Helper()
	const deadline = 250
	w, r, q := newFinalWindowWorker(t, deadline-4)
	pr := &policyStoreRecorder{finalWindowRecorder: r, policy: policy, deadline: deadline}
	w.recorder = pr
	chain := &fakeCommitChain{
		subs: &r.submissions, late: late, tolerant: policy.tolerantChain,
		counts: map[string]uint32{}, landedBlock: map[string]int64{},
		land: func(model string, count uint32) { q.commitCounts["100|participant_addr|"+model] = count },
	}
	for h := int64(deadline - 4); h < deadline; h++ {
		growFinalWindowModels(t, w, uint32(h-(deadline-5)))
		chain.mine(h)
		setFinalWindowHeight(w.tracker, h)
		w.tick()
	}
	chain.mine(deadline)
	chain.mine(deadline + 1)
	require.Equal(t, chain.counts["model-a"], chain.counts["model-b"], "models are driven alike")
	return lateCommitResult{chain.counts["model-a"], chain.rejected}
}

func runChallengeLateCommitCase(t *testing.T, policy commitTimeoutPolicy, late map[int64]int64) lateCommitResult {
	t.Helper()
	const deadline = 1999
	w, r, ch := newChallengeFrequencyWorker(t)
	pr := &policyChallengeRecorder{challengeFrequencyRecorder: r, policy: policy, deadline: deadline}
	w.recorder = pr
	ch.Commits = []*types.PoCV2StoreCommit{{ModelId: "a", Count: 100}, {ModelId: "b", Count: 100}}
	chain := &fakeCommitChain{
		subs: &r.submissions, late: late, tolerant: policy.tolerantChain,
		counts: map[string]uint32{"a": 100, "b": 100}, landedBlock: map[string]int64{},
		land: func(model string, count uint32) {
			for _, c := range ch.Commits {
				if c.ModelId == model {
					c.Count = count
				}
			}
		},
	}
	for h := int64(deadline - 4); h < deadline; h++ {
		for _, model := range []string{"a", "b"} {
			growChallengeModel(t, w, model, uint32(100+4*(h-(deadline-5))))
		}
		chain.mine(h)
		sendChallengeAt(w, ch, h)
	}
	chain.mine(deadline)
	chain.mine(deadline + 1)
	require.Equal(t, chain.counts["a"], chain.counts["b"], "models are driven alike")
	return lateCommitResult{chain.counts["a"], chain.rejected}
}

// Test flow:
// 1. A commit goes out after every block from D-4 on, with a growing count, for store commits and for challenge commits.
// 2. A fake chain lands each one in the next block, or later when the case delays it, keeps one commit per model per block and drops a commit past its timeout.
// 3. Every policy runs every case; the table is logged. The new timeouts never reject a commit and never end below the author's count.
func TestCommitWorker_LateCommitPolicies(t *testing.T) {
	// Final counts by case for the new policy: store commits grow by 1 per block, challenge commits by 4 from 100.
	wantStore := map[string]uint32{"a all on time": 4, "b D-2 late": 4, "c D-2 and D-1 late": 2, "d D-4 lands with D-3": 4, "e D-1 late": 3}
	wantChallenge := map[string]uint32{"a all on time": 116, "b D-2 late": 116, "c D-2 and D-1 late": 108, "d D-4 lands with D-3": 116, "e D-1 late": 112}
	for _, kind := range []struct {
		name string
		run  func(*testing.T, commitTimeoutPolicy, map[int64]int64) lateCommitResult
		want map[string]uint32
		d    int64
	}{
		{"store", runStoreLateCommitCase, wantStore, 250},
		{"challenge", runChallengeLateCommitCase, wantChallenge, 1999},
	} {
		for _, tc := range lateCommitCases {
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				results := map[string]lateCommitResult{}
				line := ""
				for _, policy := range commitTimeoutPolicies {
					results[policy.name] = kind.run(t, policy, tc.late(kind.d))
					line += fmt.Sprintf(" %s=%d(rej %d)", policy.name, results[policy.name].count, results[policy.name].rejected)
				}
				t.Logf("final count:%s", line)
				got := results["new"]
				require.Zero(t, got.rejected, "a commit was rejected as a second one in its block")
				require.Equal(t, kind.want[tc.name], got.count)
				require.GreaterOrEqual(t, got.count, results["author"].count)
				require.Zero(t, results["base+chain-tolerance"].rejected)
			})
		}
	}
}

func growFinalWindowModels(t *testing.T, w *CommitWorker, count uint32) {
	t.Helper()
	for _, model := range []string{"model-a", "model-b"} {
		s, err := w.store.GetOrCreateStore(100, model)
		require.NoError(t, err)
		current, _, _, err := s.GetFlushedSnapshot()
		require.NoError(t, err)
		for n := current + 1; n <= count; n++ {
			require.NoError(t, s.AddWithNode(int32(n), []byte(fmt.Sprint(n)), "node-1"))
		}
		require.NoError(t, s.Flush())
	}
}
