import asyncio
import subprocess
from unittest.mock import AsyncMock, Mock

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

from api import health, watcher
from api.gpu.probe import check_gpu_access
from api.inference.routes import router as inference_router
from api.service_management import ServiceState
from common.manager import ManagerState


def test_probe_uses_fresh_nvml_handles(tmp_path, monkeypatch):
    # Only the child imports this stub. The parent's NVML state stays intact.
    (tmp_path / "pynvml.py").write_text("""
import os
class NVMLError(Exception): pass
def nvmlInit():
    if os.environ["GPU_TEST"] == "lost":
        raise NVMLError("Unknown Error")
def nvmlDeviceGetCount():
    return 0 if os.environ["GPU_TEST"] == "empty" else 2
def nvmlDeviceGetHandleByIndex(index):
    if index == 1 and os.environ["GPU_TEST"] == "partial":
        raise NVMLError("No permission")
""")
    monkeypatch.setenv("PYTHONPATH", str(tmp_path))
    for state in ("healthy", "lost", "empty", "partial", "healthy"):
        monkeypatch.setenv("GPU_TEST", state)
        assert check_gpu_access() is (state == "healthy")


@pytest.fixture
def app(monkeypatch):
    monkeypatch.setattr(health, "cache", {"timestamp": 0, "data": None})
    app = FastAPI()
    app.include_router(health.router)
    app.include_router(inference_router)
    app.state.service_state = ServiceState.INFERENCE
    app.state.gpu_manager = Mock()
    app.state.gpu_manager.is_cuda_available_async = AsyncMock(return_value=True)
    app.state.gpu_manager.get_devices_async = AsyncMock(return_value=[])
    app.state.gpu_access_lost = False
    app.state.gpu_restart_pending = False
    app.state.pow_manager = Mock()
    app.state.train_manager = Mock()
    app.state.inference_manager = Mock()
    for manager in (app.state.pow_manager, app.state.train_manager, app.state.inference_manager):
        manager.is_running.return_value = manager is app.state.inference_manager
        manager.is_healthy.return_value = True
        manager.get_state.return_value = ManagerState.STOPPED
    app.state.inference_manager.is_starting.return_value = False
    return app


async def run_probes(app, monkeypatch, *results):
    probe = Mock(side_effect=[*results, asyncio.CancelledError()])
    monkeypatch.setattr(watcher, "check_gpu_access", probe)
    with pytest.raises(asyncio.CancelledError):
        await watcher.watch_gpu_access(app, interval=0)


@pytest.mark.asyncio
async def test_confirmed_loss_overrides_stale_nvml_but_preserves_serving(app, monkeypatch):
    await run_probes(app, monkeypatch, True, False, False, False, OSError("cannot spawn"))
    assert app.state.gpu_restart_pending
    client = TestClient(app)
    for path in ("/health", "/livez"):
        response = client.get(path)
        assert response.status_code == 503
        assert response.json()["gpu"] == {"available": False, "count": 0, "devices": []}
        assert response.json()["managers"]["inference"]["healthy"]
    assert client.get("/readyz").status_code == 200

    # A model switch can send up immediately after stop, before the next tick.
    app.state.inference_manager.is_running.return_value = False
    for path in ("/inference/up", "/inference/up/async"):
        assert client.post(path, json={"model": "test", "dtype": "auto"}).status_code == 503
    app.state.inference_manager.start_async.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("results", [
    [True, False, False, True, False],
    [True, False, False, subprocess.TimeoutExpired("probe", 5), False],
    [True, False, False, OSError("cannot spawn"), False],
    [True, False, False, False, True],
])
async def test_transient_or_recovered_failure(app, monkeypatch, results):
    await run_probes(app, monkeypatch, *results)
    assert not app.state.gpu_access_lost
    assert not app.state.gpu_restart_pending


@pytest.mark.asyncio
async def test_never_had_access_does_not_restart_loop(app, monkeypatch):
    await run_probes(app, monkeypatch, False, False, False)
    assert app.state.gpu_access_lost
    assert not app.state.gpu_restart_pending


@pytest.mark.asyncio
async def test_restart_waits_for_idle(app, monkeypatch):
    app.state.gpu_restart_pending = True
    manager = app.state.inference_manager
    manager.is_starting.side_effect = [True, False, False, False]
    manager.get_state.side_effect = [ManagerState.RUNNING, ManagerState.STOPPING, ManagerState.STOPPED]
    exit_process = Mock(side_effect=asyncio.CancelledError())
    monkeypatch.setattr(watcher, "os", Mock(_exit=exit_process))
    with pytest.raises(asyncio.CancelledError):
        await watcher.watch_managers(app, [manager], interval=0)
    assert manager.is_healthy.call_count == 3
    manager.stop.assert_not_called()
    exit_process.assert_called_once_with(1)
