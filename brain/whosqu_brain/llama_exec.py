"""Exec llama-server with a Unix-only socket policy on Linux amd64/arm64."""

import ctypes
import errno
import os
import platform
import socket
import sys


class Instruction(ctypes.Structure):
    _fields_ = [("code", ctypes.c_ushort), ("jt", ctypes.c_ubyte),
                ("jf", ctypes.c_ubyte), ("k", ctypes.c_uint)]


class Program(ctypes.Structure):
    _fields_ = [("length", ctypes.c_ushort), ("instructions", ctypes.POINTER(Instruction))]


def restrict_sockets():
    # Linux seccomp_data offsets: syscall number, audit architecture and args[0].
    targets = {"x86_64": (0xC000003E, 41), "aarch64": (0xC00000B7, 198)}
    if sys.platform != "linux" or platform.machine() not in targets:
        raise OSError("Unix-only embedding startup is unsupported on this platform")
    architecture, socket_nr = targets[platform.machine()]
    load, equal, at_least, ret = 0x20, 0x15, 0x35, 0x06
    kill, deny, allow = 0x80000000, 0x00050000 | errno.EPERM, 0x7FFF0000
    rules = (Instruction * 13)(
        Instruction(load, 0, 0, 4),
        Instruction(equal, 1, 0, architecture),
        Instruction(ret, 0, 0, kill),
        Instruction(load, 0, 0, 0),
        Instruction(at_least, 0, 1, 0x40000000),  # exclude the x32 ABI
        Instruction(ret, 0, 0, deny),
        Instruction(equal, 0, 1, 425),  # io_uring_setup
        Instruction(ret, 0, 0, deny),
        Instruction(equal, 0, 3, socket_nr),
        Instruction(load, 0, 0, 16),
        Instruction(equal, 1, 0, socket.AF_UNIX),
        Instruction(ret, 0, 0, deny),
        Instruction(ret, 0, 0, allow),
    )
    program = Program(len(rules), rules)
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.prctl(38, 1, 0, 0, 0) != 0 or libc.prctl(22, 2, ctypes.byref(program), 0, 0) != 0:
        error = ctypes.get_errno()
        raise OSError(error, os.strerror(error))


if __name__ == "__main__":
    restrict_sockets()
    # Unix socket mode is created as 0600 (0777 masked by 0177).
    os.umask(0o177)
    os.execv(sys.argv[1], sys.argv[1:])
