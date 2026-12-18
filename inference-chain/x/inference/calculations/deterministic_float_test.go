package calculations

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeterministicFloat(t *testing.T) {
	tests := []struct {
		seed       int64
		identifier string
		expected   string
	}{
		{
			seed:       12345,
			identifier: "inference-1",
			expected:   "0.5498462437774096",
		},
		{
			seed:       67890,
			identifier: "inference-2",
			expected:   "0.1626630352875919",
		},
		{
			seed:       0,
			identifier: "inference-3",
			expected:   "0.8815494969577052",
		},
		{
			seed:       -12345,
			identifier: "inference-4",
			expected:   "0.0456115115524204",
		},
		{
			seed:       999999999,
			identifier: "very-long-inference-identifier-string-just-to-be-sure",
			expected:   "0.9774181254878734",
		},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("seed_%d_id_%s", tt.seed, tt.identifier), func(t *testing.T) {
			result := DeterministicFloat(tt.seed, tt.identifier)
			require.Equal(t, tt.expected, result.String(), "DeterministicFloat result changed!")
		})
	}
}
