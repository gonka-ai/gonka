"""Run NVML in a fresh process so it cannot reuse the API's open GPU handles."""

import json
import subprocess
import sys

import pynvml

GPU_UNAVAILABLE = 10


def accessible_gpu_ids() -> set[str]:
    # Executing this file directly puts gpu/types.py ahead of the stdlib.
    result = subprocess.run(
        [sys.executable, "-m", "api.gpu.probe"], capture_output=True, timeout=5,
    )
    if result.returncode == GPU_UNAVAILABLE:
        return set()
    # A broken probe is not evidence of lost device access.
    result.check_returncode()
    return set(json.loads(result.stdout))


def main() -> int:
    devices = []
    try:
        pynvml.nvmlInit()
        for index in range(pynvml.nvmlDeviceGetCount()):
            try:
                handle = pynvml.nvmlDeviceGetHandleByIndex(index)
                devices.append(pynvml.nvmlDeviceGetUUID(handle))
            except pynvml.NVMLError_NoPermission:
                # NVML can count host GPUs not assigned to this container.
                continue
    except pynvml.NVMLError:
        return GPU_UNAVAILABLE
    print(json.dumps(devices))
    return 0


if __name__ == "__main__":
    sys.exit(main())
