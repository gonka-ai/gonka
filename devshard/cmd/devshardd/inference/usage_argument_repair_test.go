//go:build devshard_test

package inference

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Cut a Unicode escape in a string after completed fields and an escaped key.
//  2. Check the render request preserves the earlier fields, original spelling and trailing spaces.
func TestUsageRenderRepairsTheOpenArgumentAfterCompletedFields(t *testing.T) {
	const prompt = `{"messages":[{"role":"user","content":"find it"}],"tools":[{"type":"function","function":{"name":"find","parameters":{"properties":{"query":{"type":"string"}}}}}]}`
	const arguments = `{"filters" : {"x":"a:b"}, "qu\u0065ry" : "猫  \u12`
	const want = `{"filters" : {"x":"a:b"}, "qu\u0065ry" : "猫  "}`
	call := &usageCall{id: "call_1"}
	call.name.WriteString("find")
	call.arguments.WriteString(arguments)

	allowance, known := types.UsageAllowanceFor(usageCountTestModel)
	require.True(t, known)
	plan, err := prepareUsageRender([]byte(prompt), usageAnswer{calls: []*usageCall{call}}, allowance)
	require.NoError(t, err)
	require.False(t, plan.cutToolArgument)

	var body struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(plan.fullTurn, &body))
	require.Len(t, body.Messages, 2)
	require.Len(t, body.Messages[1].ToolCalls, 1)
	require.Equal(t, want, body.Messages[1].ToolCalls[0].Function.Arguments)
}
