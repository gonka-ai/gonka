package filters

import "testing"

// Test flow:
//  1. Normalize request bodies with no tools, with an empty list, with tools, and with tools under a tool choice of "none" or "auto".
//  2. Assert the request has tools only where it declares a non-empty list, whatever the tool choice says.
func TestARequestHasToolsWhenItDeclaresANonEmptyList(t *testing.T) {
	const tools = `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`
	for name, testCase := range map[string]struct {
		fields string
		want   bool
	}{
		"no tools":         {fields: ``},
		"empty tools":      {fields: `,"tools":[]`},
		"tools":            {fields: `,` + tools, want: true},
		"tool choice none": {fields: `,` + tools + `,"tool_choice":"none"`, want: true},
		"tool choice auto": {fields: `,` + tools + `,"tool_choice":"auto"`, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := NormalizeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]`+testCase.fields+`}`), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if result.HasTools != testCase.want {
				t.Errorf("HasTools = %t, want %t", result.HasTools, testCase.want)
			}
		})
	}
}
