package filters

import "testing"

// Test flow:
//  1. Normalize request bodies with no tools, with an empty list, with tools under each tool choice, and with a message history that calls a tool or only answers one.
//  2. Assert the request has tools only where it declares a non-empty list or the history the host receives calls a tool.
func TestARequestHasToolsWhenItDeclaresThemOrItsHistoryCallsOne(t *testing.T) {
	const tools = `"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`
	const call = `,{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}`
	const answer = `,{"role":"tool","tool_call_id":"c1","content":"ok"}`
	for name, testCase := range map[string]struct {
		history string
		fields  string
		want    bool
	}{
		"no tools":            {fields: ``},
		"empty tools":         {fields: `,"tools":[]`},
		"tools":               {fields: `,` + tools, want: true},
		"tool choice none":    {fields: `,` + tools + `,"tool_choice":"none"`, want: true},
		"tool choice auto":    {fields: `,` + tools + `,"tool_choice":"auto"`, want: true},
		"called and answered": {history: call + answer, want: true},
		"called":              {history: call, want: true},
		"orphan tool answer":  {history: answer},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := NormalizeRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}`+testCase.history+`]`+testCase.fields+`}`), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if result.HasTools != testCase.want {
				t.Errorf("HasTools = %t, want %t", result.HasTools, testCase.want)
			}
		})
	}
}
