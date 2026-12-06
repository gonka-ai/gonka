package filters

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	json "github.com/goccy/go-json"
)

// Bound families kept separate per schema-carrying field even where the values match. See README.md, "Schema bounds".
const (
	chatTemplateKwargsMaxDepth     = 16
	chatTemplateKwargsMaxSizeBytes = 16 * 1024
	chatTemplateKwargsMaxNodes     = 128

	toolsMaxDepth      = 16
	toolsMaxSizeBytes  = 64 * 1024
	toolsMaxNodes      = 256
	toolsMaxBranch     = 16
	toolsMaxEnum       = 256
	toolsMaxPatternLen = 512

	toolChoiceMaxNameLen = 64

	responseFormatMaxDepth      = 16
	responseFormatMaxSizeBytes  = 16 * 1024
	responseFormatMaxNodes      = 128
	responseFormatMaxBranch     = 16
	responseFormatMaxEnum       = 256
	responseFormatMaxNameLen    = 64
	responseFormatMaxPatternLen = 512

	structuredOutputsMaxDepth            = 16
	structuredOutputsMaxSizeBytes        = 16 * 1024
	structuredOutputsMaxNodes            = 128
	structuredOutputsMaxBranch           = 16
	structuredOutputsMaxEnum             = 256
	structuredOutputsMaxPatternLen       = 512
	structuredOutputsMaxChoiceEntries    = 256
	structuredOutputsMaxChoiceEntryLen   = 1024
	structuredOutputsMaxGrammarLen       = 8 * 1024
	structuredOutputsMaxGrammarNesting   = 200
	structuredOutputsMaxStructuralTagLen = 4 * 1024
)

// See README.md, "Schema bounds".
var (
	// validSchemaTypes are the JSON-Schema primitives; anything else crashes xgrammar's compiler (CVE-2025-48944).
	validSchemaTypes = map[string]struct{}{
		"string": {}, "number": {}, "integer": {}, "object": {}, "boolean": {}, "array": {}, "null": {},
	}

	forbiddenSchemaKeys = []string{"$ref", "$defs", "definitions"}
	branchSchemaKeys    = []string{"anyOf", "oneOf", "allOf"}

	schemaDataKeys = map[string]struct{}{
		"enum": {}, "const": {}, "default": {}, "examples": {}, "required": {}, "dependentRequired": {},
	}

	schemaChildMapKeys = map[string]struct{}{
		"properties": {}, "patternProperties": {}, "dependentSchemas": {},
	}
)

// SchemaBounds bounds a JSON-Schema payload's shape and size. See README.md, "Schema bounds".
type SchemaBounds struct {
	MaxDepth      int
	MaxNodes      int
	MaxSizeBytes  int
	MaxBranch     int
	MaxEnum       int
	MaxPatternLen int
}

// Check walks schema for structural violations before measuring its serialized size.
func (b SchemaBounds) Check(schema map[string]any) error {
	var nodes int
	if err := b.walk(schema, 1, &nodes); err != nil {
		return err
	}
	return checkSize(schema, b.MaxSizeBytes)
}

// checkGrammarSchema is Check for a schema vLLM compiles into a grammar; tools under auto/none are not compiled.
func (b SchemaBounds) checkGrammarSchema(schema map[string]any) error {
	if err := b.Check(schema); err != nil {
		return err
	}
	if hasPatternProperties(schema) {
		return fmt.Errorf("patternProperties is not supported: vLLM compiles it only with outlines, which has no regex or state limit")
	}
	return nil
}

// hasPatternProperties mirrors vLLM's has_guidance_unsupported_json_features: the key in any nested object
// sends the schema to outlines, whose regex grows ~3x per nested optional object and whose DFA has no state cap.
func hasPatternProperties(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		if _, ok := typed["patternProperties"]; ok {
			return true
		}
		for _, child := range typed {
			if hasPatternProperties(child) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if hasPatternProperties(child) {
				return true
			}
		}
	}
	return false
}

func (b SchemaBounds) walk(schema any, depth int, nodes *int) error {
	if depth > b.MaxDepth {
		return depthExceededError(b.MaxDepth)
	}
	object, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	*nodes++
	if *nodes > b.MaxNodes {
		return nodesExceededError(b.MaxNodes)
	}
	for _, forbidden := range forbiddenSchemaKeys {
		if _, exists := object[forbidden]; exists {
			return fmt.Errorf("schema reference keyword is forbidden: %q is not allowed", forbidden)
		}
	}
	if enum, ok := object["enum"].([]any); ok && len(enum) > b.MaxEnum {
		return fmt.Errorf("enum size exceeded: limit %d", b.MaxEnum)
	}
	if err := validateSchemaType(object); err != nil {
		return err
	}
	if err := b.validateSchemaPattern(object); err != nil {
		return err
	}
	if err := b.validatePatternPropertyKeys(object); err != nil {
		return err
	}
	if err := validatePropertyNames(object); err != nil {
		return err
	}
	if err := validateSchemaNumbers(object); err != nil {
		return err
	}
	if err := validateSchemaCounts(object); err != nil {
		return err
	}
	for _, branchKey := range branchSchemaKeys {
		if arms, ok := object[branchKey].([]any); ok && len(arms) > b.MaxBranch {
			return fmt.Errorf("schema branch arms exceeded: %s limit %d", branchKey, b.MaxBranch)
		}
	}
	for key, value := range object {
		if _, isData := schemaDataKeys[key]; isData {
			continue
		}
		switch typed := value.(type) {
		case map[string]any:
			if _, isChildMap := schemaChildMapKeys[key]; isChildMap {
				for _, child := range typed {
					if err := b.walk(child, depth+1, nodes); err != nil {
						return err
					}
				}
			} else if err := b.walk(typed, depth+1, nodes); err != nil {
				return err
			}
		case []any:
			for _, child := range typed {
				if err := b.walk(child, depth+1, nodes); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// validateSchemaType rejects a `type` that is not a JSON-Schema primitive; absent is fine (CVE-2025-48944).
func validateSchemaType(object map[string]any) error {
	raw, present := object["type"]
	if !present {
		return nil
	}
	switch typed := raw.(type) {
	case string:
		if _, ok := validSchemaTypes[typed]; !ok {
			return fmt.Errorf("schema type is not a valid JSON-Schema primitive: %q", typed)
		}
	case []any:
		for _, entry := range typed {
			name, ok := entry.(string)
			if !ok {
				return fmt.Errorf("schema type is not a valid JSON-Schema primitive: array elements must be strings")
			}
			if _, ok := validSchemaTypes[name]; !ok {
				return fmt.Errorf("schema type is not a valid JSON-Schema primitive: %q", name)
			}
		}
	default:
		return fmt.Errorf("schema type is not a valid JSON-Schema primitive: must be a string or array of strings")
	}
	return nil
}

// validateSchemaPattern rejects an over-long or uncompilable `pattern` (CVE-2025-48944); MaxPatternLen <= 0 disables it.
func (b SchemaBounds) validateSchemaPattern(object map[string]any) error {
	if b.MaxPatternLen <= 0 {
		return nil
	}
	raw, present := object["pattern"]
	if !present {
		return nil
	}
	pattern, ok := raw.(string)
	if !ok {
		return fmt.Errorf("schema pattern is not a valid regular expression: must be a string")
	}
	if len(pattern) > b.MaxPatternLen {
		return fmt.Errorf("schema pattern is not a valid regular expression: length %d exceeds limit %d", len(pattern), b.MaxPatternLen)
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return fmt.Errorf("schema pattern is not a valid regular expression: %w", err)
	}
	if problem := xgrammarRegexProblem(pattern); problem != "" {
		return fmt.Errorf("schema pattern is not supported by xgrammar: %s", problem)
	}
	return nil
}

// validatePatternPropertyKeys caps patternProperties keys and refuses the xgrammar-incompatible ones.
func (b SchemaBounds) validatePatternPropertyKeys(object map[string]any) error {
	keys, _ := object["patternProperties"].(map[string]any)
	for key := range keys {
		if b.MaxPatternLen > 0 && len(key) > b.MaxPatternLen {
			return fmt.Errorf("patternProperties key is not a valid regular expression: length %d exceeds limit %d", len(key), b.MaxPatternLen)
		}
		if problem := xgrammarRegexProblem(key); problem != "" {
			return fmt.Errorf("patternProperties key is not supported by xgrammar: %s", problem)
		}
	}
	return nil
}

// validatePropertyNames refuses property names xgrammar 0.1.x writes into its grammar unescaped.
func validatePropertyNames(object map[string]any) error {
	names := []string{}
	if properties, ok := object["properties"].(map[string]any); ok {
		for name := range properties {
			names = append(names, name)
		}
	}
	if required, ok := object["required"].([]any); ok {
		for _, name := range required {
			if text, ok := name.(string); ok {
				names = append(names, text)
			}
		}
	}
	for _, name := range names {
		if strings.ContainsAny(name, "\x00\n\r\"") {
			return fmt.Errorf("schema property name is not supported by xgrammar: %q", name)
		}
	}
	return nil
}

// validateSchemaNumbers rejects numeric bounds xgrammar fails to compile: a fractional bound on
// an integer, an integer bound outside int64, a boolean exclusiveMinimum/exclusiveMaximum, and a
// multipleOf that is not positive.
func validateSchemaNumbers(object map[string]any) error {
	integer := schemaHasType(object, "integer")
	for _, key := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
		raw, present := object[key]
		if !present {
			continue
		}
		value, ok := schemaNumber(raw)
		if !ok {
			return fmt.Errorf("schema %s must be a number", key)
		}
		if integer && value != math.Trunc(value) {
			return fmt.Errorf("schema %s must be a whole number on an integer type", key)
		}
		if integer && key != "multipleOf" && !withinInt64(raw, value) {
			return fmt.Errorf("schema %s must fit in a 64-bit integer on an integer type", key)
		}
		if key == "multipleOf" && value <= 0 {
			return fmt.Errorf("schema multipleOf must be greater than 0")
		}
	}
	return nil
}

// maxSchemaItems caps minItems/maxItems: llguidance < 1.9 expands each bound into the grammar
// (100 B to 1 KB per item) when vLLM falls back to guidance. maxSchemaCount is xgrammar's int32 limit.
const (
	maxSchemaItems = 16384
	maxSchemaCount = math.MaxInt32
)

// validateSchemaCounts bounds the item, length and property counts of a schema node.
func validateSchemaCounts(object map[string]any) error {
	for _, key := range []string{"minItems", "maxItems", "minLength", "maxLength", "minProperties", "maxProperties"} {
		raw, present := object[key]
		if !present {
			continue
		}
		value, ok := schemaNumber(raw)
		if !ok || value < 0 || value != math.Trunc(value) {
			return fmt.Errorf("schema %s must be a non-negative integer", key)
		}
		limit := float64(maxSchemaCount)
		if key == "minItems" || key == "maxItems" {
			limit = maxSchemaItems
		}
		if value > limit {
			return fmt.Errorf("schema %s exceeded: limit %.0f", key, limit)
		}
	}
	return validateClosedObjectMinProperties(object)
}

// validateClosedObjectMinProperties: xgrammar compiles an object without additionalProperties,
// unevaluatedProperties or patternProperties as closed and refuses a minProperties above its keys.
func validateClosedObjectMinProperties(object map[string]any) error {
	raw, present := object["minProperties"]
	if !present || !schemaHasType(object, "object") {
		return nil
	}
	for _, key := range []string{"additionalProperties", "unevaluatedProperties"} {
		if extra, ok := object[key]; ok && extra != false {
			return nil
		}
	}
	if patterns, _ := object["patternProperties"].(map[string]any); len(patterns) > 0 {
		return nil
	}
	properties, _ := object["properties"].(map[string]any)
	if value, _ := schemaNumber(raw); value > float64(len(properties)) {
		return fmt.Errorf("schema minProperties exceeds the listed properties of a closed object")
	}
	return nil
}

// schemaHasType reports whether the node's type is name or a list containing it.
func schemaHasType(object map[string]any, name string) bool {
	switch typed := object["type"].(type) {
	case string:
		return typed == name
	case []any:
		for _, entry := range typed {
			if entry == name {
				return true
			}
		}
	}
	return false
}

// ObjectBounds bounds an arbitrary nested JSON object, with no JSON-Schema semantics.
type ObjectBounds struct {
	MaxDepth     int
	MaxNodes     int
	MaxSizeBytes int
}

func (b ObjectBounds) Check(obj map[string]any) error {
	var nodes int
	if err := b.walk(obj, 1, &nodes); err != nil {
		return err
	}
	return checkSize(obj, b.MaxSizeBytes)
}

func (b ObjectBounds) walk(value any, depth int, nodes *int) error {
	if depth > b.MaxDepth {
		return depthExceededError(b.MaxDepth)
	}
	switch typed := value.(type) {
	case map[string]any:
		*nodes++
		if *nodes > b.MaxNodes {
			return nodesExceededError(b.MaxNodes)
		}
		for _, child := range typed {
			if err := b.walk(child, depth+1, nodes); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range typed {
			if err := b.walk(child, depth+1, nodes); err != nil {
				return err
			}
		}
	}
	return nil
}

// depthExceededError and nodesExceededError: shared so both walkers render identical rejections.
func depthExceededError(maxDepth int) error {
	return fmt.Errorf("nesting depth exceeded: limit %d", maxDepth)
}

func nodesExceededError(maxNodes int) error {
	return fmt.Errorf("node count exceeded: limit %d", maxNodes)
}

// checkSize rejects when v's marshaled size exceeds maxSizeBytes; maxSizeBytes <= 0 disables it.
func checkSize(v any, maxSizeBytes int) error {
	if maxSizeBytes <= 0 {
		return nil
	}
	size, err := jsonMarshaledSize(v)
	if err != nil {
		return fmt.Errorf("cannot be serialized: %w", err)
	}
	if size > maxSizeBytes {
		return fmt.Errorf("serialized size exceeded: limit %d bytes", maxSizeBytes)
	}
	return nil
}

type countingWriter struct{ n int }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += len(p)
	return len(p), nil
}

// jsonMarshaledSize returns len(json.Marshal(v)) without allocating it; Encode trails a newline, so subtract one.
func jsonMarshaledSize(v any) (int, error) {
	var counter countingWriter
	if err := json.NewEncoder(&counter).Encode(v); err != nil {
		return 0, err
	}
	return counter.n - 1, nil
}

// withinInt64 mirrors xgrammar's integer bound check: an integer literal must fit int64 exactly,
// any other number is compared as a double, where 2^63 is already out of range.
func withinInt64(raw any, value float64) bool {
	if number, ok := raw.(json.Number); ok && !strings.ContainsAny(string(number), ".eE") {
		_, err := strconv.ParseInt(string(number), 10, 64)
		return err == nil
	}
	return value >= -9223372036854775808.0 && value < 9223372036854775808.0
}

// schemaNumber reads a JSON number decoded either as float64 or, under UseNumber, as json.Number.
func schemaNumber(raw any) (float64, bool) {
	switch typed := raw.(type) {
	case float64:
		return typed, true
	case json.Number:
		value, err := typed.Float64()
		return value, err == nil
	}
	return 0, false
}
