package filters

import (
	"strings"
	"testing"
)

// Test flow:
//  1. Run `validStructuredOutputs` on regex, grammar and structural_tag constraints that xgrammar (0.2.7 on mlnode 3.0.16, 0.1.33 on 3.0.14) fails to compile while llguidance accepts them.
//  2. Assert each is rejected, and that the xgrammar-compatible neighbours of each shape still pass.
func TestStructuredOutputsRejectsXgrammarIncompatible(t *testing.T) {
	rule := validStructuredOutputs(testStructuredOutputsBounds())
	rejected := map[string]string{
		"regex unicode class":       `{"regex":"\\p{L}+"}`,
		"regex negated class":       `{"regex":"\\PL"}`,
		"regex inline flag":         `{"regex":"(?i)abc"}`,
		"regex flag group":          `{"regex":"x(?s:.)"}`,
		"regex named group":         `{"regex":"(?P<n>a)"}`,
		"regex nul":                 `{"regex":"[a-z]{1,5}\u0000?"}`,
		"regex braced range start":  `{"regex":"[\\x{41}-z]"}`,
		"regex quantified braced":   `{"regex":"\\x{41}+"}`,
		"regex leading bracket":     `{"regex":"[]a]"}`,
		"regex empty last branch":   `{"regex":"[a-z]+|"}`,
		"regex empty first branch":  `{"regex":"(?:|a)+"}`,
		"regex double bar":          `{"regex":"a||b"}`,
		"regex anchor-only branch":  `{"regex":"a|^"}`,
		"grammar duplicate root":    `{"grammar":"root ::= \"a\"\nroot ::= \"b\""}`,
		"grammar duplicate rule":    `{"grammar":"root ::= x\nx ::= \"a\"\nx ::= \"b\""}`,
		"grammar empty alternative": `{"grammar":"root ::= \"a\" | "}`,
		"grammar class escape \\w":  `{"grammar":"root ::= [\\w]"}`,
		"grammar any char":          `{"grammar":"root ::= \"a\" ."}`,
		"lark regex terminal":       `{"grammar":"start: WORD\nWORD: /[a-z]+/"}`,
		"lark range":                `{"grammar":"start: \"a\"..\"z\""}`,
		"lark json":                 `{"grammar":"start: %json {\"type\":\"object\"}"}`,
		"structural tag schema":     `{"structural_tag":{"structures":[{"begin":"<f>","schema":{"type":"string","pattern":"\\p{L}+"},"end":"</f>"}],"triggers":["<f>"]}}`,
	}
	for name, constraint := range rejected {
		document := parseTestDocument(t, `{"structured_outputs":`+constraint+`}`)
		if err := runRule(t, document, "structured_outputs", rule); err == nil {
			t.Errorf("%s: accepted, want a rejection", name)
		}
	}
	accepted := map[string]string{
		"regex class":               `{"regex":"[\\p{L}a-z]+\\d{2,3}?"}`,
		"regex groups":              `{"regex":"(?:ab)+(?<n>c)\\x41\\x{42}"}`,
		"regex literal p":           `{"regex":"\\\\p\\Q.*\\E"}`,
		"regex alternatives":        `{"regex":"x|y|(z|[|]|a\\||\\Q|\\E)()"}`,
		"regex empty last in group": `{"regex":"^(\\d{3}|)$|(a|b|)"}`,
		"grammar ebnf":              `{"grammar":"root ::= item (\",\" item)*  # list\nitem ::= [a-zA-Z_] [a-z0-9-]{0,5} | \"\\u00e9\"\n  | (\"x\")\n  +"}`,
		"grammar lark":              `{"grammar":"start: \"hello\""}`,
		"grammar escapes":           `{"grammar":"root ::= [0-9\\.\\(\\)]+ \"\\/\\'\\a\""}`,
		"grammar spaced repetition": `{"grammar":"root ::= [a-z]{1, 10} \"\\x4\" []"}`,
		"grammar lookahead":         `{"grammar":"root ::= x [^]\nx ::= \"a\" (= \"b\")"}`,
		"grammar lark alternatives": `{"grammar":"?start: x\nx: 'a'\n  | \"b\""}`,
		"structural tag":            `{"structural_tag":{"structures":[{"begin":"<f>","schema":{"type":"string","pattern":"[a-z]+"},"end":"</f>"}],"triggers":["<f>"]}}`,
	}
	for name, constraint := range accepted {
		document := parseTestDocument(t, `{"structured_outputs":`+constraint+`}`)
		if err := runRule(t, document, "structured_outputs", rule); err != nil {
			t.Errorf("%s: %v, want nil", name, err)
		}
	}
}

// Test flow:
//  1. Check schemas whose pattern, patternProperties key or numeric bound xgrammar fails to compile.
//  2. Assert each is rejected and the compatible variant passes.
func TestSchemaBoundsRejectsXgrammarIncompatible(t *testing.T) {
	bounds := generousBounds()
	rejected := map[string]map[string]any{
		"pattern unicode class":       {"type": "string", "pattern": `\p{L}+`},
		"patternProperties key":       {"type": "object", "patternProperties": map[string]any{`\p{L}`: map[string]any{"type": "string"}}},
		"fractional integer minimum":  {"type": "integer", "minimum": 1.5},
		"fractional integer maximum":  {"type": []any{"integer", "null"}, "maximum": -0.5},
		"boolean exclusiveMinimum":    {"type": "number", "exclusiveMinimum": true},
		"negative multipleOf":         {"type": "number", "multipleOf": -1.0},
		"integer maximum past int64":  {"type": "integer", "maximum": 1e20},
		"integer exclusiveMax 2^63":   {"type": "integer", "exclusiveMaximum": 9223372036854775808.0},
		"array minItems 2^31":         {"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 2147483648.0},
		"array maxItems 1e5":          {"type": "array", "items": map[string]any{"type": "integer", "multipleOf": 3.0}, "maxItems": 1e5},
		"object maxProperties 2^31":   {"type": "object", "maxProperties": 2147483648.0},
		"string minLength 2^31":       {"type": "string", "minLength": 2147483648.0},
		"negative minLength":          {"type": "string", "minLength": -1.0},
		"fractional maxItems":         {"type": "array", "maxItems": 2.5},
		"closed object minProperties": {"type": "object", "minProperties": 1.0},
		"nullable closed minProps":    {"type": []any{"object", "null"}, "minProperties": 1.0, "additionalProperties": false},
		"pattern empty branch":        {"type": "string", "pattern": "^(|a)$"},
		"pattern anchor-only middle":  {"type": "string", "pattern": "a|^|b"},
		"property name with quote":    {"type": "object", "properties": map[string]any{`say "hi"`: map[string]any{"type": "string"}}},
		"property name with newline":  {"type": "object", "properties": map[string]any{"a\nb": map[string]any{"type": "string"}}},
		"required name with NUL":      {"type": "object", "required": []any{"\x00"}},
	}
	for name, schema := range rejected {
		wrapped := map[string]any{"type": "object", "properties": map[string]any{"v": schema}}
		if err := bounds.Check(wrapped); err == nil {
			t.Errorf("%s: accepted, want a rejection", name)
		}
	}
	accepted := []map[string]any{
		{"type": "string", "pattern": `[\p{L}]+`},
		{"type": "integer", "minimum": 2.0, "exclusiveMaximum": 10.0, "multipleOf": 2.0},
		{"type": "number", "minimum": 1.5, "multipleOf": 0.5},
		{"type": "number", "maximum": 1e20},
		{"type": "integer", "minimum": -1e15, "maximum": 9.2e18},
		{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 1.0, "maxItems": 16384.0},
		{"type": "string", "minLength": 1.0, "maxLength": 1e6},
		{"type": "object", "minProperties": 1.0, "maxProperties": 2147483647.0, "additionalProperties": true},
		{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "minProperties": 1.0},
		{"type": "string", "pattern": `^$|^[0-9]{5}$|(a|)`},
		{"type": "object", "properties": map[string]any{"a\\b\t\u00e9": map[string]any{"type": "string"}}, "required": []any{"a\\b\t\u00e9"}},
	}
	for _, schema := range accepted {
		if err := bounds.Check(schema); err != nil {
			t.Errorf("%v: %v, want nil", schema, err)
		}
	}
}

// Test flow:
//  1. Convert Lark grammars with the vLLM converter's mirror.
//  2. Assert the EBNF matches what vLLM produces and the inputs vLLM rejects are rejected.
func TestConvertLarkToEBNFMatchesVLLM(t *testing.T) {
	got, err := convertLarkToEBNF("rule: 'hello'\n  | \"x\" # c\nstart: rule+")
	if err != nil || got != "root ::= start\nrule ::= \"hello\" | \"x\"\nstart ::= rule+" {
		t.Fatalf("convertLarkToEBNF = %q, %v", got, err)
	}
	for _, bad := range []string{"  ", "start: \"a\nb\"", "| \"a\"", "start: x"} {
		if _, err := convertLarkToEBNF(bad); err == nil {
			t.Errorf("convertLarkToEBNF(%q) accepted, want an error", bad)
		}
	}
	if !strings.Contains(xgrammarGrammarProblem("start: x\nx: \"1\"\nx: \"2\""), "more than once") {
		t.Errorf("duplicate Lark rule not reported")
	}
}

// Test flow:
//  1. Send numeric schema bounds through the parsed request, where numbers arrive as json.Number.
//  2. Assert whole bounds pass on each schema-carrying field and a fractional integer bound is rejected.
func TestSchemaNumbersThroughParsedRequest(t *testing.T) {
	ok := `{"type":"object","properties":{"n":{"type":"integer","minimum":1,"maximum":100,"exclusiveMinimum":0},"x":{"type":"number","minimum":0.5,"multipleOf":0.25}}}`
	bad := `{"type":"object","properties":{"n":{"type":"integer","minimum":1.5}}}`
	edge := `{"type":"object","properties":{"n":{"type":"integer","maximum":9223372036854775807}}}`
	over := `{"type":"object","properties":{"n":{"type":"integer","maximum":9223372036854775808}}}`
	cases := []struct {
		name, param string
		rule        RuleFunc
		body        func(schema string) string
	}{
		{"tools", "tools", validTools(testToolsBounds(), "auto"), func(s string) string {
			return `{"tools":[{"type":"function","function":{"name":"f","description":"f","parameters":` + s + `}}]}`
		}},
		{"response_format", "response_format", validResponseFormat(testResponseFormatBounds(), responseFormatMaxNameLen), func(s string) string {
			return `{"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":` + s + `}}}`
		}},
		{"structured_outputs", "structured_outputs", validStructuredOutputs(testStructuredOutputsBounds()), func(s string) string {
			return `{"structured_outputs":{"json":` + s + `}}`
		}},
	}
	for _, c := range cases {
		if err := runRule(t, parseTestDocument(t, c.body(ok)), c.param, c.rule); err != nil {
			t.Errorf("%s: whole bounds rejected: %v", c.name, err)
		}
		if err := runRule(t, parseTestDocument(t, c.body(bad)), c.param, c.rule); err == nil {
			t.Errorf("%s: fractional integer bound accepted", c.name)
		}
		if err := runRule(t, parseTestDocument(t, c.body(edge)), c.param, c.rule); err != nil {
			t.Errorf("%s: int64 max bound rejected: %v", c.name, err)
		}
		if err := runRule(t, parseTestDocument(t, c.body(over)), c.param, c.rule); err == nil {
			t.Errorf("%s: integer bound past int64 accepted", c.name)
		}
	}
}
