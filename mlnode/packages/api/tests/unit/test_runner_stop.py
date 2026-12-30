"""Unit tests for stopping several vLLM instances at once."""

import signal

import psutil
import pytest

from api.inference.vllm import runner as runner_mod
from api.inference.vllm.runner import TERMINATION_TIMEOUT, VLLMRunner

INSTANCES = 8  # eight GPUs with --tensor-parallel-size 1
FIRST_PID = 100
CHILD_PID_OFFSET = 1000  # each instance has one engine child process


class _Host:
    """Fake process table on a manual clock: an instance and its child exit `exit_seconds` after a signal, or never when that is None."""

    def __init__(self, exit_seconds, missing_pids=(), broken_group_pids=()):
        self.now = 0.0
        self.exit_seconds = exit_seconds
        self.missing_pids = missing_pids
        self.broken_group_pids = broken_group_pids
        self.signalled_at = {}
        self.terminated = []
        self.killed = []

    def killpg(self, pid, sent_signal):
        assert sent_signal == signal.SIGINT
        if pid in self.broken_group_pids:
            raise PermissionError(pid)
        self.signalled_at[pid] = self.now
        self.signalled_at[pid + CHILD_PID_OFFSET] = self.now

    def wait_procs(self, processes, timeout):
        deadline = self.now + timeout
        exits = {}
        for process in processes:
            signalled_at = self.signalled_at.get(process.pid)
            if self.exit_seconds is not None and signalled_at is not None:
                exits[process] = signalled_at + self.exit_seconds
        gone = [process for process, at in exits.items() if at <= deadline]
        alive = [process for process in processes if process not in gone]
        self.now = deadline if alive else max([self.now, *exits.values()])
        return gone, alive


def _stop(monkeypatch, host):
    """Run VLLMRunner.stop() over INSTANCES fake instances living on `host`."""

    class FakeProcess:
        def __init__(self, pid):
            if pid in host.missing_pids:
                raise psutil.NoSuchProcess(pid)
            self.pid = pid

        def children(self, recursive):
            assert recursive
            return [FakeProcess(self.pid + CHILD_PID_OFFSET)]

        def terminate(self):
            host.terminated.append(self.pid)
            host.signalled_at[self.pid] = host.now

        def kill(self):
            host.killed.append(self.pid)

    class FakePopen:
        def __init__(self, pid):
            self.pid = pid

        def wait(self, timeout=None):
            return 0

    monkeypatch.setattr(runner_mod.psutil, "Process", FakeProcess)
    monkeypatch.setattr(runner_mod.psutil, "wait_procs", host.wait_procs)
    monkeypatch.setattr(runner_mod.os, "killpg", host.killpg, raising=False)
    runner = VLLMRunner(model="dummy-model")
    runner.processes = [FakePopen(pid) for pid in _pids()]
    runner.stop()
    assert runner.processes == []


def _pids():
    return list(range(FIRST_PID, FIRST_PID + INSTANCES))


def _with_children(pids):
    pids = list(pids)
    return sorted([*pids, *(pid + CHILD_PID_OFFSET for pid in pids)])


def test_stop_interrupts_every_instance_before_waiting(monkeypatch):
    # Test flow:
    # 1. Stop eight instances that each exit 5 seconds after SIGINT.
    # 2. Check every instance was signalled at the start, not after the previous one had exited.
    # 3. Check the whole stop took 5 seconds and killed nothing.
    host = _Host(exit_seconds=5)

    _stop(monkeypatch, host)

    assert host.signalled_at == {pid: 0 for pid in _with_children(_pids())}
    assert host.now == 5
    assert host.killed == []


def test_stop_kills_hung_instances_after_one_shared_timeout(monkeypatch):
    # Test flow:
    # 1. Stop eight instances that ignore SIGINT.
    # 2. Check all of them and their child processes were killed after a single TERMINATION_TIMEOUT.
    host = _Host(exit_seconds=None)

    _stop(monkeypatch, host)

    assert sorted(host.killed) == _with_children(_pids())
    assert host.now == TERMINATION_TIMEOUT


@pytest.mark.parametrize("position", [0, INSTANCES - 1])
def test_stop_skips_an_instance_that_is_already_gone(monkeypatch, position):
    # Test flow:
    # 1. Stop eight instances of which the first or the last has already exited.
    # 2. Check the other seven were signalled and nothing was killed.
    gone_pid = _pids()[position]
    host = _Host(exit_seconds=5, missing_pids=(gone_pid,))

    _stop(monkeypatch, host)

    assert sorted(host.signalled_at) == _with_children(pid for pid in _pids() if pid != gone_pid)
    assert host.killed == []


def test_stop_terminates_an_instance_whose_group_cannot_be_signalled(monkeypatch):
    # Test flow:
    # 1. Stop eight instances where SIGINT to the group of the first one fails.
    # 2. Check that one was terminated directly and the others were still interrupted at the start.
    host = _Host(exit_seconds=5, broken_group_pids=(FIRST_PID,))

    _stop(monkeypatch, host)

    assert sorted(host.terminated) == _with_children([FIRST_PID])
    assert host.signalled_at == {pid: 0 for pid in _with_children(_pids())}
    assert host.now == 5
