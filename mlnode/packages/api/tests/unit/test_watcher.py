"""The watcher stops an unhealthy manager off the event loop, then exits."""

import asyncio
import threading

import pytest

from api import watcher
from api.inference.manager import InferenceInitRequest, InferenceManager


class Exited(Exception):
    pass


class DeadRunner:
    """Dead vLLM whose stop() succeeds only if the event loop runs a callback meanwhile."""

    def __init__(self, model, dtype="auto", additional_args=None):
        self.loop = asyncio.get_running_loop()
        self.manager = None
        self.stopped = False
        self.lock_held = None

    def start(self):
        pass

    def stop(self):
        loop_ran = threading.Event()
        self.loop.call_soon_threadsafe(loop_ran.set)
        self.stopped = loop_ran.wait(timeout=2)
        self.lock_held = self.manager._lock.locked()

    def is_running(self):
        return False

    def is_alive(self):
        return False

    def get_error_if_exist(self):
        return None


class UnhealthyManager:
    def __init__(self, stop):
        self.stop = self._stop = stop

    def is_healthy(self):
        return False


@pytest.fixture
def exit_codes(monkeypatch):
    codes = []

    def fake_exit(code):
        codes.append(code)
        raise Exited

    monkeypatch.setattr(watcher.os, "_exit", fake_exit)
    return codes


# Test flow:
# 1. An InferenceManager holds a dead vLLM, so the watcher finds it unhealthy three times.
# 2. The runner's stop() waits for a callback on the event loop, which a blocked loop never runs.
# 3. The runner must be stopped before the process exits with code 1.
# 4. The manager lock must be free during the stop, because a concurrent /stop takes it on the event loop.
@pytest.mark.asyncio
async def test_unhealthy_vllm_is_stopped_without_blocking_the_loop(exit_codes):
    manager = InferenceManager(runner_class=DeadRunner)
    manager.init_vllm(InferenceInitRequest(model="m", dtype="auto"))
    manager.start()
    runner = manager.vllm_runner
    runner.manager = manager

    with pytest.raises(Exited):
        await watcher.watch_managers(None, [manager], interval=0)

    assert runner.stopped
    assert not runner.lock_held
    assert exit_codes == [1]


# Test flow:
# 1. Stopping the unhealthy manager raises.
# 2. The process must still exit with code 1.
@pytest.mark.asyncio
async def test_exits_when_stop_raises(exit_codes):
    def broken_stop():
        raise RuntimeError("stop failed")

    with pytest.raises(Exited):
        await watcher.watch_managers(None, [UnhealthyManager(broken_stop)], interval=0)

    assert exit_codes == [1]


# Test flow:
# 1. Stopping the unhealthy manager hangs until the test releases it.
# 2. The process must exit with code 1 at the bound, while stop is still hanging.
@pytest.mark.asyncio
async def test_exits_when_stop_hangs(exit_codes, monkeypatch):
    monkeypatch.setattr(watcher, "STOP_TIMEOUT", 0.05, raising=False)
    release, finished = threading.Event(), threading.Event()

    def hanging_stop():
        release.wait(timeout=2)
        finished.set()

    try:
        with pytest.raises(Exited):
            await watcher.watch_managers(None, [UnhealthyManager(hanging_stop)], interval=0)
        assert exit_codes == [1]
        assert not finished.is_set()
    finally:
        release.set()
