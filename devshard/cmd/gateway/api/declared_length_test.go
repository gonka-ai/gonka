package api

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

const (
	declaredBytes = 1 << 20
	arrivedAtOnce = 1 << 10
)

type slowly struct {
	source io.Reader
	onRead func()
}

func (s slowly) Read(into []byte) (int, error) {
	s.onRead()
	return s.source.Read(into[:min(len(into), arrivedAtOnce)])
}

// Test flow:
//  1. Read bodies whose declared length is true, too long, missing and too short, and one that breaks off, through a budget that has room for the length.
//  2. Assert the body and the error are those of a plain read, the budget held exactly the body at the end, and nothing once it is given back.
//  3. Assert the most the budget ever held: the declared length only once a quarter of it had arrived.
func TestADeclaredLengthIsReservedOnlyOnceAQuarterArrived(t *testing.T) {
	for name, testCase := range map[string]struct {
		sent     int
		declared int64
		breaks   bool
		mostHeld int64
	}{
		"true":                     {sent: declaredBytes, declared: declaredBytes, mostHeld: declaredBytes},
		"false, almost no body":    {sent: arrivedAtOnce, declared: declaredBytes, mostHeld: arrivedAtOnce},
		"false, half a body":       {sent: declaredBytes / 2, declared: declaredBytes, mostHeld: declaredBytes},
		"missing":                  {sent: declaredBytes, declared: -1, mostHeld: declaredBytes},
		"shorter than the body":    {sent: declaredBytes, declared: declaredBytes / 2, mostHeld: declaredBytes},
		"breaks off after a third": {sent: declaredBytes / 3, declared: declaredBytes, breaks: true, mostHeld: declaredBytes},
	} {
		t.Run(name, func(t *testing.T) {
			budget := NewBufferBudget(2 * declaredBytes)
			share := budget.forCaller("caller", 0)
			sent := strings.Repeat("a", testCase.sent)
			source, want := io.Reader(strings.NewReader(sent)), error(nil)
			if testCase.breaks {
				source, want = io.MultiReader(source, iotest.ErrReader(io.ErrUnexpectedEOF)), io.ErrUnexpectedEOF
			}
			mostHeld := int64(0)
			body, err := readAll(slowly{source, func() { mostHeld = max(mostHeld, budget.Held()) }}, testCase.declared, share)
			require.ErrorIs(t, err, want)
			require.Equal(t, sent, string(body))
			require.Equal(t, testCase.mostHeld, mostHeld)
			if err == nil {
				require.Equal(t, int64(len(body)), budget.Held())
				share.release(int64(len(body)))
			}
			require.Zero(t, budget.Held())
		})
	}
}

// Test flow:
//  1. Read a body that fits a budget its declared length does not fit, then one that is larger than the budget.
//  2. Assert the first is read whole with only its own bytes charged, the second is refused, and the budget is empty again.
func TestARefusedReservationLeavesTheBodyToGrow(t *testing.T) {
	budget := NewBufferBudget(declaredBytes / 2)
	share := budget.forCaller("caller", 0)
	body, err := readAll(slowly{strings.NewReader(strings.Repeat("a", declaredBytes/3)), func() {}}, declaredBytes, share)
	require.NoError(t, err)
	require.Len(t, body, declaredBytes/3)
	require.Equal(t, int64(len(body)), budget.Held())
	share.release(int64(len(body)))

	_, err = readAll(slowly{strings.NewReader(strings.Repeat("a", declaredBytes)), func() {}}, declaredBytes, share)
	require.ErrorIs(t, err, ErrRequestBodiesFull)
	require.Zero(t, budget.Held())
}
