"""A startup that was stopped must not change the state of the manager it leaves."""

import asyncio
import queue
import threading

import pytest

from api.inference.manager import InferenceInitRequest, InferenceManager
from common.manager import ManagerState


class LoadingRunner:
    """vLLM that loads until failing is set, and whose stop() lasts until stop_gate is set."""

    def __init__(self):
        self.failing = threading.Event()
        self.stop_gate = threading.Event()

    def start(self):
        self.failing.wait(timeout=3)
        raise RuntimeError("vLLM process exited prematurely")

    def stop(self):
        self.stop_gate.wait(timeout=3)

    def is_running(self):
        return False

    def is_alive(self):
        return False


class TrackedManager(InferenceManager):
    """Reports when a startup thread begins to load and when it ends."""

    def __init__(self):
        super().__init__(runner_class=lambda **_: LoadingRunner())
        self.loading = queue.Queue()
        self.ended = queue.Queue()

    def _start(self):
        self.loading.put(self.vllm_runner)
        super()._start()

    def _do_startup(self, init_request):
        try:
            super()._do_startup(init_request)
        finally:
            self.ended.put(None)

    async def load(self):
        self.start_async(InferenceInitRequest(model="m", dtype="auto"))
        return await asyncio.to_thread(self.loading.get, timeout=3)

    async def fail(self, runner):
        runner.failing.set()
        await asyncio.to_thread(self.ended.get, timeout=3)


# Test flow:
# 1. A load is stopped and the next one starts at once, as dapi does with /stop and /inference/up.
# 2. The thread of the first load then sees its vLLM gone and fails.
# 3. The second load must still be starting and healthy.
@pytest.mark.asyncio
async def test_stopped_startup_does_not_fail_the_next_one():
    manager = TrackedManager()
    first = await manager.load()
    first.stop_gate.set()
    await manager._async_stop()
    second = await manager.load()
    startup = manager._startup_task
    try:
        await manager.fail(first)

        assert manager.vllm_runner is second
        assert manager.get_state() == ManagerState.STARTING
        assert manager.is_healthy()
    finally:
        second.failing.set()
        await asyncio.gather(startup, return_exceptions=True)


# Test flow:
# 1. A load is being stopped, and the runner's stop() still waits for its processes.
# 2. The thread of that load sees its vLLM gone and fails.
# 3. The manager must stay healthy, or the watcher would exit in the middle of the stop.
@pytest.mark.asyncio
async def test_startup_error_during_its_stop_is_ignored():
    manager = TrackedManager()
    runner = await manager.load()
    stopping = asyncio.create_task(manager._async_stop())
    await asyncio.sleep(0)
    assert manager.get_state() == ManagerState.STOPPING
    try:
        await manager.fail(runner)

        assert manager.get_state() == ManagerState.STOPPING
        assert manager.is_healthy()
    finally:
        runner.stop_gate.set()
        await stopping
    assert manager.get_state() == ManagerState.STOPPED
