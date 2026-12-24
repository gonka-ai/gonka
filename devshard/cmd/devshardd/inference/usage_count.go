package inference

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"unicode/utf8"

	"common/completionapi"
	"devshard/types"
)

const (
	maxIncompleteUTF8Bytes = utf8.UTFMax - 1
	outputTokenMultiplier  = 2
	withheldToolCalls      = 1
	shortUnicodeEscapeTail = 5
	longUnicodeEscapeTail  = 9
	hexEscapeTail          = 3
)

type usageAnswer struct {
	content       string
	reasoning     string
	calls         []*usageCall
	finish        string
	positions     uint64
	trailingEmpty uint64
}

type usageCall struct {
	id              string
	name, arguments strings.Builder
}

type usageAnswerParts struct {
	content, reasoning strings.Builder
	callByIndex        map[int]*usageCall
}

func summarizeUsageAnswer(body completionapi.CompletionResponse) (usageAnswer, error) {
	var answer usageAnswer
	var parts usageAnswerParts
	var reconstructionErr error
	addChoices := func(choices []completionapi.Choice, streamed bool) {
		for _, choice := range choices {
			if choice.Index != 0 {
				continue
			}
			positions := uint64(len(choice.Logprobs.Content))
			answer.positions += positions
			if choice.FinishReason != "" {
				answer.finish = choice.FinishReason
			}

			part, err := decodeUsageChoice(choice, streamed)
			textBytes := parts.add(&answer, part)
			if err != nil && reconstructionErr == nil {
				reconstructionErr = err
			}
			if textBytes > 0 {
				answer.trailingEmpty = 0
			} else {
				answer.trailingEmpty += positions
			}
		}
	}

	switch body := body.(type) {
	case *completionapi.JsonCompletionResponse:
		addChoices(body.Resp.Choices, false)
	case *completionapi.StreamedCompletionResponse:
		for _, chunk := range body.Resp.Data {
			addChoices(chunk.Choices, true)
		}
	}
	answer.content, answer.reasoning = parts.content.String(), parts.reasoning.String()
	return answer, reconstructionErr
}

func (p *usageAnswerParts) add(answer *usageAnswer, part usageAnswerPart) int {
	p.content.WriteString(part.content)
	p.reasoning.WriteString(part.reasoning)
	textBytes := len(part.content) + len(part.reasoning)
	for i, fragment := range part.calls {
		index := fragment.indexOrPosition(i)
		if p.callByIndex == nil {
			p.callByIndex = make(map[int]*usageCall)
		}
		call := p.callByIndex[index]
		if call == nil {
			call = &usageCall{}
			p.callByIndex[index] = call
			answer.calls = append(answer.calls, call)
		}
		if fragment.ID != "" {
			call.id = fragment.ID
		}
		call.name.WriteString(fragment.Function.Name)
		call.arguments.WriteString(string(fragment.Function.Arguments))
		textBytes += len(fragment.Function.Name) + len(fragment.Function.Arguments)
	}
	return textBytes
}

func (a usageAnswer) countExcludedPositions() uint64 {
	// A length cut can leave up to three bytes of an unfinished UTF-8 character.
	if a.finish == usageLengthFinish {
		return min(a.trailingEmpty, maxIncompleteUTF8Bytes)
	}
	return 0
}

func (a usageAnswer) hasIncompleteEarlierCall() bool {
	for i := 0; i+1 < len(a.calls); i++ {
		if !areUsageArgumentsComplete(a.calls[i].arguments.String()) {
			return true
		}
	}
	return false
}

func areUsageArgumentsComplete(arguments string) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(arguments), &object) == nil && object != nil
}

type usageRenderPlan struct {
	prompt, emptyTurn, fullTurn []byte
	cutToolArgument             bool
	allowance                   types.UsageAllowance
	minTokens, stopBytes        uint64
	toolCalls, heldName         uint64
}

func (p usageRenderPlan) calculateOutputLimit(rendered uint64) uint64 {
	return p.minTokens + outputTokenMultiplier*rendered + p.allowance.ServiceTokens + p.stopBytes + p.toolCalls*p.allowance.ToolCallHeader + p.heldName
}

func (p usageRenderPlan) calculateInputLimit(rendered uint64) uint64 {
	return rendered + p.allowance.InputSpread
}

func prepareUsageRender(prompt []byte, answer usageAnswer, allowance types.UsageAllowance) (usageRenderPlan, error) {
	// See devshard/docs/inference-lifecycle.md.
	var body map[string]any
	if json.Unmarshal(prompt, &body) != nil || body == nil {
		return usageRenderPlan{}, nil
	}
	if !allowance.Known() {
		return usageRenderPlan{}, nil
	}
	plan := usageRenderPlan{allowance: allowance, toolCalls: uint64(len(answer.calls))}
	constrained := completionapi.GrammarConstrained(body)
	tools, _ := body[usageToolsField].([]any)
	if len(answer.calls) == 0 && len(tools) > 0 {
		// A parser serves nothing of a call until its name is complete, so a cut there hides the markup and the name.
		plan.toolCalls, plan.heldName = withheldToolCalls, measureLongestToolName(tools)
	}
	repairAt := 0
	if len(answer.calls) > 0 {
		last := answer.calls[len(answer.calls)-1]
		arguments := last.arguments.String()
		if !areUsageArgumentsComplete(arguments) {
			name, keyEnd, found := findOpenUsageArgument(arguments)
			if found && isUsageStringArgument(tools, last.name.String(), name) {
				repairAt = keyEnd
			} else {
				// A grammar leaves the output uncounted with or without the cut.
				plan.cutToolArgument = !constrained
			}
		}
	}
	if answer.reasoning != "" && allowance.ThinkingKwarg != "" {
		setMissingThinkingOption(body, allowance.ThinkingKwarg)
	}
	if minTokens := completionapi.MinTokensOf(body); minTokens > 0 {
		plan.minTokens = uint64(minTokens)
	}
	plan.stopBytes = completionapi.LongestStopBytes(body)

	for _, field := range []string{usageStreamField, usageStreamOptionsField, usageMaxTokensField, usageMaxCompletionTokensField, usageMinTokensField, usageLogprobsModeField} {
		delete(body, field)
	}
	messages, _ := body[usageMessagesField].([]any)
	if completionapi.PromptIsText(body) {
		promptBody := body
		if allowance.ThinkingKwarg != "" {
			// The history may hold reasoning that a build in chat mode drops, whether or not the answer has any.
			promptBody = maps.Clone(body)
			setMissingThinkingOption(promptBody, allowance.ThinkingKwarg)
		}
		var err error
		plan.prompt, err = json.Marshal(promptBody)
		if err != nil {
			return plan, fmt.Errorf("encode render prompt: %w", err)
		}
	}
	if constrained || plan.cutToolArgument {
		return plan, nil
	}
	turn, err := answer.renderTurn(repairAt)
	if err != nil {
		plan.cutToolArgument = true
		return plan, nil
	}
	body[usageAddGenerationPromptField] = false
	delete(body, usageContinueFinalMessageField)
	withAssistant := append(append([]any(nil), messages...), map[string]any{usageRoleField: usageAssistantRole, usageContentField: ""})
	body[usageMessagesField] = withAssistant
	plan.emptyTurn, err = json.Marshal(body)
	if err != nil {
		return plan, fmt.Errorf("encode empty render turn: %w", err)
	}
	withAssistant[len(withAssistant)-1] = turn
	plan.fullTurn, err = json.Marshal(body)
	if err != nil {
		return plan, fmt.Errorf("encode served render turn: %w", err)
	}
	return plan, nil
}

func setMissingThinkingOption(body map[string]any, name string) {
	options, isObject := body[usageChatTemplateKwargsField].(map[string]any)
	if body[usageChatTemplateKwargsField] != nil && !isObject {
		return
	}
	if _, named := options[name]; named {
		return
	}
	named := map[string]any{name: true}
	maps.Copy(named, options)
	body[usageChatTemplateKwargsField] = named
}

func asUsageObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func (a usageAnswer) renderTurn(repairAt int) (map[string]any, error) {
	turn := map[string]any{usageRoleField: usageAssistantRole, usageContentField: a.content}
	if a.reasoning != "" {
		turn[usageReasoningField] = a.reasoning
	}
	if len(a.calls) == 0 {
		return turn, nil
	}
	calls := make([]any, 0, len(a.calls))
	for i, call := range a.calls {
		id := call.id
		if id == "" {
			id = usageCallIDPrefix + strconv.Itoa(i)
		}
		arguments := call.arguments.String()
		if repairAt > 0 && i == len(a.calls)-1 {
			var err error
			arguments, err = repairUsageStringArguments(arguments, repairAt)
			if err != nil {
				return nil, fmt.Errorf("repair tool arguments: %w", err)
			}
		}
		calls = append(calls, map[string]any{
			usageIDField: id, usageTypeField: usageFunctionField,
			usageFunctionField: map[string]any{usageNameField: call.name.String(), usageArgumentsField: arguments},
		})
	}
	turn[usageToolCallsField] = calls
	return turn, nil
}

func findOpenUsageArgument(arguments string) (string, int, bool) {
	decoder := json.NewDecoder(strings.NewReader(arguments))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return "", 0, false
	}
	for {
		token, err := decoder.Token()
		if err != nil {
			return "", 0, false
		}
		name, isKey := token.(string)
		if !isKey {
			return "", 0, false
		}
		keyEnd := int(decoder.InputOffset())
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return name, keyEnd, true
		}
	}
}

func measureLongestToolName(tools []any) uint64 {
	longest := 0
	for _, tool := range tools {
		name, _ := asUsageObject(asUsageObject(tool)[usageFunctionField])[usageNameField].(string)
		longest = max(longest, len(name))
	}
	return uint64(longest)
}

func isUsageStringArgument(tools []any, functionName, argument string) bool {
	var argumentType any
	for _, tool := range tools {
		function := asUsageObject(asUsageObject(tool)[usageFunctionField])
		if function[usageNameField] != functionName {
			continue
		}
		parameters := asUsageObject(function[usageParametersField])
		properties := asUsageObject(parameters[usagePropertiesField])
		argumentType = asUsageObject(properties[argument])[usageTypeField]
	}
	switch typed := argumentType.(type) {
	case string:
		return typed == usageStringType
	case []any:
		found := false
		for _, entry := range typed {
			switch entry {
			case usageStringType:
				found = true
			case usageNullType:
			default:
				return false
			}
		}
		return found
	}
	return false
}

func repairUsageStringArguments(arguments string, keyEnd int) (string, error) {
	// Only JSON whitespace and the colon may separate the key from the unfinished value.
	tail := strings.TrimLeft(arguments[keyEnd:], " \t\r\n")
	if !strings.HasPrefix(tail, ":") {
		return "", errors.New("argument has no colon")
	}
	tail = strings.TrimLeft(tail[1:], " \t\r\n")
	if !strings.HasPrefix(tail, `"`) {
		return "", errors.New("incomplete argument is not an open string")
	}
	start := len(arguments) - len(tail)
	end := len(arguments)
	for i := start + 1; i < len(arguments); i++ {
		switch arguments[i] {
		case '"':
			return "", errors.New("incomplete argument is not an open string")
		case '\\':
			if i+1 == len(arguments) {
				end = i
				break
			}
			i++
		}
	}
	// Drop unfinished escapes in parser order and let JSON validation reject complete invalid escapes.
	for _, escape := range []struct {
		prefix string
		width  int
	}{{`\u`, shortUnicodeEscapeTail}, {`\U`, longUnicodeEscapeTail}, {`\x`, hexEscapeTail}} {
		from := end
		for n := 0; n < escape.width && from > start; n++ {
			_, size := utf8.DecodeLastRuneInString(arguments[:from])
			from -= size
		}
		i := strings.LastIndex(arguments[from:end], escape.prefix)
		if i < 0 {
			continue
		}
		i += from
		slashes := 0
		for j := i - 1; j > start && arguments[j] == '\\'; j-- {
			slashes++
		}
		if slashes%2 == 0 {
			end = i
			break
		}
	}
	repaired := arguments[:end] + `"}`
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(repaired), &object) != nil || object == nil {
		return "", errors.New("completed string is not valid JSON")
	}
	return repaired, nil
}
