import base64
import pytest
import asyncio
from collections import OrderedDict
import httpx
import pytest_asyncio
from unittest.mock import AsyncMock, MagicMock, patch
from fastapi import Request
from aiohttp import web

from api.proxy import (
    ProxyMiddleware, 
    setup_vllm_proxy,
    start_vllm_proxy, 
    stop_vllm_proxy,
    _proxy_request_to_backend,
)
import api.proxy as proxy_module


@pytest.fixture
def proxy_middleware():
    # Create a mock app for the BaseHTTPMiddleware constructor
    mock_app = MagicMock()
    return ProxyMiddleware(mock_app)


@pytest.fixture
def mock_request():
    request = MagicMock(spec=Request)
    request.url.path = "/v1/models"
    request.method = "GET"
    request.headers = {}
    request.query_params = {}
    request.stream.return_value = []
    return request


@pytest.mark.asyncio
async def test_proxy_middleware_routes_v1_to_vllm(proxy_middleware, mock_request):
    """Test that /v1 requests are routed to vLLM backend."""
    
    # Mock the proxy method on the middleware instance
    with patch.object(proxy_middleware, '_proxy_to_vllm') as mock_proxy:
        mock_proxy.return_value = MagicMock()
        
        # Mock call_next
        call_next = AsyncMock()
        
        # Test /v1 routing
        mock_request.url.path = "/v1/models"
        await proxy_middleware.dispatch(mock_request, call_next)
        
        # Should call proxy, not call_next
        mock_proxy.assert_called_once_with(mock_request)
        call_next.assert_not_called()


@pytest.mark.asyncio
async def test_proxy_middleware_routes_api_to_main(proxy_middleware, mock_request):
    """Test that /api requests are routed to main API."""
    
    # Mock call_next
    call_next = AsyncMock()
    call_next.return_value = MagicMock()
    
    # Test /api routing
    mock_request.url.path = "/api/v1/inference"
    await proxy_middleware.dispatch(mock_request, call_next)
    
    # Should call call_next, not proxy
    call_next.assert_called_once_with(mock_request)


@pytest.mark.asyncio
async def test_proxy_middleware_default_routing(proxy_middleware, mock_request):
    """Test that other requests default to main API."""
    
    # Mock call_next
    call_next = AsyncMock()
    call_next.return_value = MagicMock()
    
    # Test default routing
    mock_request.url.path = "/health"
    await proxy_middleware.dispatch(mock_request, call_next)
    
    # Should call call_next
    call_next.assert_called_once_with(mock_request)


@pytest.mark.asyncio
async def test_proxy_returns_503_when_backends_not_healthy(proxy_middleware, mock_request):
    """Test that proxy returns 503 when no backends are healthy."""
    from api.proxy import vllm_backend_ports, vllm_healthy
    
    # Setup backends but mark them as unhealthy
    original_backends = vllm_backend_ports.copy()
    original_healthy = vllm_healthy.copy()
    
    vllm_backend_ports.clear()
    vllm_backend_ports.extend([5001, 5002])
    vllm_healthy.update({5001: False, 5002: False})
    
    try:
        # Mock call_next
        call_next = AsyncMock()
        
        # Test /v1 routing when backends are unhealthy
        mock_request.url.path = "/v1/models"
        result = await proxy_middleware.dispatch(mock_request, call_next)
        
        # Should return 503, not call call_next
        assert result.status_code == 503
        assert b"No vLLM backend available" in result.body
        call_next.assert_not_called()
    finally:
        # Restore original state
        vllm_backend_ports.clear()
        vllm_backend_ports.extend(original_backends)
        vllm_healthy.clear()
        vllm_healthy.update(original_healthy)


def test_setup_vllm_proxy():
    """Test vLLM proxy setup."""
    backend_ports = [5001, 5002, 5003]
    
    setup_vllm_proxy(backend_ports)
    
    # Import here to get the updated global state
    from api.proxy import vllm_backend_ports, vllm_counts, vllm_healthy
    
    assert vllm_backend_ports == backend_ports
    assert all(port in vllm_counts for port in backend_ports)
    assert all(port in vllm_healthy for port in backend_ports)


@pytest.mark.asyncio
async def test_start_stop_vllm_proxy():
    """Test vLLM proxy start and stop."""
    
    # Test start
    await start_vllm_proxy()
    
    # Import here to get the updated global state
    from api.proxy import vllm_client
    assert vllm_client is not None
    
    # Test stop
    await stop_vllm_proxy()
    
    # Import again to get the updated state
    from api.proxy import vllm_client
    assert vllm_client is None


# ============================================================================
# Graceful Shutdown Tests
# ============================================================================

@pytest_asyncio.fixture
async def mock_backend_server():
    app = web.Application()
    release = asyncio.Event()

    async def slow_handler(request):
        response = web.StreamResponse()
        await response.prepare(request)
        await release.wait()
        return response

    app.router.add_get("/slow", slow_handler)

    runner = web.AppRunner(app)
    await runner.setup()
    site = web.TCPSite(runner, "127.0.0.1", 8765)
    await site.start()

    yield 8765

    release.set()
    await runner.cleanup()


@pytest.fixture(autouse=True)
async def reset_proxy_state():
    """Reset proxy state before and after each test."""
    # Stop any running background servers FIRST
    try:
        await proxy_module.stop_backward_compatibility()
    except Exception:
        pass
    
    # Stop the proxy to clean up any lingering tasks
    try:
        await proxy_module.stop_vllm_proxy()
    except Exception:
        pass
    
    # Reset all state
    proxy_module.shutdown_event.clear()
    async with proxy_module.tasks_lock:
        proxy_module.active_proxy_tasks.clear()
    
    # Reset backend counts to zero
    for port in list(proxy_module.vllm_counts.keys()):
        proxy_module.vllm_counts[port] = 0
    
    # Give tasks a moment to fully clean up
    await asyncio.sleep(0.05)
    
    yield
    
    # Cleanup after test
    try:
        await proxy_module.stop_backward_compatibility()
    except Exception:
        pass
    
    try:
        await proxy_module.stop_vllm_proxy()
    except Exception:
        pass
    
    # Reset all state
    proxy_module.shutdown_event.clear()
    async with proxy_module.tasks_lock:
        proxy_module.active_proxy_tasks.clear()
    
    # Reset backend counts to zero
    for port in list(proxy_module.vllm_counts.keys()):
        proxy_module.vllm_counts[port] = 0


@pytest.mark.asyncio
async def test_task_cancellation_during_active_request(mock_backend_server):
    setup_vllm_proxy([mock_backend_server])
    proxy_module.vllm_healthy[mock_backend_server] = True
    proxy_module.vllm_client = httpx.AsyncClient()

    mock_request = MagicMock(spec=Request)
    mock_request.method = "GET"
    mock_request.headers = {}
    mock_request.query_params = {}

    mock_request.body = AsyncMock(return_value=b"")

    async def track_and_stream():
        try:
            response = await _proxy_request_to_backend(mock_request, "/slow")
            async for _ in response.body_iterator:
                pass
        except asyncio.CancelledError:
            pass

    streaming_task = asyncio.create_task(track_and_stream())
    for _ in range(100):
        async with proxy_module.tasks_lock:
            if streaming_task in proxy_module.active_proxy_tasks:
                break
        await asyncio.sleep(0.01)
    else:
        pytest.fail("streaming task was not registered")

    proxy_module.shutdown_event.set()

    async with proxy_module.tasks_lock:
        tasks = list(proxy_module.active_proxy_tasks)
        proxy_module.active_proxy_tasks.clear()

    for task in tasks:
        task.cancel()

    await asyncio.gather(*tasks, return_exceptions=True)
    async with proxy_module.tasks_lock:
        assert not proxy_module.active_proxy_tasks

    await stop_vllm_proxy()


@pytest.mark.asyncio
async def test_new_requests_rejected_during_shutdown():
    """Test that new proxy requests are rejected when shutdown is in progress."""
    # Setup
    setup_vllm_proxy([5001])
    proxy_module.vllm_healthy[5001] = True
    await start_vllm_proxy()
    
    # Set shutdown flag
    async with proxy_module.tasks_lock:
        proxy_module.shutdown_event.set()
    
    # Try to make a new request
    mock_request = MagicMock(spec=Request)
    mock_request.method = "GET"
    mock_request.headers = {}
    mock_request.query_params = {}
    mock_request.body = AsyncMock(return_value=b"")
    
    response = await _proxy_request_to_backend(mock_request, "/test")
    
    # Should get 503 with shutdown message
    assert response.status_code == 503
    assert b"shutting down" in response.body
    
    await stop_vllm_proxy()


@pytest.mark.asyncio
async def test_task_registration_race_condition_prevention():
    """Test that shutdown-during-registration is handled correctly."""
    # Setup - don't start background tasks to avoid interference
    setup_vllm_proxy([5001])
    proxy_module.vllm_healthy[5001] = True
    # Start client only, not the background tasks
    proxy_module.vllm_client = httpx.AsyncClient(http2=True, limits=proxy_module.LIMITS)
    
    mock_request = MagicMock(spec=Request)
    mock_request.method = "GET"
    mock_request.headers = {}
    mock_request.query_params = {}
    mock_request.body = AsyncMock(return_value=b"")
    
    # Mock upstream
    mock_upstream = MagicMock()
    mock_upstream.status_code = 200
    mock_upstream.headers = {}
    
    async def mock_aiter():
        yield b"data1"
        await asyncio.sleep(0.05)
        yield b"data2"
    
    mock_upstream.aiter_raw = mock_aiter
    
    with patch.object(proxy_module.vllm_client, 'stream') as mock_stream:
        mock_cm = MagicMock()
        mock_cm.__aenter__ = AsyncMock(return_value=mock_upstream)
        mock_cm.__aexit__ = AsyncMock(return_value=None)
        mock_stream.return_value = mock_cm
        
        # Start proxy request
        response = await _proxy_request_to_backend(mock_request, "/test")
        
        # Start consuming
        async def consume():
            try:
                if hasattr(response, 'body_iterator'):
                    async for chunk in response.body_iterator:
                        pass
            except asyncio.CancelledError:
                pass
        
        task = asyncio.create_task(consume())
        
        # Give it a moment to register
        await asyncio.sleep(0.01)
        
        # Trigger shutdown while stream is active
        async with proxy_module.tasks_lock:
            proxy_module.shutdown_event.set()
            tasks = list(proxy_module.active_proxy_tasks)
        
        # Cancel tasks
        for t in tasks:
            t.cancel()
        
        await asyncio.gather(task, return_exceptions=True)
        
        # Verify clean state
        async with proxy_module.tasks_lock:
            assert len(proxy_module.active_proxy_tasks) == 0
    
    # Cleanup
    proxy_module.shutdown_event.clear()
    if proxy_module.vllm_client:
        await proxy_module.vllm_client.aclose()
        proxy_module.vllm_client = None


@pytest.mark.asyncio
async def test_resource_cleanup_verification():
    """Test that all resources are cleaned up after shutdown."""
    # Setup
    setup_vllm_proxy([5001, 5002])
    proxy_module.vllm_healthy[5001] = True
    proxy_module.vllm_healthy[5002] = True
    await start_vllm_proxy()
    
    # Verify initial state
    assert proxy_module.vllm_client is not None
    assert not proxy_module.shutdown_event.is_set()
    
    # Simulate shutdown
    proxy_module.shutdown_event.set()
    
    # Cancel any active tasks
    async with proxy_module.tasks_lock:
        tasks = list(proxy_module.active_proxy_tasks)
        proxy_module.active_proxy_tasks.clear()
    
    for task in tasks:
        task.cancel()
    
    await asyncio.gather(*tasks, return_exceptions=True)
    
    # Stop proxy
    await stop_vllm_proxy()
    
    # Clear shutdown event (normally done by manager)
    proxy_module.shutdown_event.clear()
    
    # Verify cleanup
    async with proxy_module.tasks_lock:
        assert len(proxy_module.active_proxy_tasks) == 0
    assert proxy_module.vllm_client is None
    assert not proxy_module.shutdown_event.is_set()
    
    # Verify backend counts reset
    for port in [5001, 5002]:
        assert proxy_module.vllm_counts[port] == 0

# ---------------------------------------------------------------------------
# Client disconnect before the backend sends headers (non-streaming requests)
# ---------------------------------------------------------------------------

@pytest_asyncio.fixture
async def holding_backend():
    """Backend that answers like a non-streaming vLLM request: headers only
    after the work is done. Records whether the proxy closed the connection."""
    app = web.Application()
    state = {"closed": asyncio.Event(), "delay": 5.0}

    async def hold(request):
        loop = asyncio.get_running_loop()
        deadline = loop.time() + state["delay"]
        while loop.time() < deadline:
            transport = request.transport
            if transport is None or transport.is_closing():
                state["closed"].set()
                break
            await asyncio.sleep(0.02)
        return web.json_response({"ok": True})

    app.router.add_post("/hold", hold)
    runner = web.AppRunner(app)
    await runner.setup()
    site = web.TCPSite(runner, "127.0.0.1", 8766)
    await site.start()
    yield 8766, state
    await runner.cleanup()


def _post_request(receive):
    request = MagicMock(spec=Request)
    request.method = "POST"
    request.headers = {"content-type": "application/json"}
    request.query_params = {}
    request.body = AsyncMock(return_value=b"{}")
    request.receive = receive
    return request


@pytest.mark.asyncio
async def test_client_disconnect_closes_upstream_before_headers(holding_backend):
    port, state = holding_backend
    proxy_module.vllm_healthy.clear()
    setup_vllm_proxy([port])
    proxy_module.vllm_healthy[port] = True
    proxy_module.vllm_client = httpx.AsyncClient()

    async def receive():
        await asyncio.sleep(0.2)
        return {"type": "http.disconnect"}

    loop = asyncio.get_running_loop()
    started = loop.time()
    response = await _proxy_request_to_backend(_post_request(receive), "/hold")

    assert response.status_code == 499
    assert loop.time() - started < 2
    await asyncio.wait_for(state["closed"].wait(), timeout=2)
    assert proxy_module.vllm_counts[port] == 0
    await stop_vllm_proxy()


@pytest.mark.asyncio
async def test_response_passes_through_when_client_stays(holding_backend):
    port, state = holding_backend
    state["delay"] = 0.2
    proxy_module.vllm_healthy.clear()
    setup_vllm_proxy([port])
    proxy_module.vllm_healthy[port] = True
    proxy_module.vllm_client = httpx.AsyncClient()

    async def receive():
        await asyncio.Event().wait()

    response = await _proxy_request_to_backend(_post_request(receive), "/hold")
    assert response.status_code == 200
    body = b"".join([chunk async for chunk in response.body_iterator])
    assert body == b'{"ok": true}'
    assert not state["closed"].is_set()
    await stop_vllm_proxy()


# ---------------------------------------------------------------------------
# Health-probe damping (_apply_health_damping)
# ---------------------------------------------------------------------------

@pytest.fixture
def clean_health_state():
    """Reset the module-level health dicts around each damping test."""
    saved_healthy = dict(proxy_module.vllm_healthy)
    saved_streak = dict(proxy_module.vllm_health_fail_streak)
    proxy_module.vllm_healthy.clear()
    proxy_module.vllm_health_fail_streak.clear()
    yield
    proxy_module.vllm_healthy.clear()
    proxy_module.vllm_healthy.update(saved_healthy)
    proxy_module.vllm_health_fail_streak.clear()
    proxy_module.vllm_health_fail_streak.update(saved_streak)


def _drive(port, probes, start_healthy):
    """Feed a probe sequence through the damping and record verdicts, updating
    vllm_healthy the same way _health_check_vllm does."""
    proxy_module.vllm_healthy[port] = start_healthy
    out = []
    for probe in probes:
        ok = proxy_module._apply_health_damping(port, probe)
        proxy_module.vllm_healthy[port] = ok
        out.append(ok)
    return out


def test_damping_startup_stays_down_until_first_success(clean_health_state):
    assert _drive(5001, [False, False, True], start_healthy=False) == [False, False, True]


def test_damping_two_blips_still_healthy(clean_health_state):
    """Missed /health deadlines on a busy-but-alive engine (up to
    HEALTH_FAIL_STREAK-1 in a row) must not stop the compatibility server."""
    assert _drive(5001, [True, False, False, True], start_healthy=True) == [True, True, True, True]


def test_damping_three_consecutive_failures_is_down(clean_health_state):
    assert _drive(5001, [True, False, False, False], start_healthy=True) == [True, True, True, False]


def test_damping_recovers_instantly_on_success(clean_health_state):
    assert _drive(5001, [False, False, False, True], start_healthy=True) == [True, True, False, True]


def test_damping_ports_are_independent(clean_health_state):
    proxy_module.vllm_healthy.update({5001: True, 5002: True})
    # 5001 fails 3x -> down; 5002 keeps succeeding -> up
    for _ in range(3):
        proxy_module.vllm_healthy[5001] = proxy_module._apply_health_damping(5001, False)
        proxy_module.vllm_healthy[5002] = proxy_module._apply_health_damping(5002, True)
    assert proxy_module.vllm_healthy[5001] is False
    assert proxy_module.vllm_healthy[5002] is True


# ============================================================================
# Session / prefix-aware backend pick
# ============================================================================

KEY_A = "a" * 64
PORTS = [5001, 5002, 5003]


@pytest.fixture
def prefix_state(monkeypatch):
    """Three healthy idle instances, empty prefix index, capacity 4."""
    monkeypatch.setattr(proxy_module, "vllm_healthy", {p: True for p in PORTS})
    monkeypatch.setattr(proxy_module, "vllm_counts", {p: 0 for p in PORTS})
    monkeypatch.setattr(proxy_module, "vllm_prefix_index", {})
    monkeypatch.setattr(proxy_module, "PREFIX_INDEX_CAPACITY", 4)
    return proxy_module


def _hashes(*ids):
    return [i.to_bytes(8, "little") for i in ids]


def _b64(*ids):
    return base64.b64encode(b"".join(_hashes(*ids))).decode()


def _rendezvous_winner(key, ports=PORTS):
    return max(ports, key=lambda p: (proxy_module._rendezvous_score(key, p), -p))


@pytest.mark.asyncio
async def test_pick_without_headers_is_least_connections(prefix_state):
    """No key and no hashes: plain least connections, index untouched."""
    prefix_state.vllm_counts.update({5001: 3, 5002: 1, 5003: 2})
    assert await prefix_state._pick_vllm_backend() == 5002
    assert prefix_state.vllm_counts[5002] == 2
    assert prefix_state.vllm_prefix_index == {}


@pytest.mark.asyncio
async def test_pick_same_key_lands_on_same_instance(prefix_state):
    """Repeated picks with one key (released in between) hit the rendezvous winner."""
    for _ in range(3):
        port = await prefix_state._pick_vllm_backend(KEY_A)
        assert port == _rendezvous_winner(KEY_A)
        await prefix_state._release_vllm_backend(port)


@pytest.mark.asyncio
async def test_pick_key_instance_over_lead_falls_back(prefix_state):
    """The key's instance 5 connections above the least loaded is skipped; 4 above is kept."""
    winner = _rendezvous_winner(KEY_A)
    others = [p for p in PORTS if p != winner]
    prefix_state.vllm_counts.update({winner: 4, others[0]: 0, others[1]: 9})
    assert await prefix_state._pick_vllm_backend(KEY_A) == winner
    prefix_state.vllm_counts[winner] = 5  # now 5 over the least loaded (0)
    assert await prefix_state._pick_vllm_backend(KEY_A) == others[0]


@pytest.mark.asyncio
async def test_pick_longer_prefix_match_beats_rendezvous(prefix_state):
    """An instance holding the leading hashes wins over the key's rendezvous instance."""
    winner = _rendezvous_winner(KEY_A)
    holder = next(p for p in PORTS if p != winner)
    prefix_state.vllm_prefix_index[holder] = OrderedDict((h, None) for h in _hashes(1, 2))
    assert await prefix_state._pick_vllm_backend(KEY_A, _hashes(1, 2, 3)) == holder
    # the pick alone records nothing; the request does once the upstream answers
    assert list(prefix_state.vllm_prefix_index[holder]) == _hashes(1, 2)


@pytest.mark.asyncio
async def test_pick_prefix_match_counts_only_leading_run(prefix_state):
    """A hash held without its predecessors does not count; ties fall to least connections then port."""
    prefix_state.vllm_prefix_index[5003] = OrderedDict((h, None) for h in _hashes(2, 3))
    prefix_state.vllm_counts.update({5001: 0, 5002: 1, 5003: 0})
    assert await prefix_state._pick_vllm_backend(None, _hashes(1, 2, 3)) == 5001  # 5003's run is 0
    prefix_state.vllm_counts[5003] = 2
    assert await prefix_state._pick_vllm_backend(None, _hashes(7, 8)) == 5001  # lowest port


@pytest.mark.asyncio
async def test_pick_skips_unhealthy_instance(prefix_state):
    winner = _rendezvous_winner(KEY_A)
    prefix_state.vllm_healthy[winner] = False
    assert await prefix_state._pick_vllm_backend(KEY_A) != winner


@pytest.mark.asyncio
async def test_prefix_index_evicts_oldest_at_capacity(prefix_state):
    # Test flow:
    # 1. With capacity 4, remember the chain 1,2,3 on one port.
    # 2. Remember the chain 1,4,5,6 on the same port.
    # 3. Assert the index holds 4 hashes, the tails of the older chain are evicted and the re-seen root 1 is the most recent.
    prefix_state._remember_prefix(5001, _hashes(1, 2, 3))
    prefix_state._remember_prefix(5001, _hashes(1, 4, 5, 6))
    index = prefix_state.vllm_prefix_index[5001]
    assert list(index) == _hashes(6, 5, 4, 1)
    assert len(index) == 4


def test_prefix_index_eviction_shortens_chain_from_the_tail(prefix_state, monkeypatch):
    # Test flow:
    # 1. With capacity 6, remember the chain A = 1,2,3,4 and then the chain B = 5,6,7,8 on one port.
    # 2. Assert the index holds 2,1,8,7,6,5.
    # 3. Assert the leading match of A is 2 and the leading match of B is 4.
    monkeypatch.setattr(prefix_state, "PREFIX_INDEX_CAPACITY", 6)
    prefix_state._remember_prefix(5001, _hashes(1, 2, 3, 4))
    prefix_state._remember_prefix(5001, _hashes(5, 6, 7, 8))
    assert list(prefix_state.vllm_prefix_index[5001]) == _hashes(2, 1, 8, 7, 6, 5)
    assert prefix_state._prefix_match_len(5001, _hashes(1, 2, 3, 4)) == 2
    assert prefix_state._prefix_match_len(5001, _hashes(5, 6, 7, 8)) == 4


def test_parse_headers_accept_valid_values():
    assert proxy_module._parse_session_key(KEY_A) == KEY_A
    assert proxy_module._parse_prefix_hashes(_b64(1, 2, 3)) == _hashes(1, 2, 3)
    assert proxy_module._parse_prefix_hashes(_b64(*range(512))) == _hashes(*range(512))


@pytest.mark.parametrize("value", [
    None, "", "a" * 63, "a" * 65, "A" * 64, "g" * 64, " " + "a" * 63,
])
def test_parse_session_key_ignores_malformed(value):
    assert proxy_module._parse_session_key(value) is None


@pytest.mark.parametrize("value", [
    None,
    "",
    "!!!!",  # not base64
    base64.b64encode(b"1234567").decode(),  # length not a multiple of 8
    base64.b64encode(b"123456789").decode(),
    _b64(*range(513)),  # more than 512 hashes
    _b64(1, 2)[:-1],  # broken padding
])
def test_parse_prefix_hashes_ignores_malformed(value):
    assert proxy_module._parse_prefix_hashes(value) is None


@pytest.mark.asyncio
async def test_request_with_malformed_headers_still_routes(prefix_state, monkeypatch):
    """Bad header values route as without them and never fail the request."""
    request = MagicMock(spec=Request)
    request.method = "GET"
    request.query_params = {}
    request.stream.return_value = []
    request.headers = {"x-session-key": "zz", "x-prefix-hashes": "!!!!"}
    prefix_state.vllm_backend_ports = list(PORTS)
    prefix_state.vllm_counts.update({5001: 2, 5002: 0, 5003: 1})
    prefix_state.vllm_client = None  # stops after the pick, releasing the instance
    released = []
    real_release = prefix_state._release_vllm_backend

    async def spy_release(port):
        released.append(port)
        await real_release(port)

    monkeypatch.setattr(prefix_state, "_release_vllm_backend", spy_release)
    response = await prefix_state._proxy_request_to_backend(request, "/v1/models")
    assert released == [5002]  # plain least connections
    assert response.status_code == 503
    assert response.body == b"vLLM client not initialized"
    assert prefix_state.vllm_counts == {5001: 2, 5002: 0, 5003: 1}
    assert prefix_state.vllm_prefix_index == {}


def _proxied_request(prefix_state, hashes, enter, receive=None):
    """A request carrying `hashes` whose upstream answer is produced by `enter`, with the backend counts at 0."""
    request = MagicMock()
    request.method = "POST"
    request.query_params = {}
    request.headers = {"x-prefix-hashes": _b64(*hashes)}
    request.body = AsyncMock(return_value=b"{}")
    if receive is not None:
        request.receive = receive
    cm = MagicMock()
    cm.__aenter__ = enter
    cm.__aexit__ = AsyncMock(return_value=None)
    prefix_state.vllm_backend_ports = list(PORTS)
    prefix_state.vllm_client = MagicMock()
    prefix_state.vllm_client.stream.return_value = cm
    return request


def _upstream(status):
    upstream = MagicMock()
    upstream.status_code = status
    upstream.headers = {}

    async def no_chunks():
        return
        yield

    upstream.aiter_raw = no_chunks
    return upstream


async def _drain(response):
    async for _ in response.body_iterator:
        pass


@pytest.mark.asyncio
@pytest.mark.parametrize("status", [200, 204])
async def test_answered_request_records_its_prefix(prefix_state, status):
    # Test flow:
    # 1. Send a request with prefix hashes 1,2,3 whose upstream answers with a 2xx status.
    # 2. Drain the response so the instance is released.
    # 3. Assert exactly one instance holds the chain 1,2,3 and no instance is left locked.
    request = _proxied_request(prefix_state, (1, 2, 3), AsyncMock(return_value=_upstream(status)))
    response = await prefix_state._proxy_request_to_backend(request, "/v1/chat/completions")
    await _drain(response)
    holders = [p for p, idx in prefix_state.vllm_prefix_index.items() if list(idx) == _hashes(3, 2, 1)]
    assert len(holders) == 1
    assert list(prefix_state.vllm_prefix_index) == holders
    assert prefix_state.vllm_counts == {p: 0 for p in PORTS}


@pytest.mark.asyncio
async def test_failed_request_records_nothing(prefix_state):
    # Test flow:
    # 1. Send requests with prefix hashes whose upstream answers 404 and then 500, draining each response.
    # 2. Send one whose upstream connection raises and assert the proxy answers 502.
    # 3. Send one whose client disconnects before the upstream answers and assert the proxy answers 499.
    # 4. Assert no instance indexed any hash and every instance is released.
    for status in (404, 500):
        request = _proxied_request(prefix_state, (1, 2, 3), AsyncMock(return_value=_upstream(status)))
        await _drain(await prefix_state._proxy_request_to_backend(request, "/v1/chat/completions"))

    request = _proxied_request(prefix_state, (1, 2, 3), AsyncMock(side_effect=httpx.ConnectError("refused")))
    response = await prefix_state._proxy_request_to_backend(request, "/v1/chat/completions")
    assert response.status_code == 502

    async def never_answers(*_):
        await asyncio.Event().wait()

    request = _proxied_request(
        prefix_state, (1, 2, 3),
        never_answers,
        receive=AsyncMock(return_value={"type": "http.disconnect"}),
    )
    response = await prefix_state._proxy_request_to_backend(request, "/v1/chat/completions")
    assert response.status_code == 499

    assert prefix_state.vllm_prefix_index == {}
    assert prefix_state.vllm_counts == {p: 0 for p in PORTS}


@pytest.mark.parametrize("raw,expected", [
    (None, 31250), ("", 31250), ("abc", 31250), ("0", 31250), ("-5", 31250), ("1", 1), ("100", 100),
])
def test_prefix_index_capacity_env(monkeypatch, raw, expected):
    # Test flow:
    # 1. Set INFERENCE_PREFIX_INDEX_CAPACITY to the raw value, or unset it.
    # 2. Assert unset, empty, non-numeric, zero and negative values give the default and a positive integer is used as is.
    if raw is None:
        monkeypatch.delenv("INFERENCE_PREFIX_INDEX_CAPACITY", raising=False)
    else:
        monkeypatch.setenv("INFERENCE_PREFIX_INDEX_CAPACITY", raw)
    assert proxy_module._prefix_index_capacity() == expected
