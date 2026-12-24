package video

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type zeroReader struct{}

func (zeroReader) Read(piece []byte) (int, error) { return len(piece), nil }

type nodeAnswer func(*http.Request) (*http.Response, error)

func (answer nodeAnswer) RoundTrip(request *http.Request) (*http.Response, error) {
	return answer(request)
}

// Test flow:
//  1. Open a video whose ML node sends the longest message allowed, and one byte more.
//  2. Assert the first passes in pieces of at most 1 MiB, and the second ends in an error, so the plugin of the checking node never judges it.
func TestAStepHasALargestSize(t *testing.T) {
	for name, message := range map[string]struct {
		size    int64
		wantErr error
	}{
		"at the limit":   {maxStepSize, nil},
		"over the limit": {maxStepSize + 1, errStepTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			library, err := NewLibrary(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, library.save(videoKey{testEscrow, 7}, job{Endpoint: testEndpoint, Committed: &committed{Commitment: Commitment{ID: "c0de"}}, MadeAt: time.Now()}))
			runner := NewRunner(library, &http.Client{Transport: nodeAnswer(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(io.LimitReader(zeroReader{}, message.size))}, nil
			})})

			longest := 0
			err = runner.OpenStep(t.Context(), testEscrow, 7, []byte{1}, nil, func(piece []byte) error {
				longest = max(longest, len(piece))
				return nil
			})

			require.ErrorIs(t, err, message.wantErr)
			require.LessOrEqual(t, longest, maxStepPiece)
		})
	}
}

// Test flow:
//  1. Ask for a step the ML node does not hand over: of videos made 100 and 115 minutes ago, one of unknown age, one its owner deleted, and one whose steps the node has deleted.
//  2. Assert only a video young enough and unknown to the node is reported missing, and the others too old. A node is asked about a young video only.
func TestAVideoIsMissingOnlyWhileItsStepsShouldBeKept(t *testing.T) {
	for name, testCase := range map[string]struct {
		madeAt    time.Time
		isDeleted bool
		status    int
		want      error
		isAsked   bool
	}{
		"young":         {madeAt: time.Now().Add(-100 * time.Minute), status: http.StatusNotFound, want: ErrNotFound, isAsked: true},
		"old":           {madeAt: time.Now().Add(-115 * time.Minute), status: http.StatusNotFound, want: ErrTooOld},
		"unknown age":   {status: http.StatusNotFound, want: ErrTooOld},
		"deleted":       {madeAt: time.Now(), isDeleted: true, status: http.StatusNotFound, want: ErrTooOld},
		"steps deleted": {madeAt: time.Now(), status: http.StatusGone, want: ErrTooOld, isAsked: true},
	} {
		t.Run(name, func(t *testing.T) {
			scripted := &mlNode{downloadStatus: testCase.status}
			runner, library := newTestRunner(t, scripted, t.TempDir())
			if !testCase.isDeleted {
				require.NoError(t, library.save(videoKey{testEscrow, 7}, job{Endpoint: testEndpoint, Committed: &committed{Commitment: Commitment{ID: "c0de"}}, MadeAt: testCase.madeAt}))
			}

			err := runner.OpenStep(t.Context(), testEscrow, 7, []byte{1}, nil, nil)

			require.ErrorIs(t, err, testCase.want)
			require.Equal(t, testCase.isAsked, len(scripted.downloads) == 1)
		})
	}
}
