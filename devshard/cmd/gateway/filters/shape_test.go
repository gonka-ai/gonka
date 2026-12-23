package filters

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Normalize a body with two messages, one tool and a four-member stop array, whose nodes and members are counted by hand.
//  2. Assert the Result's Shape holds exactly those messages, nodes, largest member count and tools.
func TestNormalizeRequestReportsTheShapeOfAKnownBody(t *testing.T) {
	t.Parallel()
	body := `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}],` +
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}}],` +
		`"stop":["a","b","c","d"]}`

	result, err := NormalizeRequest([]byte(body), Options{RoutedModel: "m"})

	require.NoError(t, err)
	require.Equal(t, Shape{Messages: 2, Nodes: 23, MaxMembers: 4, Tools: 1}, result.Shape)
}

// Test flow:
//  1. Normalize bodies that a structural bound, an unknown parameter and a tool-count limit each reject.
//  2. Assert each answer is an error and the Result's Shape holds what was counted before the rejection, zero for what was not reached.
func TestNormalizeRequestReportsTheShapeCountedBeforeARejection(t *testing.T) {
	t.Parallel()
	toolCount := defaultToolsMaxCount + 1
	tooManyTools := `{"model":"m","messages":[{"role":"user","content":"a"}],"tools":[` + strings.TrimSuffix(strings.Repeat(`{},`, toolCount), ",") + `]}`
	cases := []struct {
		name string
		body string
		want Shape
	}{
		{"an unknown parameter", `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"user","content":"b"}],"bogus":1}`, Shape{Messages: 2, Nodes: 9, MaxMembers: 3}},
		{"too many tools", tooManyTools, Shape{Messages: 1, Nodes: 6 + 2*toolCount, MaxMembers: toolCount, Tools: toolCount}},
		{"a body that is not an object", `[1,2,3]`, Shape{Nodes: 3, MaxMembers: 3}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result, err := NormalizeRequest([]byte(testCase.body), Options{RoutedModel: "m"})

			require.Error(t, err)
			require.Equal(t, testCase.want, result.Shape)
		})
	}
}

// Test flow:
//  1. Run `ensureStructuralBounds` with a node limit of 5 on a body of 8 nodes and with a member limit of 3 on a four-member array.
//  2. Assert each rejection still returns the nodes and the largest member count reached when it fired.
func TestEnsureStructuralBoundsReturnsTheCountsReachedAtARejection(t *testing.T) {
	t.Parallel()

	nodeShape, nodeErr := ensureStructuralBounds([]byte(`[[1],[2],[3],[4]]`), MaxNestingDepth, 5, MaxContainerMembers)
	memberShape, memberErr := ensureStructuralBounds([]byte(`[1,2,3,4]`), MaxNestingDepth, MaxStructuralNodes, 3)

	require.Error(t, nodeErr)
	require.Equal(t, Shape{Nodes: 6, MaxMembers: 3}, nodeShape)
	require.Error(t, memberErr)
	require.Equal(t, Shape{Nodes: 3, MaxMembers: 4}, memberShape)
}

// Test flow:
//  1. Run `ensureStructuralBounds` over bodies of empty, single-member, whitespace-padded and nested containers, and over a bare comma outside any container.
//  2. Assert the largest member count is zero for empty containers, one for a single member, and ignores the stray top-level comma.
func TestEnsureStructuralBoundsCountsMembersNotSeparators(t *testing.T) {
	t.Parallel()
	cases := []struct {
		body string
		want int
	}{
		{`{}`, 0},
		{`[ ]`, 0},
		{"[\n\t {} ]", 1},
		{`[1]`, 1},
		{`{"a":[]}`, 1},
		{`{"a":[ 1 , 2 , 3 ],"b":{}}`, 3},
		{`[[],{}]`, 2},
		{`1,2,3`, 0},
	}
	for _, testCase := range cases {
		shape, err := ensureStructuralBounds([]byte(testCase.body), MaxNestingDepth, MaxStructuralNodes, MaxContainerMembers)

		require.NoError(t, err, testCase.body)
		require.Equal(t, testCase.want, shape.MaxMembers, testCase.body)
	}
}
