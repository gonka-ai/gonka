import asyncio
import os
import subprocess
from typing import List

from fastapi import FastAPI

from api.gpu.probe import accessible_gpu_ids
from common.logger import create_logger
from common.manager import IManager, ManagerState

logger = create_logger(__name__)

MAX_UNHEALTHY_COUNT = 3


async def watch_gpu_access(app: FastAPI, interval: int = 60):
    """Monitor new processes separately from the two-second manager checks."""
    expected = set()
    failures = 0
    while True:
        try:
            devices = await asyncio.to_thread(accessible_gpu_ids)
        except (OSError, subprocess.SubprocessError, ValueError) as exc:
            logger.warning("Could not run GPU access probe: %s", exc)
            # An inconclusive probe neither confirms loss nor proves recovery.
            failures = 0
        else:
            # Establish the assignment on the first successful probe. Losing
            # one of those GPUs matters even if another is still accessible.
            if devices and expected.issubset(devices):
                if failures or app.state.gpu_access_lost:
                    logger.info("GPU access restored for new processes")
                if not expected:
                    expected = devices
                failures = 0
                app.state.gpu_access_lost = False
                app.state.gpu_restart_pending = False
            else:
                failures += 1
                logger.error("New process cannot access expected GPUs via NVML (failure %d)", failures)
                if failures >= MAX_UNHEALTHY_COUNT:
                    app.state.gpu_access_lost = True
                    # Avoid a restart loop on a host that never had access.
                    app.state.gpu_restart_pending = bool(expected)
        await asyncio.sleep(interval)


async def watch_managers(
    app: FastAPI,
    managers: List[IManager],
    interval: int = 2
):
    unhealthy_counts = {manager: 0 for manager in managers}
    
    while True:
        await asyncio.sleep(interval)
        # A live vLLM may still serve inference and PoC with its open handles.
        # Let Docker restore device access only once all services have stopped.
        if (
            app is not None
            and app.state.gpu_restart_pending
            and not app.state.inference_manager.is_starting()
            and all(m.get_state() == ManagerState.STOPPED for m in managers)
        ):
            logger.critical("Lost GPU access while MLNode was running. Restarting idle node.")
            os._exit(1)

        for manager in managers:
            if not await asyncio.to_thread(manager.is_healthy):
                unhealthy_counts[manager] += 1
                logger.error(f"Manager {manager.__class__.__name__} is unhealthy (count: {unhealthy_counts[manager]}/{MAX_UNHEALTHY_COUNT})")
                
                if unhealthy_counts[manager] >= MAX_UNHEALTHY_COUNT:
                    logger.critical(f"Manager {manager.__class__.__name__} has been unhealthy {MAX_UNHEALTHY_COUNT} times in a row. Shutting down the application.")
                    # Use the proper stop() interface for all managers
                    manager.stop()
                    os._exit(1)
            else:
                if unhealthy_counts[manager] > 0:
                    logger.info(f"Manager {manager.__class__.__name__} is healthy again, resetting unhealthy count")
                    unhealthy_counts[manager] = 0
