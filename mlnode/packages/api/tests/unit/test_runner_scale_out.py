import shlex
import subprocess
from unittest.mock import Mock

import pytest

from api.inference.vllm import runner as runner_mod
from api.inference.vllm.runner import VLLMRunner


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


@pytest.mark.parametrize("mode_args", [[], ["--tokens-only"]], ids=["serve", "tokens-only"])
def test_runner_command_forces_scale_out_with_config(monkeypatch, tmp_path, mode_args):
    config = tmp_path / "vllm config.yaml"
    config.write_text("enable-scale-out: false\n", encoding="utf-8")
    monkeypatch.setattr(
        runner_mod.subprocess, "run",
        Mock(return_value=subprocess.CompletedProcess([], 0, stdout="0.33.0\n")),
    )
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
        runner.vllm_python_path, "-m", "vllm.entrypoints.openai.api_server"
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
