"""Run file parsers in a mount/PID/network namespace with only runtime code."""

import importlib.util
import json
import os
import shutil
import subprocess
import sys
import sysconfig
import tempfile
from pathlib import Path

from .limits import MAX_WIRE_BYTES, TooLarge, check_size


class Unavailable(RuntimeError):
    pass


def pypdf_directory():
    """The installed pypdf package directory, bound read-only into the worker, or None."""
    try:
        spec = importlib.util.find_spec("pypdf")
    except (ImportError, ValueError):
        return None
    locations = list(spec.submodule_search_locations or []) if spec else []
    return locations[0] if len(locations) == 1 and os.path.isdir(locations[0]) else None


def _command(bwrap):
    executable = os.path.realpath(sys.executable)
    packages = Path(__file__).resolve().parent
    # Mount platform libraries and Python's standard library, avoiding tenant
    # files, temporary directories, the working tree and the user's home.
    stdlib = sysconfig.get_path("stdlib")
    cmd = [
        bwrap,
        "--unshare-all",
        "--die-with-parent",
        "--new-session",
        "--clearenv",
        "--setenv",
        "LANG",
        "C.UTF-8",
        "--ro-bind",
        executable,
        executable,
        "--ro-bind",
        stdlib,
        stdlib,
        "--proc",
        "/proc",
        "--dev",
        "/dev",
        "--dir",
        "/worker/whosqu_brain",
        "--chdir",
        "/worker",
    ]
    for directory in ("/lib", "/lib64", "/usr/lib", "/usr/lib64", "/usr/local/lib"):
        if os.path.isdir(directory):
            cmd.extend(("--ro-bind", directory, directory))
    for name in ("__init__.py", "worker.py", "parsers.py", "chatimport.py", "limits.py"):
        cmd.extend(("--ro-bind", str(packages / name), "/worker/whosqu_brain/" + name))
    # pypdf is the only third-party code in the sandbox. Only its package directory is
    # mounted, read-only, next to the worker files (the working directory is on sys.path).
    pdf = pypdf_directory()
    if pdf:
        cmd.extend(("--ro-bind", pdf, "/worker/pypdf"))
    # -S prevents loading site-packages or user-installed startup hooks.
    cmd.extend(("--", executable, "-S", "-B", "-m", "whosqu_brain.worker"))
    return cmd


def run(route, data, filename, **options):
    check_size(data)
    bwrap = shutil.which("bwrap", path="/usr/bin:/bin")
    if not bwrap:
        raise Unavailable("parser isolation unavailable")
    # Options and filename are data; the worker never opens the provided name.
    with tempfile.TemporaryFile() as out:
        try:
            subprocess.run(
                [*_command(bwrap), route, filename, json.dumps(options)],
                input=data,
                stdout=out,
                stderr=subprocess.DEVNULL,
                timeout=20,
                check=True,
                env={},
            )
        except (OSError, subprocess.SubprocessError) as exc:
            raise Unavailable("parser isolation unavailable or worker failed") from exc
        if out.tell() > MAX_WIRE_BYTES:
            raise TooLarge("parser response exceeds wire limit")
        out.seek(0)
        result = json.load(out)
    if result.get("status") == 413:
        raise TooLarge(result["error"])
    if "error" in result:
        raise ValueError(result["error"])
    return result["result"]
