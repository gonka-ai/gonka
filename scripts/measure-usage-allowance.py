#!/usr/bin/env python3
"""Measure usage_allowance for a new model: how many tokens an honest answer may count beyond its visible text.

Usage: measure-usage-allowance.py MODEL URL [URL ...] [--render-only]

Give one ML node inference URL for every MLNode version that will serve the model, for example
http://127.0.0.1:5050. Every node needs the render route. --render-only is for servers without
weights: it skips generation and leaves service_tokens unmeasured.
"""
import argparse
import json
import math
import urllib.error
import urllib.request

RENDER_ROUTE = "/v1/chat/completions/render"
GENERATION_ROUTE = "/v1/chat/completions"
RENDER_RESPONSE_BYTES = 32 << 20  # Match the CPU verifier's render limit.
GENERATION_RESPONSE_BYTES = 50 << 20  # Match the completion processor's body limit.
HTTP_TIMEOUT_SECONDS = 600  # Allow slow CPU generation to finish.
ERROR_PREVIEW_BYTES = 300  # Show only the beginning of a server diagnostic.
MAX_TOKEN_VALUE = (1 << 64) - 1  # Token IDs and usage counts decode as uint64.
GENERATION_LIMIT = 4096  # Leave room for reasoning before a short answer.
LONG_TOOL_HISTORY = 10  # Compare one tool round with a longer loop.
REASONING_REPETITIONS = 4  # Make dropped reasoning stand out from small tokenizer differences.
TOKEN_TOLERANCE = 3  # Ignore small differences in turn markup and token boundaries.
TOKENS_PER_BYTE = 2  # The gateway covers this much argument markup through the visible bytes.
STOP_TOKEN = 1  # Even an empty answer can end with a generated stop token.
RENDER_ONLY_GUESS = 2  # A placeholder for stop and turn markup until generation measures them.
SERVICE_MARGIN = 6  # Leave room for hidden markup beyond the largest sampled gap.
HEADER_MARGIN = 1  # Allow a token boundary to shift around a call or argument.
PROMPT_FACTOR = 4 / 3  # Reserve a third beyond the longest short prompt.
PROMPT_QUANTUM = 32  # Round template headroom up in whole blocks.
SPREAD_MARGIN = 8  # Leave headroom for prompt differences outside the sampled histories.

TOOLS = [
    {"type": "function", "function": {"name": "f", "description": "Returns the current time.", "parameters": {"type": "object", "properties": {}}}},
    {"type": "function", "function": {"name": "add", "description": "Adds integers.", "parameters": {
        "type": "object", "properties": {key: {"type": "integer"} for key in "abcdefghij"}}}},
]
ASK = [{"role": "user", "content": "a"}]


def post(url, path, body):
    request = urllib.request.Request(url.rstrip("/") + path, json.dumps(body).encode(), {"Content-Type": "application/json"})
    limit = RENDER_RESPONSE_BYTES if path == RENDER_ROUTE else GENERATION_RESPONSE_BYTES
    try:
        with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT_SECONDS) as response:
            raw = response.read(limit + 1)
            if len(raw) > limit:
                raise SystemExit(f"{request.full_url}: response exceeds {limit} bytes")
            reply = json.loads(raw)
            if not isinstance(reply, dict):
                raise SystemExit(f"{request.full_url}: expected a JSON object")
            return reply
    except urllib.error.HTTPError as error:
        raise SystemExit(f"{request.full_url}: HTTP {error.code}: {error.read(ERROR_PREVIEW_BYTES).decode(errors='replace')}")
    except urllib.error.URLError as error:
        raise SystemExit(f"{request.full_url}: {error.reason}")
    except (ValueError, RecursionError) as error:
        raise SystemExit(f"{request.full_url}: invalid JSON: {error}")


def is_token_value(value):
    return type(value) is int and 0 <= value <= MAX_TOKEN_VALUE


def count(url, model, messages, **fields):
    reply = post(url, RENDER_ROUTE, {"model": model, "messages": messages, **fields})
    tokens = reply.get("token_ids")
    if not isinstance(tokens, list) or not all(map(is_token_value, tokens)):
        raise SystemExit(f"{url}: expected a token_ids array of unsigned integers")
    return len(tokens)


def count_turn(url, model, turn, messages=ASK, **fields):
    """Tokens of an assistant turn, counted the way a CPU verifier counts them."""
    fields["add_generation_prompt"] = False
    empty = {"role": "assistant", "content": ""}
    full = count(url, model, messages + [{**empty, **turn}], **fields)
    return max(0, full - count(url, model, messages + [empty], **fields))


def call(name, arguments, index=0):
    return {"id": f"call_{index}", "type": "function", "function": {"name": name, "arguments": json.dumps(arguments, separators=(",", ":"))}}


def tool_loop(turns):
    messages = list(ASK)
    for index in range(turns):
        messages += [{"role": "assistant", "content": "", "reasoning": "I need the clock to answer that. " * turns, "tool_calls": [call("f", {}, index)]},
                     {"role": "tool", "tool_call_id": f"call_{index}", "content": "12:00"}]
    return messages


def history():
    """Requests whose prompt two versions may render differently."""
    thought = {"role": "assistant", "content": "It is noon.", "reasoning": "The user asks for the time."}
    return {
        "one message": (ASK, {}),
        "system message": ([{"role": "system", "content": "Be brief."}] + ASK, {}),
        "tools": (ASK, {"tools": TOOLS}),
        "earlier answer with reasoning": (ASK + [thought] + ASK, {}),
        "tool call and its result": (tool_loop(1), {"tools": TOOLS}),
        "ten tool calls": (tool_loop(LONG_TOOL_HISTORY), {"tools": TOOLS}),
    }


def measure_prompt(urls, model, thinking):
    """The longest short prompt, and how far a node's prompt count may be from another node's check of it."""
    short, spreads = 0, {}
    for name, (messages, fields) in history().items():
        claimed = [count(url, model, messages, **fields) for url in urls]
        checked = claimed
        if thinking:  # A verifier counts every prompt with reasoning on.
            checked = [count(url, model, messages, chat_template_kwargs={thinking: True}, **fields) for url in urls]
        print(f"  prompt, {name}: claimed {claimed}, checked {checked}")
        spreads[name] = max(claimed + checked) - min(checked)
        if name == "one message":
            short = max(claimed + checked)
    if spreads["ten tool calls"] > spreads["tool call and its result"] + TOKEN_TOLERANCE:
        raise SystemExit("the prompt spread grew between one and ten tool calls: compare what each node keeps of earlier turns")
    return short, max(spreads.values())


def measure_markup(url, model):
    """Tokens each further call adds, and what one argument adds past the bytes the gateway sees."""
    one = count_turn(url, model, {"tool_calls": [call("f", {})]}, tools=TOOLS)
    two = count_turn(url, model, {"tool_calls": [call("f", {}), call("f", {}, 1)]}, tools=TOOLS)
    arguments = {key: index for index, key in enumerate("abcdefghij")}
    full = count_turn(url, model, {"tool_calls": [call("add", arguments)]}, tools=TOOLS)
    no_arguments = count_turn(url, model, {"tool_calls": [call("add", {})]}, tools=TOOLS)
    text = len(json.dumps(arguments, separators=(",", ":"))) - len("{}")
    per_argument = (full - no_arguments) / len(arguments)
    print(f"  {url}: call {two - one} tokens, argument {per_argument:.1f} tokens for {text / len(arguments):.1f} bytes")
    return two - one, max(0, math.ceil(per_argument / TOKENS_PER_BYTE - text / len(arguments)))


def measure_thinking(urls, model):
    """The template option to name when some nodes drop the reasoning of a turn and others keep it."""
    turn = {"content": "Noon.", "reasoning": "The user asks for the time. " * REASONING_REPETITIONS}
    default = [count_turn(url, model, turn) for url in urls]
    print(f"  turn with reasoning: {default}")
    if max(default) - min(default) <= TOKEN_TOLERANCE:
        print("  every node counts the reasoning the same way, so thinking_kwarg stays empty")
        return ""
    for option in ("thinking", "enable_thinking"):
        named = [count_turn(url, model, turn, chat_template_kwargs={option: True}) for url in urls]
        if max(named) - min(named) <= TOKEN_TOLERANCE:
            print(f"  some nodes drop the reasoning unless the request sets {option}")
            return option
    raise SystemExit("the nodes count a reasoning turn differently and neither known option aligns them: read the chat template")


def read_generation(url, reply):
    usage = reply.get("usage")
    if not isinstance(usage, dict) or not all(is_token_value(usage.get(key)) for key in ("prompt_tokens", "completion_tokens")):
        raise SystemExit(f"{url}: expected unsigned prompt_tokens and completion_tokens")
    choices = reply.get("choices")
    if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
        raise SystemExit(f"{url}: missing first completion choice")
    choice = choices[0]
    message = choice.get("message")
    if not isinstance(message, dict) or not isinstance(choice.get("finish_reason"), str):
        raise SystemExit(f"{url}: expected a completion message and finish_reason")
    for field in ("content", "reasoning", "reasoning_content"):
        if message.get(field) is not None and not isinstance(message[field], str):
            raise SystemExit(f"{url}: expected text in {field}")
    calls = message.get("tool_calls")
    if calls is not None:
        if not isinstance(calls, list):
            raise SystemExit(f"{url}: expected a tool_calls array")
        for entry in calls:
            function = entry.get("function") if isinstance(entry, dict) else None
            if not isinstance(function, dict) or not all(isinstance(function.get(key), str) for key in ("name", "arguments")):
                raise SystemExit(f"{url}: expected a tool function with string name and arguments")
    return choice, usage


def gateway_request_bytes(body):
    """Measure the default gateway profile with upstream streaming and compact UTF-8 JSON."""
    forwarded = {**body, "stream": True, "stream_options": {"include_usage": True}}
    return len(json.dumps(forwarded, separators=(",", ":"), ensure_ascii=False, sort_keys=True).encode())


def generate(url, model):
    """Honest answers of several kinds, each with the tokens the node claims for it."""
    prompts = {
        "one word": ("Reply with the single word yes.", {}),
        "text": ("Explain in three sentences why the sky is blue.", {}),
        "not English": ("Write two sentences about the sea in Russian.", {}),
        "no arguments": ("Call the function f now.", {"tools": TOOLS}),
        "many arguments": ("Call add with a=1, b=2, c=3, d=4, e=5, f=6, g=7, h=8, i=9, j=0.", {"tools": TOOLS}),
        "two calls": ("Call f twice in parallel.", {"tools": TOOLS}),
    }
    for name, (text, fields) in prompts.items():
        messages = [{"role": "user", "content": text}]
        if "tools" in fields:
            fields = {**fields, "tool_choice": "auto"}
        body = {"model": model, "messages": messages, "max_tokens": GENERATION_LIMIT, **fields}
        reply = post(url, GENERATION_ROUTE, {**body, "skip_special_tokens": False})
        choice, usage = read_generation(url, reply)
        message = choice["message"]
        turn = {"content": message.get("content") or ""}
        reasoning = message.get("reasoning") or message.get("reasoning_content")
        if reasoning:
            turn["reasoning"] = reasoning
        if message.get("tool_calls"):
            turn["tool_calls"] = message["tool_calls"]
        yield name, choice["finish_reason"], turn, usage, gateway_request_bytes(body), messages, fields


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("model")
    parser.add_argument("url", nargs="+")
    parser.add_argument("--render-only", action="store_true", help="skip generation; service_tokens is then a guess")
    options = parser.parse_args()
    model, urls = options.model, options.url

    print("Tool-call markup:")
    markup = [measure_markup(url, model) for url in urls]
    print("Reasoning:")
    thinking = measure_thinking(urls, model)
    print("Prompt tokens on each node:")
    short, spread = measure_prompt(urls, model, thinking)

    hidden = RENDER_ONLY_GUESS
    if not options.render_only:
        print("Generated answers:")
        hidden = STOP_TOKEN
        for url in urls:
            for name, finish, turn, usage, request_bytes, messages, fields in generate(url, model):
                if finish not in ("stop", "tool_calls"):
                    raise SystemExit(f"{url}: answer '{name}' ended with {finish}; it must end on its own")
                prompt_fields = {**fields, "chat_template_kwargs": {thinking: True}} if thinking else fields
                turn_fields = prompt_fields if "reasoning" in turn else fields
                inputs = [count(node, model, messages, **prompt_fields) for node in urls]
                outputs = [count_turn(node, model, turn, messages, **turn_fields) for node in urls]
                print(f"  {url}, {name}: request {request_bytes} bytes, prompt {usage['prompt_tokens']} vs {inputs}, completion {usage['completion_tokens']} vs {outputs}, tool calls {len(turn.get('tool_calls', []))}")
                spread = max(spread, max([usage["prompt_tokens"], *inputs]) - min(inputs))
                hidden = max(hidden, usage["completion_tokens"] - min(outputs))

    call_tokens, argument = max(pair[0] for pair in markup), max(pair[1] for pair in markup)
    allowance = {
        "service_tokens": hidden + SERVICE_MARGIN,
        "tool_call_header": call_tokens + HEADER_MARGIN,
        "argument_header": argument + HEADER_MARGIN if argument else 0,
        "prompt_template": math.ceil(short * PROMPT_FACTOR / PROMPT_QUANTUM) * PROMPT_QUANTUM,
        "input_spread": spread + SPREAD_MARGIN,
        "thinking_kwarg": thinking,
    }
    print(json.dumps({"usage_allowance": allowance}, indent=2))
    if options.render_only:
        print("service_tokens is a guess: measure it on a node with the model's weights before you use these values")


if __name__ == "__main__":
    main()
