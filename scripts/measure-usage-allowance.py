#!/usr/bin/env python3
"""Measure usage_allowance for a new model: how many tokens an honest answer may count beyond its visible text.

Usage: measure-usage-allowance.py MODEL URL [URL ...] [--render-only]

Give one ML node inference URL for every MLNode version that will serve the model, for example
http://127.0.0.1:5050. Every node needs the render route. --render-only is for servers without
weights: it skips the checks that generate text and leaves service_tokens unmeasured.
"""
import argparse
import json
import math
import urllib.error
import urllib.request

TOOLS = [
    {"type": "function", "function": {"name": "f", "description": "Returns the current time.", "parameters": {"type": "object", "properties": {}}}},
    {"type": "function", "function": {"name": "add", "description": "Adds integers.", "parameters": {
        "type": "object", "properties": {key: {"type": "integer"} for key in "abcdefghij"}}}},
]
ASK = [{"role": "user", "content": "a"}]


def post(url, path, body):
    request = urllib.request.Request(url.rstrip("/") + path, json.dumps(body).encode(), {"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(request, timeout=600) as response:
            return json.load(response)
    except urllib.error.HTTPError as error:
        raise SystemExit(f"{request.full_url}: HTTP {error.code}: {error.read(300).decode(errors='replace')}")
    except urllib.error.URLError as error:
        raise SystemExit(f"{request.full_url}: {error.reason}")


def count(url, model, messages, **fields):
    return len(post(url, "/v1/chat/completions/render", {"model": model, "messages": messages, **fields})["token_ids"])


def count_turn(url, model, turn, messages=ASK, **fields):
    """Tokens of an assistant turn, counted the way a CPU verifier counts them."""
    fields["add_generation_prompt"] = False
    empty = {"role": "assistant", "content": ""}
    full = count(url, model, messages + [{**empty, **turn}], **fields)
    return full - count(url, model, messages + [empty], **fields)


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
        "ten tool calls": (tool_loop(10), {"tools": TOOLS}),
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
    if spreads["ten tool calls"] > spreads["tool call and its result"] + 3:
        raise SystemExit("the nodes differ more on a longer conversation, so no fixed input_spread covers it: compare what each keeps of earlier turns")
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
    # The gateway allows two tokens per byte, so only the rest of an argument needs an allowance.
    return two - one, max(0, math.ceil(per_argument / 2 - text / len(arguments)))


def measure_thinking(urls, model):
    """The template option to name when some nodes drop the reasoning of a turn and others keep it."""
    turn = {"content": "Noon.", "reasoning": "The user asks for the time. " * 4}
    default = [count_turn(url, model, turn) for url in urls]
    print(f"  turn with reasoning: {default}")
    if max(default) - min(default) <= 3:
        print("  every node counts the reasoning the same way, so thinking_kwarg stays empty")
        return ""
    for option in ("thinking", "enable_thinking"):
        named = [count_turn(url, model, turn, chat_template_kwargs={option: True}) for url in urls]
        if max(named) - min(named) <= 3:
            print(f"  some nodes drop the reasoning unless the request sets {option}")
            return option
    raise SystemExit("the nodes count a reasoning turn differently and neither known option aligns them: read the chat template")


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
        body = {"model": model, "messages": messages, "max_tokens": 4096, "skip_special_tokens": False, "include_reasoning": True, **fields}
        reply = post(url, "/v1/chat/completions", body)
        choice = reply["choices"][0]
        message = choice["message"]
        turn = {"content": message.get("content") or ""}
        reasoning = message.get("reasoning") or message.get("reasoning_content")
        if reasoning:
            turn["reasoning"] = reasoning
        if message.get("tool_calls"):
            turn["tool_calls"] = message["tool_calls"]
        yield name, choice["finish_reason"], turn, reply["usage"], json.dumps(body), messages, fields


def visible(turn):
    functions = [entry["function"] for entry in turn.get("tool_calls", [])]
    text = turn["content"] + turn.get("reasoning", "") + "".join(f["name"] + f["arguments"] for f in functions)
    return len(text.encode()), len(functions), sum(len(json.loads(f["arguments"])) for f in functions)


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

    hidden, answers = 2, []
    if not options.render_only:
        print("Generated answers:")
        hidden = 1
        for url in urls:
            for name, finish, turn, usage, body, messages, fields in generate(url, model):
                if finish not in ("stop", "tool_calls"):
                    raise SystemExit(f"{url}: answer '{name}' ended with {finish}; it must end on its own")
                if thinking and "reasoning" in turn:
                    fields = {**fields, "chat_template_kwargs": {thinking: True}}
                rendered = count_turn(url, model, turn, messages, **fields)
                print(f"  {url}, {name}: claimed {usage['completion_tokens']}, counted {rendered}, tool calls {len(turn.get('tool_calls', []))}")
                hidden = max(hidden, usage["completion_tokens"] - rendered)
                answers.append((url, name, usage, rendered, visible(turn), len(body.encode())))

    call_tokens, argument = max(m[0] for m in markup), max(m[1] for m in markup)
    allowance = {
        "service_tokens": hidden + 6,
        "tool_call_header": call_tokens + 1,
        "argument_header": argument + 1 if argument else 0,
        "prompt_template": math.ceil(short * 4 / 3 / 32) * 32,
        "input_spread": spread + 8,
        "thinking_kwarg": thinking,
    }
    for url, name, usage, rendered, (size, calls, arguments), request in answers:
        service, header = allowance["service_tokens"], allowance["tool_call_header"]
        bounds = {
            "gateway output": (usage["completion_tokens"], 2 * (size + service + calls * header + arguments * allowance["argument_header"])),
            "verifier output": (usage["completion_tokens"], 2 * rendered + service + calls * header),
            "gateway input": (usage["prompt_tokens"], 2 * (request + allowance["prompt_template"])),
        }
        for bound, (claimed, limit) in bounds.items():
            if claimed > limit:
                raise SystemExit(f"{url}, {name}: an honest answer claims {claimed} tokens, above the {bound} limit of {limit}")
    print(json.dumps({"usage_allowance": allowance}, indent=2))
    if options.render_only:
        print("service_tokens is a guess: measure it on a node with the model's weights before you use these values")


if __name__ == "__main__":
    main()
