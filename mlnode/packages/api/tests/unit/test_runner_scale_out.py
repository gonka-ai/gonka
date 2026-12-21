import importlib.metadata
import shlex
import subprocess
from unittest.mock import Mock

import pytest

from api.inference.vllm import runner as runner_mod
from api.inference.vllm.runner import VLLMRunner


@pytest.fixture(autouse=True)
def isolate_versions(monkeypatch):
    monkeypatch.setattr(VLLMRunner, "_versions", {})


# Test flow:
#  1. Probe the serving interpreter with each image tag and package version.
#  2. Check the resulting flags, original arguments and warning for an unknown version.
@pytest.mark.parametrize(
    "image_tag, installed_version, enabled",
    [
        ("3.0.16", "0.25.1", False),
        ("3.1.0", "0.1.dev20051+g487ecf187", False),
        ("3.1.0-post3", "0.1.dev20051+g487ecf187", False),
        ("3.1.0-post3-pfrun0", "0.30.0", True),
        ("4.0.0-sigma1", "0.30.0", True),
        ("4.0.0-sigma1-cu12", "0.30.0", True),
        ("4.0.0-sigma1-minimaxxer", "0.30.0", True),
        ("4.0.0-sigma2", "0.30.0", True),
        ("4.0.0-sigma2-cu12", "0.30.0", True),
        ("4.0.0-sigma5", "0.30.0", True),
        ("3.0.14-post2", None, False),
        ("3.0.14", None, False),
        ("3.0.16-spark-pilot", None, False),
        ("0.1.0", None, False),
        ("0.2.0", None, False),
        ("escrow_mining_v3", None, False),
        ("escrow_mining_v6", None, False),
        ("escrow_mining_v16", None, False),
        ("escrow_mining_mm030_v2", None, False),
        ("escrow_mining_mm030_v3dg10", None, False),
        ("3.0.16+vllm0.30.0.poc0.2.0.ds2t", None, False),
        ("3.0.16+vllm0.30.0.poc0.2.0.dsc2", None, False),
        ("3.0.16+vllm0.30.0.poc0.2.0.mmc2.4", None, False),
        ("3.0.16+vllm0.30.0.poc0.2.0.mmc4", None, False),
        ("3.1.0+vllm0.30.0.poc0.2.0.glmc6", None, False),
        ("custom", "0.30.0+cpu", True),
        ("custom", "0.30rc1", True),
        ("custom", "0.30.0.dev1", True),
        ("custom", "0.33.0", True),
        ("custom", "1.0.0", True),
        ("custom", "0.29.1.dev5", False),
        ("custom", "unknown", False),
        ("custom", "", False),
    ],
)
def test_runner_uses_vllm_package_version_for_scale_out(
    monkeypatch, image_tag, installed_version, enabled
):
    python_path = "/image/vllm python/bin/python"
    monkeypatch.setenv("VLLM_PYTHON_PATH", python_path)
    monkeypatch.setenv("MLNODE_RELEASE_VERSION", image_tag)
    result = subprocess.CompletedProcess(
        [], int(installed_version is None), stdout=f"{installed_version or ''}\n"
    )
    probe = Mock(return_value=result)
    monkeypatch.setattr(runner_mod.subprocess, "run", probe)
    warning = Mock()
    monkeypatch.setattr(runner_mod.logger, "warning", warning)
    VLLMRunner.probe_version()
    original_args = ["--disable-scale-out"]
    runner = VLLMRunner(model="dummy-model", additional_args=original_args)

    scale_out_args = [
        arg for arg in runner.additional_args
        if arg in {"--enable-scale-out", "--disable-scale-out"}
    ]
    assert scale_out_args == (["--enable-scale-out"] if enabled else original_args)
    assert original_args == ["--disable-scale-out"]
    probe.assert_called_once()
    assert probe.call_args.args[0][:2] == [python_path, "-c"]
    if installed_version in (None, "", "unknown"):
        warning.assert_called_once()
        assert "Could not determine vLLM version" in warning.call_args.args[0]
    else:
        warning.assert_not_called()


# Test flow:
#  1. Construct a runner before initialization and check that it never launches a probe.
#  2. Run the interpreter expression with controlled package metadata for two paths.
#  3. Revisit the first path and verify that each path retains its own version after a single probe.
def test_version_probe_runs_once_per_serving_interpreter(monkeypatch):
    version = Mock(side_effect=["0.30.0", "0.25.1"])
    monkeypatch.setattr(importlib.metadata, "version", version)

    def run_probe(command, **options):
        output = Mock()
        exec(command[2], {"print": output})
        return subprocess.CompletedProcess(command, 0, stdout=output.call_args.args[0])

    probe = Mock(side_effect=run_probe)
    monkeypatch.setattr(runner_mod.subprocess, "run", probe)
    first, second = "/first/python", "/second/python"
    monkeypatch.setenv("VLLM_PYTHON_PATH", first)
    VLLMRunner(model="dummy-model")
    probe.assert_not_called()
    for path, enabled in ((first, True), (second, False), (first, True)):
        monkeypatch.setenv("VLLM_PYTHON_PATH", path)
        VLLMRunner.probe_version()
        runner = VLLMRunner(model="dummy-model")
        assert ("--enable-scale-out" in runner.additional_args) == enabled
    assert [call.args[0][0] for call in probe.call_args_list] == [first, second]
    assert [call.args for call in version.call_args_list] == [("vllm",), ("vllm",)]


# Test flow:
#  1. Fail the serving interpreter probe and repeat initialization.
#  2. Check that the runner warns and leaves scale-out unset without retrying the probe.
@pytest.mark.parametrize("error", [OSError(), subprocess.TimeoutExpired("python", 30)])
def test_version_probe_failure_warns_without_forcing_scale_out(monkeypatch, error):
    probe = Mock(side_effect=error)
    warning = Mock()
    monkeypatch.setattr(runner_mod.subprocess, "run", probe)
    monkeypatch.setattr(runner_mod.logger, "warning", warning)
    VLLMRunner.probe_version()
    VLLMRunner.probe_version()
    runner = VLLMRunner(model="dummy-model")
    probe.assert_called_once()
    assert "--enable-scale-out" not in runner.additional_args
    warning.assert_called_once()
    message, *arguments = warning.call_args.args
    assert runner.vllm_python_path in message % tuple(arguments)
    assert "not adding --enable-scale-out" in message % tuple(arguments)


# Test flow:
#  1. Probe a supported version and supply conflicting command and configuration options.
#  2. Capture the launch command and check the module and single forced flag together.
@pytest.mark.parametrize(
    "mode_args, module",
    [([], None), (["--tokens-only"], None), ([], "gonka_poc.entrypoint.api_router")],
    ids=["serve", "tokens-only", "image"],
)
def test_runner_command_forces_scale_out_with_config(monkeypatch, tmp_path, mode_args, module):
    config = tmp_path / "vllm config.yaml"
    config.write_text("enable-scale-out: false\n", encoding="utf-8")
    monkeypatch.setattr(
        runner_mod.subprocess, "run",
        Mock(return_value=subprocess.CompletedProcess([], 0, stdout="0.33.0\n")),
    )
    VLLMRunner.probe_version()
    if module:
        monkeypatch.setenv("MLNODE_VLLM_MODULE", module)
    else:
        monkeypatch.delenv("MLNODE_VLLM_MODULE", raising=False)
    runner = VLLMRunner(
        model="dummy-model",
        additional_args=[
            "--enable-scale-out",
            "--config", str(config),
            "--no-enable-scale-out",
            "--disable-scale-out",
            "--no_enable_scale_out",
            "--enable_scale_out",
            *mode_args,
        ],
    )
    launch = Mock()
    monkeypatch.setattr(runner_mod.subprocess, "Popen", launch)
    monkeypatch.setattr(runner_mod.torch.cuda, "device_count", lambda: 1)
    monkeypatch.setattr(runner_mod, "setup_vllm_proxy", lambda ports: None)
    monkeypatch.setattr(runner, "_verify_and_fix_env", lambda: None)
    monkeypatch.setattr(runner, "_wait_for_server", lambda: True)

    runner.start()

    launch.assert_called_once()
    command = shlex.split(launch.call_args.args[0][2].split("exec ", 1)[1])
    assert command[:3] == [
        runner.vllm_python_path, "-m", module or "vllm.entrypoints.openai.api_server"
    ]
    assert command[command.index("--config") + 1] == str(config)
    assert config.read_text(encoding="utf-8") == "enable-scale-out: false\n"
    assert ("--tokens-only" in command) == bool(mode_args)
    assert "--no-enable-scale-out" not in command
    assert "--disable-scale-out" not in command
    assert "--no_enable_scale_out" not in command
    assert "--enable_scale_out" not in command
    assert command.count("--enable-scale-out") == 1
    assert command[-1] == "--enable-scale-out"
