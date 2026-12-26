from fastapi import FastAPI
from typing import List

from common.manager import IManager

import asyncio
import sys
import os

from common.logger import create_logger

logger = create_logger(__name__)

MAX_UNHEALTHY_COUNT = 3
STOP_TIMEOUT = 35.0


async def watch_managers(
    app: FastAPI,
    managers: List[IManager],
    interval: int = 2
):
    unhealthy_counts = {manager: 0 for manager in managers}
    
    while True:
        await asyncio.sleep(interval)
        for manager in managers:
            if not await asyncio.to_thread(manager.is_healthy):
                unhealthy_counts[manager] += 1
                logger.error(f"Manager {manager.__class__.__name__} is unhealthy (count: {unhealthy_counts[manager]}/{MAX_UNHEALTHY_COUNT})")
                
                if unhealthy_counts[manager] >= MAX_UNHEALTHY_COUNT:
                    logger.critical(f"Manager {manager.__class__.__name__} has been unhealthy {MAX_UNHEALTHY_COUNT} times in a row. Shutting down the application.")
                    try:
                        # Not stop(): it holds the manager lock, on which a concurrent /stop would block the event loop.
                        await asyncio.wait_for(asyncio.to_thread(manager._stop), timeout=STOP_TIMEOUT)
                    except asyncio.TimeoutError:
                        logger.critical(f"Timed out after {STOP_TIMEOUT}s waiting for {manager.__class__.__name__} to stop")
                    except Exception as e:
                        logger.error(f"Failed to stop {manager.__class__.__name__}: {e}")
                    finally:
                        os._exit(1)
            else:
                if unhealthy_counts[manager] > 0:
                    logger.info(f"Manager {manager.__class__.__name__} is healthy again, resetting unhealthy count")
                    unhealthy_counts[manager] = 0
