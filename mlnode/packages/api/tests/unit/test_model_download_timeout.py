"""Unit tests for the download timeout of ModelManager."""

import asyncio
import pytest
from unittest.mock import patch, AsyncMock
from api.models.manager import ModelManager, DownloadTask
from api.models.types import Model, ModelStatus

MOCK_PID = 4242


@pytest.fixture
def manager():
    """Create a ModelManager instance."""
    return ModelManager(cache_dir="/tmp/test_cache")


@pytest.fixture
def sample_model():
    """Create a sample model."""
    return Model(hf_repo="test/model", hf_commit="abc123")


@pytest.mark.asyncio
@patch('api.models.manager.psutil.wait_procs', return_value=([], []))
@patch('api.models.manager.psutil.Process')
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_timeout_terminates_subprocess(mock_subprocess, mock_psutil_process, mock_wait_procs, manager, sample_model):
    """Test that a download that times out terminates its subprocess."""
    # Mock subprocess that is still running when the wait for it times out
    mock_process = AsyncMock()
    mock_process.pid = MOCK_PID
    mock_process.returncode = None
    mock_process.communicate.side_effect = asyncio.TimeoutError
    mock_subprocess.return_value = mock_process
    mock_psutil_process.return_value.children.return_value = []

    # Run the download as add_model does, as the task that DownloadTask.cancel() cancels
    task_obj = DownloadTask(sample_model)
    task_obj.task = asyncio.create_task(
        manager._download_model("test/model:abc123", sample_model, task_obj)
    )
    await task_obj.task

    assert task_obj.status == ModelStatus.PARTIAL
    assert task_obj.error_message == "Download timeout after 24 hours"
    assert task_obj.cancelled is True
    assert task_obj.retry_count == 0
    mock_subprocess.assert_called_once()
    mock_psutil_process.assert_called_once_with(MOCK_PID)
    mock_psutil_process.return_value.terminate.assert_called_once_with()
