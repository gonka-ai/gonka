"""Unit tests for ModelManager."""

import asyncio
import threading
import time
from concurrent.futures import ThreadPoolExecutor
import anyio
import pytest
from unittest.mock import Mock, patch, MagicMock, AsyncMock
import requests
from api.models.manager import ModelManager, DownloadTask
from api.models.routes import get_disk_space as disk_space_route
from api.models.types import DiskSpaceInfo, Model, ModelStatus


class MockCacheInfo:
    """Mock for HuggingFace cache info."""
    
    def __init__(self, repos=None):
        self.repos = repos or []
        self.size_on_disk = 1000000
    
    def delete_revisions(self, *args):
        """Mock delete_revisions."""
        mock_strategy = Mock()
        mock_strategy.expected_freed_size_str = "1.0 GB"
        mock_strategy.execute = Mock()
        return mock_strategy


class MockRevision:
    """Mock for HuggingFace revision."""
    
    def __init__(self, commit_hash, num_files=10, size_on_disk=1000000):
        self.commit_hash = commit_hash
        self.files = [f"file{i}.bin" for i in range(num_files)]
        self.size_on_disk = size_on_disk
        self.size_on_disk_str = f"{size_on_disk / (1024**3):.2f} GB"


class MockRepo:
    """Mock for HuggingFace repo."""
    
    def __init__(self, repo_id, revisions=None):
        self.repo_id = repo_id
        self.revisions = revisions or []


@pytest.fixture
def manager():
    """Create a ModelManager instance."""
    return ModelManager(cache_dir="/tmp/test_cache")


@pytest.fixture
def sample_model():
    """Create a sample model."""
    return Model(hf_repo="test/model", hf_commit="abc123")


@pytest.fixture
def sample_model_no_commit():
    """Create a sample model without commit."""
    return Model(hf_repo="test/model")


def test_get_task_id(manager, sample_model, sample_model_no_commit):
    """Test task ID generation."""
    assert manager._get_task_id(sample_model) == "test/model:abc123"
    assert manager._get_task_id(sample_model_no_commit) == "test/model:latest"


@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
def test_is_model_exist_with_commit(mock_list_files, mock_download, manager, sample_model):
    """Test checking if model exists with specific commit."""
    # Mock successful verification - all files present
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    assert manager.is_model_exist(sample_model) is True
    mock_list_files.assert_called_once_with(
        repo_id="test/model",
        revision="abc123",
        repo_type="model"
    )


@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
def test_is_model_exist_without_commit(mock_list_files, mock_download, manager, sample_model_no_commit):
    """Test checking if model exists without specific commit."""
    # Mock successful verification - all files present
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    assert manager.is_model_exist(sample_model_no_commit) is True
    mock_list_files.assert_called_once_with(
        repo_id="test/model",
        revision=None,
        repo_type="model"
    )


@patch('api.models.manager.list_repo_files')
def test_is_model_exist_not_found(mock_list_files, manager, sample_model):
    """Test checking if model exists when it doesn't."""
    # Mock model not found (raise exception)
    from huggingface_hub.utils import RepositoryNotFoundError
    mock_list_files.side_effect = RepositoryNotFoundError("Not found")
    
    assert manager.is_model_exist(sample_model) is False


@patch('api.models.manager.list_repo_files')
def test_is_model_exist_wrong_commit(mock_list_files, manager, sample_model):
    """Test checking if model exists with wrong commit."""
    # Mock cache with different commit (will fail to get file list)
    from huggingface_hub.utils import RevisionNotFoundError
    mock_list_files.side_effect = RevisionNotFoundError("Revision not found")
    
    assert manager.is_model_exist(sample_model) is False


@pytest.mark.asyncio
async def test_add_model_already_exists(manager, sample_model):
    """Test adding a model that already exists."""
    with patch.object(manager, 'is_model_exist', return_value=True):
        task_id = await manager.add_model(sample_model)
        
        assert task_id == "test/model:abc123"
        assert task_id in manager._download_tasks
        assert manager._download_tasks[task_id].status == ModelStatus.DOWNLOADED


@pytest.mark.asyncio
async def test_add_model_starts_download(manager, sample_model):
    """Test adding a model starts download."""
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_download_model', return_value=None) as mock_download:
        
        task_id = await manager.add_model(sample_model)
        
        assert task_id == "test/model:abc123"
        assert task_id in manager._download_tasks
        assert manager._download_tasks[task_id].status == ModelStatus.DOWNLOADING


@pytest.mark.asyncio
async def test_add_model_already_downloading(manager, sample_model):
    """Test adding a model that's already downloading raises error."""
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_download_model', return_value=None):
        
        # Start first download
        await manager.add_model(sample_model)
        
        # Try to start second download
        with pytest.raises(ValueError, match="already downloading"):
            await manager.add_model(sample_model)


@pytest.mark.asyncio
async def test_add_model_max_concurrent(manager):
    """Test max concurrent downloads limit."""
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_download_model', return_value=None):
        
        # Start 3 downloads
        for i in range(3):
            model = Model(hf_repo=f"test/model{i}")
            await manager.add_model(model)
        
        # Try to start 4th download
        model4 = Model(hf_repo="test/model4")
        with pytest.raises(ValueError, match="Maximum concurrent downloads"):
            await manager.add_model(model4)


@pytest.mark.asyncio
@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_model_success(mock_subprocess, mock_list_files, mock_download, manager, sample_model):
    """Test successful model download."""
    # Mock subprocess that exits successfully
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = 0
    mock_process.communicate.return_value = (b"", b"")
    mock_subprocess.return_value = mock_process
    
    # Mock verification
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.DOWNLOADED
    assert task_obj.error_message is None


@pytest.mark.asyncio
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_model_error(mock_subprocess, manager, sample_model):
    """Test model download with error."""
    # Mock subprocess that exits with error
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = 1
    mock_process.communicate.return_value = (b"", b"Network error")
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.PARTIAL
    assert "Network error" in task_obj.error_message


@pytest.mark.asyncio
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_model_cancelled(mock_subprocess, manager, sample_model):
    """Test model download cancellation."""
    # Mock subprocess that takes time (so we can cancel it)
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = None
    
    async def slow_communicate():
        await asyncio.sleep(10)
        return (b"", b"")
    
    mock_process.communicate.side_effect = slow_communicate
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    download_task = asyncio.create_task(
        manager._download_model("test/model:abc123", sample_model, task_obj)
    )
    
    # Give it a moment to start
    await asyncio.sleep(0.1)
    
    # Cancel the task
    download_task.cancel()
    
    with pytest.raises(asyncio.CancelledError):
        await download_task
    
    assert task_obj.status == ModelStatus.PARTIAL


def test_get_model_status_not_found(manager, sample_model):
    """Test getting status for non-existent model."""
    with patch.object(manager, 'is_model_exist', return_value=False):
        status = manager.get_model_status(sample_model)
        
        assert status.model == sample_model
        assert status.status == ModelStatus.NOT_FOUND
        assert status.progress is None


def test_get_model_status_downloaded(manager, sample_model):
    """Test getting status for downloaded model."""
    with patch.object(manager, 'is_model_exist', return_value=True):
        status = manager.get_model_status(sample_model)
        
        assert status.model == sample_model
        assert status.status == ModelStatus.DOWNLOADED
        assert status.progress is None


@pytest.mark.asyncio
async def test_get_model_status_downloading(manager, sample_model):
    """Test getting status for downloading model."""
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_download_model', return_value=None):
        
        task_id = await manager.add_model(sample_model)
        status = manager.get_model_status(sample_model)
        
        assert status.model == sample_model
        assert status.status == ModelStatus.DOWNLOADING
        assert status.progress is not None


def test_get_model_status_partial(manager, sample_model):
    """Test getting status for model with partial files in cache."""
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_has_partial_files', return_value=True):
        
        status = manager.get_model_status(sample_model)
        
        assert status.model == sample_model
        assert status.status == ModelStatus.PARTIAL
        assert status.progress is None


def test_has_partial_files_repo_not_in_cache(manager, sample_model):
    """Test _has_partial_files when repo is not in cache."""
    mock_cache_info = MagicMock()
    mock_cache_info.repos = []
    
    with patch('api.models.manager.scan_cache_dir', return_value=mock_cache_info):
        assert manager._has_partial_files(sample_model) is False


def test_has_partial_files_repo_in_cache(manager, sample_model):
    """Test _has_partial_files when repo is in cache."""
    mock_repo = MagicMock()
    mock_repo.repo_id = sample_model.hf_repo
    mock_revision = MagicMock()
    mock_revision.commit_hash = "abc123"
    mock_repo.revisions = [mock_revision]
    
    mock_cache_info = MagicMock()
    mock_cache_info.repos = [mock_repo]
    
    with patch('api.models.manager.scan_cache_dir', return_value=mock_cache_info):
        # Without specific commit
        model_no_commit = Model(hf_repo=sample_model.hf_repo, hf_commit=None)
        assert manager._has_partial_files(model_no_commit) is True
        
        # With matching commit
        model_with_commit = Model(hf_repo=sample_model.hf_repo, hf_commit="abc123")
        assert manager._has_partial_files(model_with_commit) is True
        
        # With non-matching commit
        model_wrong_commit = Model(hf_repo=sample_model.hf_repo, hf_commit="xyz789")
        assert manager._has_partial_files(model_wrong_commit) is False


@pytest.mark.asyncio
async def test_cancel_download(manager, sample_model):
    """Test cancelling a download."""
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_download_model') as mock_download:
        
        # Start download
        task_id = await manager.add_model(sample_model)
        
        # Cancel it
        await manager.cancel_download(sample_model)
        
        task = manager._download_tasks[task_id]
        assert task.cancelled is True


@pytest.mark.asyncio
async def test_cancel_download_not_found(manager, sample_model):
    """Test cancelling non-existent download."""
    with pytest.raises(ValueError, match="No download task found"):
        await manager.cancel_download(sample_model)


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_model_from_cache(mock_scan, manager, sample_model):
    """Test deleting a model from cache."""
    # Mock cache with the model for deletion
    revision = MockRevision("abc123")
    repo = MockRepo("test/model", [revision])
    cache_info = MockCacheInfo([repo])
    mock_scan.return_value = cache_info
    
    # Mock is_model_exist to return True (model exists in cache)
    with patch.object(manager, 'is_model_exist', return_value=True):
        result = await manager.delete_model(sample_model)
    
    assert result == "deleted"


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_model_cancel_download(mock_scan, manager, sample_model):
    """Test deleting a model that's downloading cancels it."""
    # Mock cache with no files (so it returns "cancelled")
    mock_scan.return_value = MockCacheInfo([])
    
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_download_model', return_value=None), \
         patch.object(manager, 'cancel_download') as mock_cancel:
        
        # Start download
        await manager.add_model(sample_model)
        
        # Delete/cancel it (no partial files to clean up)
        result = await manager.delete_model(sample_model)
        
        assert result == "cancelled"
        mock_cancel.assert_called_once()


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_model_cancel_download_with_partial_files(mock_scan, manager, sample_model):
    """Test deleting a model that's downloading with partial files cleans them up."""
    # Mock cache with partial files for the model
    revision = MockRevision("abc123")
    repo = MockRepo("test/model", [revision])
    cache_info = MockCacheInfo([repo])
    mock_scan.return_value = cache_info
    
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_download_model', return_value=None), \
         patch.object(manager, 'cancel_download') as mock_cancel:
        
        # Start download
        await manager.add_model(sample_model)
        
        # Delete/cancel it (with partial files to clean up)
        result = await manager.delete_model(sample_model)
        
        # Should return "deleted" because it cleaned up partial files
        assert result == "deleted"
        mock_cancel.assert_called_once()


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_partial_model(mock_scan, manager, sample_model):
    """Test deleting a model with PARTIAL status (incomplete download)."""
    # Mock cache with the model for deletion
    revision = MockRevision("abc123")
    repo = MockRepo("test/model", [revision])
    cache_info = MockCacheInfo([repo])
    mock_scan.return_value = cache_info
    
    # Mock is_model_exist to return False (model is incomplete)
    # Mock _has_partial_files to return True (some files exist)
    with patch.object(manager, 'is_model_exist', return_value=False), \
         patch.object(manager, '_has_partial_files', return_value=True):
        result = await manager.delete_model(sample_model)
    
    assert result == "deleted"


@patch('api.models.manager.scan_cache_dir')
def test_list_models(mock_scan, manager):
    """Test listing models with status."""
    # Mock cache with models
    revision1 = MockRevision("abc123")
    revision2 = MockRevision("def456")
    repo1 = MockRepo("test/model1", [revision1])
    repo2 = MockRepo("test/model2", [revision2])
    mock_scan.return_value = MockCacheInfo([repo1, repo2])
    
    # Mock is_model_exist to return True for first model, False for second
    def mock_exists(model):
        return model.hf_repo == "test/model1"
    
    with patch.object(manager, 'is_model_exist', side_effect=mock_exists):
        models = manager.list_models()
    
    assert len(models) == 2
    
    # Check model 1 - should be DOWNLOADED
    model1 = next(m for m in models if m.model.hf_repo == "test/model1")
    assert model1.status == ModelStatus.DOWNLOADED
    
    # Check model 2 - should be PARTIAL
    model2 = next(m for m in models if m.model.hf_repo == "test/model2")
    assert model2.status == ModelStatus.PARTIAL


@patch('api.models.manager.scan_cache_dir')
@patch('api.models.manager.shutil.disk_usage')
def test_get_disk_space(mock_disk_usage, mock_scan, manager):
    """Test getting disk space info."""
    mock_scan.return_value = MockCacheInfo([])
    
    mock_stat = Mock()
    mock_stat.free = 500000000000
    mock_disk_usage.return_value = mock_stat
    
    info = manager.get_disk_space()
    
    # 1000000 bytes = ~0.0 GB (rounds to 0.0)
    assert info.cache_size_gb == 0.0
    # 500000000000 bytes = ~465.66 GB
    assert info.available_gb == 465.66
    assert info.cache_path == manager.cache_dir


@pytest.mark.asyncio
@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_model_with_retry_success(mock_subprocess, mock_list_files, mock_download, manager, sample_model):
    """Test successful download with retry logic."""
    # Mock subprocess that exits successfully
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = 0
    mock_process.communicate.return_value = (b"", b"")
    mock_subprocess.return_value = mock_process
    
    # Mock verification
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.DOWNLOADED
    assert task_obj.error_message is None


@pytest.mark.asyncio
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_model_with_retry_network_error(mock_subprocess, manager, sample_model):
    """Test download with network error retries at manager level."""
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = 1
    mock_process.communicate.return_value = (b"", b"ConnectionError: Network error")
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.PARTIAL
    assert task_obj.retry_count == 3
    assert "ConnectionError" in task_obj.error_message or "Network error" in task_obj.error_message


@pytest.mark.asyncio
@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_model_with_retry_eventual_success(mock_subprocess, mock_list_files, mock_download, manager, sample_model):
    """Test download succeeds after retries at manager level."""
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    call_count = 0
    
    async def mock_communicate():
        nonlocal call_count
        call_count += 1
        if call_count == 1:
            return (b"", b"Temporary network error")
        return (b"", b"")
    
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.communicate = mock_communicate
    
    def set_returncode():
        nonlocal call_count
        return 1 if call_count == 1 else 0
    
    type(mock_process).returncode = property(lambda self: set_returncode())
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.DOWNLOADED
    assert task_obj.retry_count == 1
    assert task_obj.error_message is None


@pytest.mark.asyncio
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_verification_fails(mock_subprocess, manager, sample_model):
    """Test download with verification failure."""
    # Mock subprocess that exits successfully
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = 0
    mock_process.communicate.return_value = (b"", b"")
    mock_subprocess.return_value = mock_process
    
    # Mock verification to fail
    with patch.object(manager, '_verify_download_success', return_value=False):
        task_obj = DownloadTask(sample_model)
        await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.PARTIAL
    assert "verification failed" in task_obj.error_message.lower()


@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
def test_is_model_exist_verifies_files(mock_list_files, mock_download, manager, sample_model):
    """Test that is_model_exist verifies files are present."""
    # Model exists but files are corrupted or missing
    from huggingface_hub.utils import EntryNotFoundError
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.side_effect = EntryNotFoundError("File not found in cache")
    
    assert manager.is_model_exist(sample_model) is False


@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
def test_is_model_exist_with_files(mock_list_files, mock_download, manager, sample_model):
    """Test that is_model_exist succeeds when files present."""
    # Model exists with files and valid checksums
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    assert manager.is_model_exist(sample_model) is True


def test_verify_download_success(manager, sample_model):
    """Test download verification."""
    with patch.object(manager, 'is_model_exist', return_value=True):
        assert manager._verify_download_success(sample_model) is True
    
    with patch.object(manager, 'is_model_exist', return_value=False):
        assert manager._verify_download_success(sample_model) is False


@pytest.mark.asyncio
@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_retry_on_network_error(mock_subprocess, mock_list_files, mock_download, manager, sample_model):
    """Test download retries on network error and succeeds."""
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    call_count = 0
    
    async def mock_communicate():
        nonlocal call_count
        call_count += 1
        if call_count == 1:
            return (b"", b"ConnectionError: Network error")
        return (b"", b"")
    
    mock_process = AsyncMock()
    mock_process.pid = 12345
    
    def set_returncode():
        nonlocal call_count
        return 1 if call_count == 1 else 0
    
    mock_process.communicate = mock_communicate
    type(mock_process).returncode = property(lambda self: set_returncode())
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.DOWNLOADED
    assert task_obj.retry_count == 1
    assert call_count == 2


@pytest.mark.asyncio
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_retry_on_stall(mock_subprocess, manager, sample_model):
    """Test download retries on stall and succeeds."""
    call_count = 0
    
    async def mock_communicate():
        nonlocal call_count
        call_count += 1
        if call_count == 1:
            await asyncio.sleep(0.1)
            return (b"", b"")
        return (b"", b"")
    
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = 0
    mock_process.communicate = mock_communicate
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    
    task_obj.cancelled = True
    task_obj.should_retry = True
    
    with patch.object(manager, '_verify_download_success', side_effect=[False, True]):
        await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.DOWNLOADED
    assert task_obj.retry_count >= 1


@pytest.mark.asyncio
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_max_retries_exceeded(mock_subprocess, manager, sample_model):
    """Test download fails after max retries exceeded."""
    mock_process = AsyncMock()
    mock_process.pid = 12345
    mock_process.returncode = 1
    mock_process.communicate.return_value = (b"", b"ConnectionError: Network error")
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.PARTIAL
    assert task_obj.retry_count == 3
    assert task_obj.error_message is not None


@pytest.mark.asyncio
@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_exponential_backoff(mock_subprocess, mock_list_files, mock_download, manager, sample_model):
    """Test download uses exponential backoff timing."""
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    call_count = 0
    retry_times = []
    
    async def mock_communicate():
        nonlocal call_count
        call_count += 1
        retry_times.append(time.time())
        if call_count < 3:
            return (b"", b"ConnectionError: Network error")
        return (b"", b"")
    
    mock_process = AsyncMock()
    mock_process.pid = 12345
    
    def set_returncode():
        nonlocal call_count
        return 1 if call_count < 3 else 0
    
    mock_process.communicate = mock_communicate
    type(mock_process).returncode = property(lambda self: set_returncode())
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.DOWNLOADED
    assert len(retry_times) == 3
    
    if len(retry_times) >= 3:
        assert retry_times[1] - retry_times[0] >= 2
        assert retry_times[2] - retry_times[1] >= 4


@pytest.mark.asyncio
@patch('api.models.manager.hf_hub_download')
@patch('api.models.manager.list_repo_files')
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_retry_count_tracking(mock_subprocess, mock_list_files, mock_download, manager, sample_model):
    """Test retry count increments correctly."""
    mock_list_files.return_value = ["config.json", "model.safetensors"]
    mock_download.return_value = "/tmp/test_cache/model.safetensors"
    
    call_count = 0
    
    async def mock_communicate():
        nonlocal call_count
        call_count += 1
        if call_count <= 2:
            return (b"", b"ConnectionError: Network error")
        return (b"", b"")
    
    mock_process = AsyncMock()
    mock_process.pid = 12345
    
    def set_returncode():
        nonlocal call_count
        return 1 if call_count <= 2 else 0
    
    mock_process.communicate = mock_communicate
    type(mock_process).returncode = property(lambda self: set_returncode())
    mock_subprocess.return_value = mock_process
    
    task_obj = DownloadTask(sample_model)
    
    assert task_obj.retry_count == 0
    
    await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.retry_count == 2
    assert task_obj.status == ModelStatus.DOWNLOADED


# Reached only when a test fails: these waits return as soon as the code under test signals.
GUARD_TIMEOUT_SECONDS = 5
DOWNLOAD_PID = 1234


def _record_thread(threads, result):
    """A stand-in for a blocking call that notes which thread it ran on."""
    def call(*args, **kwargs):
        threads.append(threading.current_thread())
        return result
    return call


def _patch_process_tree(children, wait_procs):
    parent = Mock(children=Mock(return_value=children))
    return patch.multiple('api.models.manager.psutil', Process=Mock(return_value=parent), wait_procs=wait_procs)


@pytest.mark.asyncio
async def test_add_model_checks_cache_off_the_event_loop(manager, sample_model):
    """The loop also serves the inference streams, so a slow Hugging Face answer must not hold it."""
    threads = []
    with patch.object(manager, 'is_model_exist', side_effect=_record_thread(threads, True)):
        await manager.add_model(sample_model)
    
    assert threads and threading.current_thread() not in threads


@pytest.mark.asyncio
@patch('api.models.manager.asyncio.create_subprocess_exec')
async def test_download_is_verified_off_the_event_loop(mock_subprocess, manager, sample_model):
    mock_process = AsyncMock()
    mock_process.returncode = 0
    mock_process.communicate.return_value = (b"", b"")
    mock_subprocess.return_value = mock_process
    task_obj = DownloadTask(sample_model)
    threads = []
    
    with patch.object(manager, 'is_model_exist', side_effect=_record_thread(threads, True)):
        await manager._download_model("test/model:abc123", sample_model, task_obj)
    
    assert task_obj.status == ModelStatus.DOWNLOADED
    assert threads and threading.current_thread() not in threads


@pytest.mark.asyncio
async def test_stall_monitor_reads_cache_size_off_the_event_loop(manager, sample_model):
    task_obj = DownloadTask(sample_model)
    threads = []
    
    def read_cache_size(model):
        threads.append(threading.current_thread())
        task_obj.status = ModelStatus.PARTIAL
        return 0
    
    with patch.object(manager, '_get_repo_cache_size', side_effect=read_cache_size):
        await manager._monitor_download_progress("test/model:abc123", sample_model, task_obj, check_interval=0)
    
    assert threads and threading.current_thread() not in threads


@pytest.mark.asyncio
async def test_cancelled_terminate_still_kills_off_the_event_loop(sample_model):
    """A caller cancelled while it waits for SIGTERM to work must still kill a process that ignored it."""
    task_obj = DownloadTask(sample_model)
    task_obj.process = Mock(pid=DOWNLOAD_PID, wait=AsyncMock())
    survivor = Mock()
    waiting, released, killed = threading.Event(), threading.Event(), threading.Event()
    survivor.kill.side_effect = killed.set
    threads = []
    
    def wait_procs(processes, timeout):
        threads.append(threading.current_thread())
        waiting.set()
        released.wait(GUARD_TIMEOUT_SECONDS)
        return [], processes
    
    with _patch_process_tree([survivor], wait_procs):
        terminate = asyncio.create_task(task_obj._terminate_process_tree())
        await asyncio.to_thread(waiting.wait, GUARD_TIMEOUT_SECONDS)
        terminate.cancel()
        released.set()
        
        assert await asyncio.to_thread(killed.wait, GUARD_TIMEOUT_SECONDS)
    
    assert threads and threading.current_thread() not in threads


@pytest.mark.asyncio
async def test_terminate_cancelled_before_the_wait_starts_still_kills(sample_model):
    """The kill must not be dropped while it is still queued behind busy worker threads."""
    task_obj = DownloadTask(sample_model)
    task_obj.process = Mock(pid=DOWNLOAD_PID, wait=AsyncMock())
    survivor = Mock()
    loop = asyncio.get_running_loop()
    loop.set_default_executor(ThreadPoolExecutor(max_workers=1))
    worker_released = threading.Event()
    busy_worker = loop.run_in_executor(None, worker_released.wait)
    
    async def cancel_then_terminate():
        asyncio.current_task().cancel()
        await task_obj._terminate_process_tree()
    
    with _patch_process_tree([survivor], Mock(return_value=([], [survivor]))):
        try:
            with pytest.raises(asyncio.CancelledError):
                await asyncio.create_task(cancel_then_terminate())
        finally:
            worker_released.set()
        await busy_worker
        # The only worker runs the queued kill before this call.
        await asyncio.to_thread(worker_released.wait)
    
    survivor.kill.assert_called_once()


@pytest.mark.asyncio
async def test_terminate_waits_for_the_process_it_terminated(sample_model):
    """A retry can start the next process while the terminated one is still being waited for."""
    task_obj = DownloadTask(sample_model)
    terminated = Mock(pid=DOWNLOAD_PID, wait=AsyncMock())
    restarted = Mock(wait=AsyncMock())
    task_obj.process = terminated
    
    def wait_procs(processes, timeout):
        task_obj.process = restarted
        return processes, []
    
    with _patch_process_tree([], wait_procs):
        await task_obj._terminate_process_tree()
    
    terminated.wait.assert_awaited_once()
    restarted.wait.assert_not_awaited()


@pytest.mark.asyncio
async def test_disk_space_route_scans_cache_off_the_event_loop(manager):
    threads = []
    space = DiskSpaceInfo(cache_size_gb=1.0, available_gb=2.0, cache_path="/tmp/test_cache")
    request = Mock(app=Mock(state=Mock(model_manager=manager)))
    
    with patch.object(manager, 'get_disk_space', side_effect=_record_thread(threads, space)):
        assert await disk_space_route(request) == space
    
    assert threads and threading.current_thread() not in threads


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_model_removes_files_off_the_event_loop(mock_scan, manager, sample_model):
    threads = []
    strategy = Mock(expected_freed_size_str="1.0 GB", execute=Mock(side_effect=_record_thread(threads, None)))
    cache_info = Mock(repos=[MockRepo("test/model", [MockRevision("abc123")])])
    cache_info.delete_revisions.return_value = strategy
    mock_scan.side_effect = _record_thread(threads, cache_info)
    
    assert await manager.delete_model(sample_model) == "deleted"
    assert len(threads) == 2 and threading.current_thread() not in threads


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_model_forgets_model_and_keeps_lock_while_removing_files(mock_scan, manager, sample_model):
    """During the removal a status request must read the disk, and no download of the model may start."""
    downloaded = DownloadTask(sample_model)
    downloaded.status = ModelStatus.DOWNLOADED
    manager._download_tasks["test/model:abc123"] = downloaded
    seen_during_removal = []
    strategy = Mock(expected_freed_size_str="1.0 GB")
    strategy.execute.side_effect = lambda: seen_during_removal.append(
        (dict(manager._download_tasks), manager._lock.locked())
    )
    cache_info = Mock(repos=[MockRepo("test/model", [MockRevision("abc123")])])
    cache_info.delete_revisions.return_value = strategy
    mock_scan.return_value = cache_info
    
    assert await manager.delete_model(sample_model) == "deleted"
    assert seen_during_removal == [({}, True)]


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_cancelled_delete_model_keeps_lock_until_files_are_removed(mock_scan, manager, sample_model):
    """The removal thread outlives a cancelled deletion, so no download of the model may start before it ends."""
    removing, cancelled, recorded = threading.Event(), threading.Event(), threading.Event()
    lock_held_after_cancel = []
    
    def remove_files():
        removing.set()
        cancelled.wait(GUARD_TIMEOUT_SECONDS)
        lock_held_after_cancel.append(manager._lock.locked())
        recorded.set()
    
    strategy = Mock(expected_freed_size_str="1.0 GB")
    strategy.execute.side_effect = remove_files
    cache_info = Mock(repos=[MockRepo("test/model", [MockRevision("abc123")])])
    cache_info.delete_revisions.return_value = strategy
    mock_scan.return_value = cache_info
    
    deletion = asyncio.create_task(manager.delete_model(sample_model))
    try:
        assert await asyncio.to_thread(removing.wait, GUARD_TIMEOUT_SECONDS)
        deletion.cancel()
        with pytest.raises(asyncio.CancelledError):
            await deletion
    finally:
        cancelled.set()
    
    assert await asyncio.to_thread(recorded.wait, GUARD_TIMEOUT_SECONDS)
    assert lock_held_after_cancel == [True]
    # The end of the removal releases the lock.
    await asyncio.wait_for(manager._lock.acquire(), GUARD_TIMEOUT_SECONDS)


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_cancelled_by_cancel_scope_ends_at_once_and_removal_keeps_lock(mock_scan, manager, sample_model):
    """The app's middleware runs a route in a cancel scope, which cancels again on every event loop cycle until the route ends."""
    removing, finish = threading.Event(), threading.Event()
    strategy = Mock(expected_freed_size_str="1.0 GB")
    strategy.execute.side_effect = lambda: (removing.set(), finish.wait(GUARD_TIMEOUT_SECONDS))
    cache_info = Mock(repos=[MockRepo("test/model", [MockRevision("abc123")])])
    cache_info.delete_revisions.return_value = strategy
    mock_scan.return_value = cache_info
    scope = anyio.CancelScope()
    
    async def route():
        with scope:
            await manager.delete_model(sample_model)
    
    deletion = asyncio.create_task(route())
    try:
        assert await asyncio.to_thread(removing.wait, GUARD_TIMEOUT_SECONDS)
        scope.cancel()
        await asyncio.sleep(0)
        ended, locked = deletion.done(), manager._lock.locked()
    finally:
        finish.set()
    
    assert ended, "the cancelled delete still waits for the removal, so the cancel scope cancels it again on every cycle"
    assert locked, "the lock was released while the files were being removed"
    # The end of the removal releases the lock.
    await asyncio.wait_for(manager._lock.acquire(), GUARD_TIMEOUT_SECONDS)


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_disk_space_is_not_read_while_files_are_being_removed(mock_scan, manager, sample_model):
    """A scan that meets a deletion halfway fails and reports an empty cache, so it waits for the deletion."""
    removing, finish = threading.Event(), threading.Event()
    strategy = Mock(expected_freed_size_str="1.0 GB")
    strategy.execute.side_effect = lambda: (removing.set(), finish.wait(GUARD_TIMEOUT_SECONDS))
    cache_info = Mock(repos=[MockRepo("test/model", [MockRevision("abc123")])])
    cache_info.delete_revisions.return_value = strategy
    mock_scan.return_value = cache_info
    space = DiskSpaceInfo(cache_size_gb=1.0, available_gb=2.0, cache_path="/tmp/test_cache")
    
    with patch.object(manager, 'get_disk_space', return_value=space) as read_space:
        deletion = asyncio.create_task(manager.delete_model(sample_model))
        try:
            assert await asyncio.to_thread(removing.wait, GUARD_TIMEOUT_SECONDS)
            request = asyncio.create_task(manager.get_disk_space_async())
            await asyncio.wait([request], timeout=0.05)
            reads_during_removal = read_space.call_count
        finally:
            finish.set()
        
        assert await deletion == "deleted"
        assert await request == space
    
    assert reads_during_removal == 0


@pytest.mark.asyncio
@patch('api.models.manager.scan_cache_dir')
async def test_delete_model_cancels_download_that_is_being_added(mock_scan, manager, sample_model):
    """A delete that arrives while add_model still checks the cache must stop the download it starts."""
    mock_scan.return_value = MockCacheInfo([])
    checking, answered = threading.Event(), threading.Event()
    
    def check_slowly(model):
        checking.set()
        assert answered.wait(GUARD_TIMEOUT_SECONDS), "the cache check ran on the event loop"
        return False
    
    async def download(*args):
        await asyncio.Event().wait()
    
    with patch.object(manager, 'is_model_exist', side_effect=check_slowly), \
         patch.object(manager, '_download_model', side_effect=download):
        add = asyncio.create_task(manager.add_model(sample_model))
        await asyncio.to_thread(checking.wait, GUARD_TIMEOUT_SECONDS)
        delete = asyncio.create_task(manager.delete_model(sample_model))
        await asyncio.sleep(0)
        answered.set()
        
        await add
        assert await delete == "cancelled"
    
    assert manager._download_tasks == {}
