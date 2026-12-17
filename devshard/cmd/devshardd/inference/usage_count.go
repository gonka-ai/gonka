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

// summarizeUsageAnswer uses the choices already decoded by the validation payload reader.
// Delta fields contribute only to streamed answers, and message fields only to JSON answers.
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

			var content string
			var reasoning, reasoningContent, calls json.RawMessage
			switch {
			case streamed && choice.Delta != nil:
				delta := choice.Delta
				if delta.Content != nil {
					content = *delta.Content
				}
				reasoning, reasoningContent, calls = delta.Reasoning, delta.ReasoningContent, delta.ToolCalls
			case !streamed && choice.Message != nil:
				message := choice.Message
				content = message.Content
				reasoning, reasoningContent, calls = message.Reasoning, message.ReasoningContent, message.ToolCalls
			}
			textBytes, err := parts.add(&answer, content, reasoning, reasoningContent, calls)
			if err != nil && reconstructionErr == nil {
				reconstructionErr = err
			}
			if choice.Logprobs.Content != nil && textBytes > 0 {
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

func (p *usageAnswerParts) add(answer *usageAnswer, content string, reasoning, reasoningContent, calls json.RawMessage) (int, error) {
	p.content.WriteString(content)
	var thought string
	if len(reasoning) != 0 {
		if err := json.Unmarshal(reasoning, &thought); err != nil {
			return 0, fmt.Errorf("decode answer reasoning: %w", err)
		}
	}
	if thought == "" && len(reasoningContent) != 0 {
		if err := json.Unmarshal(reasoningContent, &thought); err != nil {
			return 0, fmt.Errorf("decode answer reasoning content: %w", err)
		}
	}
	p.reasoning.WriteString(thought)
	textBytes := len(content) + len(thought)
	if len(calls) == 0 {
		return textBytes, nil
	}

	var fragments []struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(calls, &fragments); err != nil {
		return 0, fmt.Errorf("decode answer tool calls: %w", err)
	}
	for i, fragment := range fragments {
		index := i
		if fragment.Index != nil {
			index = *fragment.Index
		}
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
		call.arguments.WriteString(fragment.Function.Arguments)
		textBytes += len(fragment.Function.Name) + len(fragment.Function.Arguments)
	}
	return textBytes, nil
}

func (a usageAnswer) excludedPositions() uint64 {
	// A length cut can leave up to three bytes of an unfinished UTF-8 character.
	if a.finish == "length" {
		return min(a.trailingEmpty, 3)
	}
	return 0
}

func (a usageAnswer) brokenEarlierCall() bool {
	for i := 0; i+1 < len(a.calls); i++ {
		if !wholeUsageArguments(a.calls[i].arguments.String()) {
			return true
		}
	}
	return false
}

func wholeUsageArguments(arguments string) bool {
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

func (p usageRenderPlan) outputLimit(rendered uint64) uint64 {
	return p.minTokens + 2*rendered + p.allowance.ServiceTokens + p.stopBytes + p.toolCalls*p.allowance.ToolCallHeader + p.heldName
}

func (p usageRenderPlan) inputLimit(rendered uint64) uint64 {
	return rendered + p.allowance.InputSpread
}

func prepareUsageRender(prompt []byte, answer usageAnswer, allowance types.UsageAllowance) (usageRenderPlan, error) {
	var body map[string]any
	if json.Unmarshal(prepareExecutionPrompt(prompt), &body) != nil || body == nil {
		return usageRenderPlan{}, nil
	}
	if !allowance.Known() {
		return usageRenderPlan{}, nil
	}
	plan := usageRenderPlan{allowance: allowance, toolCalls: uint64(len(answer.calls))}
	constrained := completionapi.GrammarConstrained(body)
	tools, _ := body["tools"].([]any)
	if len(answer.calls) == 0 && len(tools) > 0 {
		// A parser serves nothing of a call until its name is complete, so a cut there hides the markup and the name.
		plan.toolCalls, plan.heldName = 1, longestToolName(tools)
	}
	repairAt := 0
	if len(answer.calls) > 0 {
		last := answer.calls[len(answer.calls)-1]
		arguments := last.arguments.String()
		if !wholeUsageArguments(arguments) {
			name, keyEnd, found := openUsageArgument(arguments)
			if found && isUsageStringArgument(tools, last.name.String(), name) {
				repairAt = keyEnd
			} else {
				// A grammar leaves the output uncounted with or without the cut.
				plan.cutToolArgument = !constrained
			}
		}
	}
	if answer.reasoning != "" && allowance.ThinkingKwarg != "" {
		nameUsageThinking(body, allowance.ThinkingKwarg)
	}
	if minTokens := completionapi.MinTokensOf(body); minTokens > 0 {
		plan.minTokens = uint64(minTokens)
	}
	plan.stopBytes = completionapi.LongestStopBytes(body)

	for _, field := range []string{"stream", "stream_options", "max_tokens", "max_completion_tokens", "min_tokens", "logprobs_mode"} {
		delete(body, field)
	}
	messages, _ := body["messages"].([]any)
	if completionapi.PromptIsText(body) {
		promptBody := body
		if allowance.ThinkingKwarg != "" {
			// The history may hold reasoning that a build in chat mode drops, whether or not the answer has any.
			promptBody = maps.Clone(body)
			nameUsageThinking(promptBody, allowance.ThinkingKwarg)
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
	body["add_generation_prompt"] = false
	delete(body, "continue_final_message")
	withAssistant := append(append([]any(nil), messages...), map[string]any{"role": "assistant", "content": ""})
	body["messages"] = withAssistant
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

func nameUsageThinking(body map[string]any, name string) {
	kwargs, isObject := body["chat_template_kwargs"].(map[string]any)
	if body["chat_template_kwargs"] != nil && !isObject {
		return
	}
	if _, named := kwargs[name]; named {
		return
	}
	named := map[string]any{name: true}
	maps.Copy(named, kwargs)
	body["chat_template_kwargs"] = named
}

func usageObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

func (a usageAnswer) renderTurn(repairAt int) (map[string]any, error) {
	turn := map[string]any{"role": "assistant", "content": a.content}
	if a.reasoning != "" {
		turn["reasoning"] = a.reasoning
	}
	if len(a.calls) == 0 {
		return turn, nil
	}
	calls := make([]any, 0, len(a.calls))
	for i, call := range a.calls {
		id := call.id
		if id == "" {
			id = "call_" + strconv.Itoa(i)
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
			"id": id, "type": "function",
			"function": map[string]any{"name": call.name.String(), "arguments": arguments},
		})
	}
	turn["tool_calls"] = calls
	return turn, nil
}

// openUsageArgument finds the top-level key at the cut and where it ends.
func openUsageArgument(arguments string) (string, int, bool) {
	dec := json.NewDecoder(strings.NewReader(arguments))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return "", 0, false
	}
	for {
		token, err := dec.Token()
		if err != nil {
			return "", 0, false
		}
		name, isKey := token.(string)
		if !isKey {
			return "", 0, false
		}
		keyEnd := int(dec.InputOffset())
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return name, keyEnd, true
		}
	}
}

func longestToolName(tools []any) uint64 {
	longest := 0
	for _, tool := range tools {
		name, _ := usageObject(usageObject(tool)["function"])["name"].(string)
		longest = max(longest, len(name))
	}
	return uint64(longest)
}

func isUsageStringArgument(tools []any, functionName, argument string) bool {
	var argumentType any
	for _, tool := range tools {
		function := usageObject(usageObject(tool)["function"])
		if function["name"] != functionName {
			continue
		}
		parameters := usageObject(function["parameters"])
		properties := usageObject(parameters["properties"])
		argumentType = usageObject(properties[argument])["type"]
	}
	switch typed := argumentType.(type) {
	case string:
		return typed == "string"
	case []any:
		found := false
		for _, entry := range typed {
			switch entry {
			case "string":
				found = true
			case "null":
			default:
				return false
			}
		}
		return found
	}
	return false
}

// repairUsageStringArguments applies partial_json_parser's open-string completion:
// discard an unfinished escape and close the string and its enclosing object.
// Trailing whitespace inside the string is kept. Completed fields retain their
// original spelling and order; vLLM parses arguments before applying its template.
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
	// The partial parser drops incomplete escape tails in this order;
	// complete but invalid escapes are rejected by the JSON parser below.
	for _, escape := range []struct {
		prefix string
		width  int
	}{{`\u`, 5}, {`\U`, 9}, {`\x`, 3}} {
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
