package observer_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"common/chainoracle/blocks"
	"devshard/chainoracle/blocks/observer"
	"devshard/chainoracle/blocks/verifier"
	"devshard/signing"

	"github.com/stretchr/testify/require"
)

func genValidators(t *testing.T, n int) ([]observer.MockValidator, []verifier.Validator) {
	t.Helper()
	mocks := make([]observer.MockValidator, 0, n)
	verifiers := make([]verifier.Validator, 0, n)
	for i := 0; i < n; i++ {
		s, err := signing.GenerateKey()
		require.NoError(t, err)
		addr, err := blocks.AddressBytes(s.PublicKeyBytes())
		require.NoError(t, err)
		mocks = append(mocks, observer.MockValidator{Signer: s, Address: addr, Power: 1})
		verifiers = append(verifiers, verifier.Validator{Address: append([]byte(nil), addr...), Power: 1})
	}
	return mocks, verifiers
}

func newMockForTest(t *testing.T, seed int64) (*observer.Mock, *verifier.Verifier) {
	t.Helper()
	mocks, verifiers := genValidators(t, 10)

	m, err := observer.NewMock(observer.MockConfig{
		ChainID:       "gonka-test",
		Validators:    mocks,
		BlockInterval: 2 * time.Second,
		Seed:          seed,
		Start:         time.Unix(1_700_000_000, 0).UTC(),
		InitialHeight: 1,
	})
	require.NoError(t, err)

	vs, err := verifier.NewValidatorSet("gonka-test", verifiers)
	require.NoError(t, err)
	return m, verifier.New(vs)
}

func TestMockObserver_MonotonicHeight(t *testing.T) {
	m, v := newMockForTest(t, 42)

	var last int64
	for i := 0; i < 5; i++ {
		h, err := m.AdvanceOne()
		require.NoError(t, err)
		require.Greater(t, h.Height, last)
		require.NoError(t, v.Verify(h, last))
		last = h.Height
	}
}

func TestMockObserver_Cadence(t *testing.T) {
	m, _ := newMockForTest(t, 7)

	h1, err := m.AdvanceOne()
	require.NoError(t, err)
	h2, err := m.AdvanceOne()
	require.NoError(t, err)
	require.Equal(t, 2*time.Second, h2.Time.Sub(h1.Time))
}

func TestMockObserver_DeterministicForSameSeed(t *testing.T) {
	mocks, _ := genValidators(t, 10)

	cfg := observer.MockConfig{
		ChainID:       "gonka-test",
		Validators:    mocks,
		BlockInterval: time.Second,
		Seed:          123,
		Start:         time.Unix(1, 0).UTC(),
		InitialHeight: 1,
	}

	a, err := observer.NewMock(cfg)
	require.NoError(t, err)
	b, err := observer.NewMock(cfg)
	require.NoError(t, err)

	for i := 0; i < 4; i++ {
		ha, err := a.AdvanceOne()
		require.NoError(t, err)
		hb, err := b.AdvanceOne()
		require.NoError(t, err)
		require.True(t,
			bytes.Equal(blocks.CanonicalHeaderBytes(ha), blocks.CanonicalHeaderBytes(hb)),
			"canonical bytes diverged at height %d", ha.Height,
		)
		require.Equal(t, len(ha.Commit.Signatures), len(hb.Commit.Signatures))
	}
}

func TestMockObserver_MultiValidator_QuorumFloor(t *testing.T) {
	m, v := newMockForTest(t, 777)
	total := int64(0)
	for _, val := range []int64{1, 1, 1, 1, 1, 1, 1, 1, 1, 1} {
		total += val
	}

	seenFull := false
	seenPartial := false
	for i := 0; i < 200; i++ {
		h, err := m.AdvanceOne()
		require.NoError(t, err)
		require.NoError(t, v.Verify(h, h.Height-1))

		sigs := int64(len(h.Commit.Signatures))
		require.GreaterOrEqual(t, sigs, int64(1), "height %d: empty commit", h.Height)
		require.LessOrEqual(t, sigs, total, "height %d: more sigs than validators", h.Height)

		require.Greater(t, 4*sigs, 3*total,
			"height %d: only %d of %d sigs retained", h.Height, sigs, total)

		if sigs == total {
			seenFull = true
		} else {
			seenPartial = true
		}
	}
	require.True(t, seenFull, "expected at least one fully-signed block")
	require.True(t, seenPartial, "expected at least one partially-signed block")
}

func TestMockObserver_Subscribe_FanOut(t *testing.T) {
	m, v := newMockForTest(t, 9)

	_, err := m.AdvanceOne()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch1, err := m.Subscribe(ctx, 1)
	require.NoError(t, err)
	ch2, err := m.Subscribe(ctx, 1)
	require.NoError(t, err)

	drain := func(ch <-chan *blocks.Header) *blocks.Header {
		select {
		case h := <-ch:
			return h
		case <-time.After(2 * time.Second):
			t.Fatal("timeout waiting for header")
		}
		return nil
	}
	r1 := drain(ch1)
	r2 := drain(ch2)
	require.Equal(t, int64(1), r1.Height)
	require.Equal(t, int64(1), r2.Height)

	for i := 0; i < 3; i++ {
		_, err := m.AdvanceOne()
		require.NoError(t, err)
	}
	for want := int64(2); want <= 4; want++ {
		h1 := drain(ch1)
		h2 := drain(ch2)
		require.Equal(t, want, h1.Height)
		require.Equal(t, want, h2.Height)
		require.NoError(t, v.Verify(h1, want-1))
	}
}

func TestMockObserver_Subscribe_DropSlowCatchUp(t *testing.T) {
	m, _ := newMockForTest(t, 1)
	for i := 0; i < 16+5; i++ {
		_, err := m.AdvanceOne()
		require.NoError(t, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := m.Subscribe(ctx, 1)
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond)

	n := 0
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				require.LessOrEqual(t, n, 16, "should drop once the 16-slot buffer fills")
				return
			}
			n++
		case <-deadline:
			t.Fatal("expected slow catch-up subscriber to be dropped and channel closed")
		}
	}
}

func TestMockObserver_Subscribe_CatchUpThenLiveMonotonic(t *testing.T) {
	m, _ := newMockForTest(t, 3)
	for i := 0; i < 5; i++ {
		_, err := m.AdvanceOne()
		require.NoError(t, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := m.Subscribe(ctx, 1)
	require.NoError(t, err)

	advDone := make(chan struct{})
	go func() {
		defer close(advDone)
		for i := 0; i < 10; i++ {
			_, err := m.AdvanceOne()
			require.NoError(t, err)
		}
	}()

	var last int64
	got := 0
	timeout := time.After(5 * time.Second)
	for got < 15 {
		select {
		case h, ok := <-ch:
			require.True(t, ok, "channel closed early at got=%d last=%d", got, last)
			require.Greater(t, h.Height, last)
			last = h.Height
			got++
		case <-timeout:
			t.Fatalf("timeout got=%d last=%d", got, last)
		}
	}
	<-advDone
}

func TestMockObserver_At_ReturnsHistory(t *testing.T) {
	m, _ := newMockForTest(t, 11)
	for i := 0; i < 3; i++ {
		_, err := m.AdvanceOne()
		require.NoError(t, err)
	}
	h, err := m.At(context.Background(), 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), h.Height)

	_, err = m.At(context.Background(), 99)
	require.Error(t, err)
}

func TestMockObserver_Prove_StableForSameInput(t *testing.T) {
	m, _ := newMockForTest(t, 13)
	_, err := m.AdvanceOne()
	require.NoError(t, err)
	_, err = m.AdvanceOne()
	require.NoError(t, err)

	p1, err := m.Prove(context.Background(), "/escrow/42", 2)
	require.NoError(t, err)
	p2, err := m.Prove(context.Background(), "/escrow/42", 2)
	require.NoError(t, err)
	require.Equal(t, p1, p2)

	p3, err := m.Prove(context.Background(), "/escrow/43", 2)
	require.NoError(t, err)
	require.NotEqual(t, p1.Ops, p3.Ops)
}

func TestMockObserver_RejectsBadConfig(t *testing.T) {
	_, err := observer.NewMock(observer.MockConfig{ChainID: ""})
	require.Error(t, err)

	_, err = observer.NewMock(observer.MockConfig{
		ChainID:    "gonka-test",
		Validators: nil,
	})
	require.Error(t, err)

	s, err := signing.GenerateKey()
	require.NoError(t, err)
	_, err = observer.NewMock(observer.MockConfig{
		ChainID: "gonka-test",
		Validators: []observer.MockValidator{
			{Signer: s, Address: []byte{1, 2, 3}, Power: 1},
		},
	})
	require.Error(t, err)

	addr, err := blocks.AddressBytes(s.PublicKeyBytes())
	require.NoError(t, err)
	_, err = observer.NewMock(observer.MockConfig{
		ChainID: "gonka-test",
		Validators: []observer.MockValidator{
			{Signer: s, Address: addr, Power: 1},
			{Signer: s, Address: addr, Power: 1},
		},
	})
	require.Error(t, err)
}

func TestMockObserver_PowerWeighted_HeavyAlwaysSigns(t *testing.T) {
	heavy, err := signing.GenerateKey()
	require.NoError(t, err)
	heavyAddr, err := blocks.AddressBytes(heavy.PublicKeyBytes())
	require.NoError(t, err)

	validators := []observer.MockValidator{
		{Signer: heavy, Address: heavyAddr, Power: 5},
	}
	verifiers := []verifier.Validator{
		{Address: append([]byte(nil), heavyAddr...), Power: 5},
	}
	for i := 0; i < 5; i++ {
		s, err := signing.GenerateKey()
		require.NoError(t, err)
		addr, err := blocks.AddressBytes(s.PublicKeyBytes())
		require.NoError(t, err)
		validators = append(validators, observer.MockValidator{Signer: s, Address: addr, Power: 1})
		verifiers = append(verifiers, verifier.Validator{Address: append([]byte(nil), addr...), Power: 1})
	}

	m, err := observer.NewMock(observer.MockConfig{
		ChainID:       "gonka-test",
		Validators:    validators,
		BlockInterval: time.Second,
		Seed:          314,
		InitialHeight: 1,
	})
	require.NoError(t, err)
	vs, err := verifier.NewValidatorSet("gonka-test", verifiers)
	require.NoError(t, err)
	v := verifier.New(vs)

	for i := 0; i < 200; i++ {
		h, err := m.AdvanceOne()
		require.NoError(t, err)

		foundHeavy := false
		totalPower := int64(0)
		for _, sig := range h.Commit.Signatures {
			if bytes.Equal(sig.ValidatorAddress, heavyAddr) {
				foundHeavy = true
				totalPower += 5
			} else {
				totalPower += 1
			}
		}
		require.True(t, foundHeavy,
			"height %d: heavy validator dropped; would leave <= 5 power which violates > 3/4",
			h.Height)
		require.Greater(t, 4*totalPower, 3*int64(10),
			"height %d: retained power %d violates > 3/4 floor", h.Height, totalPower)
		require.NoError(t, v.Verify(h, h.Height-1))
	}
}

func TestMockObserver_SignerRotation(t *testing.T) {
	mocks, _ := genValidators(t, 10)
	m, err := observer.NewMock(observer.MockConfig{
		ChainID:       "gonka-test",
		Validators:    mocks,
		BlockInterval: time.Second,
		Seed:          2024,
		InitialHeight: 1,
	})
	require.NoError(t, err)

	absences := make([]int, len(mocks))
	const blocks = 500
	for i := 0; i < blocks; i++ {
		h, err := m.AdvanceOne()
		require.NoError(t, err)
		present := make(map[string]struct{}, len(h.Commit.Signatures))
		for _, sig := range h.Commit.Signatures {
			present[string(sig.ValidatorAddress)] = struct{}{}
		}
		for j, v := range mocks {
			if _, ok := present[string(v.Address)]; !ok {
				absences[j]++
			}
		}
	}
	for j, count := range absences {
		require.Greater(t, count, 0,
			"validator %d never dropped across %d blocks — rotation stuck", j, blocks)
	}
}

func TestMockObserver_SingleValidator_FullSign(t *testing.T) {
	for _, n := range []int{1, 2, 3} {
		mocks, verifiers := genValidators(t, n)
		m, err := observer.NewMock(observer.MockConfig{
			ChainID:       "gonka-test",
			Validators:    mocks,
			BlockInterval: time.Second,
			Seed:          1,
			InitialHeight: 1,
		})
		require.NoError(t, err)
		vs, err := verifier.NewValidatorSet("gonka-test", verifiers)
		require.NoError(t, err)
		v := verifier.New(vs)

		for i := 0; i < 20; i++ {
			h, err := m.AdvanceOne()
			require.NoError(t, err)
			require.Equal(t, n, len(h.Commit.Signatures),
				"n=%d height=%d: expected full commit when drop budget is 0", n, h.Height)
			require.NoError(t, v.Verify(h, h.Height-1))
		}
	}
}
