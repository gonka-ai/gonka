"""Run NVML in a fresh process so it cannot reuse the API's open GPU handles."""

import subprocess
import sys

import pynvml

GPU_UNAVAILABLE = 10


def check_gpu_access() -> bool:
    result = subprocess.run(
        [sys.executable, __file__], capture_output=True, timeout=5,
    )
    if result.returncode == GPU_UNAVAILABLE:
        return False
    # A broken probe is not evidence of lost device access.
    result.check_returncode()
    return True


def main() -> int:
    try:
        pynvml.nvmlInit()
        count = pynvml.nvmlDeviceGetCount()
        if not count:
            return GPU_UNAVAILABLE
        for index in range(count):
            pynvml.nvmlDeviceGetHandleByIndex(index)
    except pynvml.NVMLError:
        return GPU_UNAVAILABLE
    return 0


if __name__ == "__main__":
    sys.exit(main())
