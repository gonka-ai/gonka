package filters

import "testing"

// Test flow:
//  1. Normalize request bodies with no tools, with an empty list, with tools, and with tools the choice forbids.
//  2. Assert the model may call tools only where a non-empty list survives and the choice is not "none".
func TestToolsAreCallableUnlessAbsentOrForbidden(t *testing.T) {
	const tools = `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`
	for name, testCase := range map[string]struct {
		fields string
		want   bool
	}{
		"no tools":         {fields: ``},
		"empty tools":      {fields: `,"tools":[]`},
		"tools":            {fields: `,` + tools, want: true},
		"tool choice none": {fields: `,` + tools + `,"tool_choice":"none"`},
		"tool choice auto": {fields: `,` + tools + `,"tool_choice":"auto"`, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := NormalizeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]`+testCase.fields+`}`), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if result.ToolsCallable != testCase.want {
				t.Errorf("ToolsCallable = %t, want %t", result.ToolsCallable, testCase.want)
			}
		})
	}
}
