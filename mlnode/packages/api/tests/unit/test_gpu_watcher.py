import asyncio
import os
import subprocess
from unittest.mock import AsyncMock, Mock

import pytest
from fastapi import Depends, FastAPI
from fastapi.testclient import TestClient

from api import health, watcher
from api.gpu.probe import accessible_gpu_ids
from api.inference.routes import router as inference_router
from api.service_management import API_PREFIX, ServiceState, check_service_conflicts
from common.manager import ManagerState
from pow.service.routes import router as pow_router
from zeroband.service.routes import router as train_router


def test_probe_uses_fresh_nvml_handles(tmp_path, monkeypatch):
    # Only the child imports this stub. The parent's NVML state stays intact.
    (tmp_path / "pynvml.py").write_text("""
import __main__
import os
class NVMLError(Exception): pass
class NVMLError_NoPermission(NVMLError): pass
def nvmlInit():
    assert __main__.__spec__.name == "api.gpu.probe"
    if os.environ["GPU_TEST"] == "lost":
        raise NVMLError("Unknown Error")
def nvmlDeviceGetCount():
    return 0 if os.environ["GPU_TEST"] == "empty" else 2
def nvmlDeviceGetHandleByIndex(index):
    if os.environ["GPU_TEST"] == "denied" or (index == 0 and os.environ["GPU_TEST"] == "restricted"):
        raise NVMLError_NoPermission()
    if index == 1 and os.environ["GPU_TEST"] == "partial":
        raise NVMLError("Unknown Error")
    return index
def nvmlDeviceGetUUID(index):
    return f"GPU-{index}"
""")
    monkeypatch.setenv("PYTHONPATH", str(tmp_path), prepend=os.pathsep)
    for state, expected in [
        ("healthy", {"GPU-0", "GPU-1"}),
        ("restricted", {"GPU-1"}),
        ("lost", set()),
        ("empty", set()),
        ("partial", set()),
        ("denied", set()),
        ("healthy", {"GPU-0", "GPU-1"}),
    ]:
        monkeypatch.setenv("GPU_TEST", state)
        assert accessible_gpu_ids() == expected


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
    monkeypatch.setattr(watcher, "accessible_gpu_ids", probe)
    with pytest.raises(asyncio.CancelledError):
        await watcher.watch_gpu_access(app, interval=0)


@pytest.mark.asyncio
async def test_confirmed_loss_overrides_stale_nvml_but_preserves_serving(app, monkeypatch):
    await run_probes(app, monkeypatch, {"GPU-0"}, set(), set(), set(), OSError("cannot spawn"))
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
    [{"GPU-0"}, set(), set(), {"GPU-0"}, set()],
    [{"GPU-0"}, set(), set(), subprocess.TimeoutExpired("probe", 5), set()],
    [{"GPU-0"}, set(), set(), OSError("cannot spawn"), set()],
    [{"GPU-0"}, set(), set(), set(), {"GPU-0"}],
])
async def test_transient_or_recovered_failure(app, monkeypatch, results):
    await run_probes(app, monkeypatch, *results)
    assert not app.state.gpu_access_lost
    assert not app.state.gpu_restart_pending


@pytest.mark.asyncio
async def test_never_had_access_does_not_restart_loop(app, monkeypatch):
    await run_probes(app, monkeypatch, set(), set(), set())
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


@pytest.mark.asyncio
async def test_gpu_assignment_must_be_preserved(app, monkeypatch):
    assigned = {"GPU-1", "GPU-3"}
    changed = {"GPU-1", "GPU-2"}
    await run_probes(app, monkeypatch, assigned, assigned, changed, changed, changed)
    assert app.state.gpu_restart_pending


def test_restart_blocks_training_and_pow_init_but_allows_stop(app):
    for router in (train_router, pow_router):
        app.include_router(router, prefix=API_PREFIX, dependencies=[Depends(check_service_conflicts)])
    app.state.inference_manager.is_running.return_value = False
    app.state.gpu_restart_pending = True
    client = TestClient(app)
    payload = dict(node_id=0, node_count=1, block_hash="abc", block_height=1,
                   public_key="key", batch_size=1, r_target=1, fraud_threshold=0.1, url="http://test")
    for path in ("/train/start", "/pow/init", "/pow/init/generate", "/pow/init/validate"):
        response = client.post(API_PREFIX + path, json=payload)
        assert response.status_code == 503
        assert "restart pending" in response.json()["detail"]
    app.state.train_manager.start_async.assert_not_called()
    app.state.pow_manager.switch_to_pow_async.assert_not_called()

    app.state.train_manager.is_running.return_value = True
    assert client.get(API_PREFIX + "/train/status").status_code == 200
    assert client.post(API_PREFIX + "/train/stop").status_code == 200
    app.state.train_manager.stop.assert_called_once()
    app.state.train_manager.is_running.return_value = False
    app.state.pow_manager.is_running.return_value = True
    app.state.pow_manager.get_pow_status.return_value = {"status": "STOPPED"}
    assert client.post(API_PREFIX + "/pow/stop").status_code == 200
    app.state.pow_manager.stop.assert_called_once()
