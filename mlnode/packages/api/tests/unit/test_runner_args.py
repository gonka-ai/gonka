import pytest

from api.inference.vllm.runner import VLLMRunner

FLAG = "--enable-prompt-tokens-details"


def test_prompt_tokens_details_enabled_by_default():
    # Test flow:
    # 1. Build a runner whose caller passes no prompt-tokens-details option.
    # 2. Check the flag was added exactly once.
    # 3. Check the caller's list was left untouched.
    caller_args = ["--max-model-len", "4096"]

    runner = VLLMRunner(model="dummy-model", additional_args=caller_args)

    assert runner.additional_args.count(FLAG) == 1
    assert caller_args == ["--max-model-len", "4096"]


@pytest.mark.parametrize(
    "caller_flag",
    [
        FLAG,
        "--no-enable-prompt-tokens-details",
        "--enable_prompt_tokens_details",
        "--no_enable_prompt_tokens_details",
    ],
)
def test_prompt_tokens_details_caller_choice_is_kept(caller_flag):
    # Test flow:
    # 1. Build a runner whose caller already passes the option, in either form and either spelling.
    # 2. Check the caller's flag is the only prompt-tokens-details option in the arguments.
    runner = VLLMRunner(model="dummy-model", additional_args=[caller_flag])

    options = [
        arg for arg in runner.additional_args if "prompt" in arg and "details" in arg
    ]
    assert options == [caller_flag]
