"""Fence a fixture child and its descendants to one Linux x86_64 TCP port."""

import array
import ctypes as c
import errno
import fcntl
import os
import platform
import socket
import struct
import subprocess
import sys
import threading

LIBC = c.CDLL(None, use_errno=True)


def checked(result):
    if result == -1:
        error = c.get_errno()
        raise OSError(error, os.strerror(error))
    return result


def restrict_tcp(port):
    # Landlock ABI 4 introduced TCP bind and connect rules.
    create, add, restrict = 444, 445, 446
    if LIBC.syscall(create, 0, 0, 1) < 4:
        raise RuntimeError("the loopback fence requires Landlock ABI 4")
    bind, connect = 1, 2
    access = (c.c_uint64 * 2)(0, bind | connect)
    rule = (c.c_uint64 * 2)(connect, port)
    rules = checked(LIBC.syscall(create, c.byref(access), c.sizeof(access), 0))
    try:
        checked(LIBC.syscall(add, rules, 2, c.byref(rule), 0))  # RULE_NET_PORT
        checked(LIBC.syscall(restrict, rules, 0))
    finally:
        os.close(rules)


class Filter(c.Structure):
    _fields_ = [("op", c.c_ushort), ("yes", c.c_ubyte), ("no", c.c_ubyte),
                ("value", c.c_uint)]


class Program(c.Structure):
    _fields_ = [("length", c.c_ushort), ("filters", c.POINTER(Filter))]


def install_filter(port):
    if sys.platform != "linux" or platform.machine() != "x86_64":
        raise RuntimeError("the loopback fence requires Linux x86_64")
    checked(LIBC.prctl(38, 1, 0, 0, 0))  # PR_SET_NO_NEW_PRIVS
    restrict_tcp(port)

    load, equal, ge, mask, ret = 0x20, 0x15, 0x35, 0x54, 0x06
    allow, deny, notify = 0x7FFF0000, 0x00050000 | errno.EPERM, 0x7FC00000
    instructions = [
        (load, 0, 0, 4),  # seccomp_data.arch
        (equal, 1, 0, 0xC000003E),  # AUDIT_ARCH_X86_64
        (ret, 0, 0, deny),
        (load, 0, 0, 0),  # seccomp_data.nr
        (ge, 0, 1, 0x40000000),  # Reject the x32 ABI.
        (ret, 0, 0, deny),
    ]
    for number in (49, 101, 425, 426, 427, 438):
        # bind, ptrace, io_uring_*, pidfd_getfd
        instructions.extend([(equal, 0, 1, number), (ret, 0, 0, deny)])
    instructions.extend([
        (equal, 0, 1, 41),  # socket
        (ret, 0, 0, notify),
        (equal, 0, 8, 53),  # socketpair, used for subprocess pipes
        (load, 0, 0, 16),
        (equal, 1, 0, socket.AF_UNIX),
        (ret, 0, 0, deny),
        (load, 0, 0, 24),
        (mask, 0, 0, 0xF),
        (equal, 1, 0, socket.SOCK_STREAM),
        (ret, 0, 0, deny),
        (ret, 0, 0, allow),
        (equal, 1, 0, 54),  # setsockopt
        (ret, 0, 0, allow),
        (load, 0, 0, 24),  # level
        (equal, 1, 0, socket.SOL_SOCKET),
        (ret, 0, 0, allow),
        (load, 0, 0, 32),  # optname
        (equal, 1, 0, socket.SO_BINDTODEVICE),
        (equal, 0, 1, 62),  # SO_BINDTOIFINDEX
        (ret, 0, 0, deny),
        (ret, 0, 0, allow),
    ])
    filters = (Filter * len(instructions))(*(Filter(*row) for row in instructions))
    program = Program(len(filters), filters)
    return checked(LIBC.syscall(317, 1, 8, c.byref(program)))  # SET_MODE_FILTER, NEW_LISTENER


class Fence:
    """Supply only TCP sockets bound to lo. Landlock guards the destination port."""

    def __init__(self, port):
        self.port = port
        self.listener = None

    def spawn(self, argv, **kwargs):
        parent, child = socket.socketpair()
        with parent, child:
            process = subprocess.Popen(
                [sys.executable, __file__, str(child.fileno()), str(self.port), *argv],
                pass_fds=(child.fileno(),), start_new_session=True, **kwargs,
            )
            child.close()
            try:
                parent.settimeout(5)
                fds = array.array("i")
                _, control, _, _ = parent.recvmsg(1, socket.CMSG_SPACE(fds.itemsize))
                if not control or control[0][:2] != (socket.SOL_SOCKET, socket.SCM_RIGHTS):
                    raise RuntimeError("loopback fence did not start")
                fds.frombytes(control[0][2])
                self.listener, = fds
                self.thread = threading.Thread(target=self._serve, daemon=True)
                self.thread.start()
            except BaseException:
                process.kill()
                process.wait()
                raise
        return process

    def _serve(self):
        # Linux SECCOMP_IOCTL_NOTIF_RECV.
        while True:
            request = bytearray(80)
            try:
                fcntl.ioctl(self.listener, 0xC0502100, request, True)
                ident, = struct.unpack_from("=Q", request)
                family, kind, protocol = struct.unpack_from("=QQQ", request, 32)
                self._socket(ident, family, kind, protocol)
            except OSError as error:
                if error.errno not in (errno.ENOENT, errno.EINTR):
                    return

    def _socket(self, ident, family, kind, protocol):
        flags = socket.SOCK_NONBLOCK | socket.SOCK_CLOEXEC
        if (family in (socket.AF_INET, socket.AF_INET6)
                and kind & ~flags == socket.SOCK_STREAM
                and protocol in (0, socket.IPPROTO_TCP)):
            with socket.socket(family, kind, protocol) as stream:
                stream.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, b"lo")
                cloexec = os.O_CLOEXEC if kind & socket.SOCK_CLOEXEC else 0
                # ADDFD_FLAG_SEND injects the confined socket and returns its fd.
                request = struct.pack("=QIIII", ident, 2, stream.fileno(), 0, cloexec)
                fcntl.ioctl(self.listener, 0x40182103, request)
            return
        response = struct.pack("=QqiI", ident, 0, -errno.EPERM, 0)
        fcntl.ioctl(self.listener, 0xC0182101, response)

    def close(self):
        os.close(self.listener)
        self.thread.join(timeout=1)


if __name__ == "__main__":
    channel = socket.socket(fileno=int(sys.argv[1]))
    listener = install_filter(int(sys.argv[2]))
    channel.sendmsg([b"L"], [(socket.SOL_SOCKET, socket.SCM_RIGHTS,
                             array.array("i", [listener]))])
    channel.close()
    os.close(listener)
    os.execvp(sys.argv[3], sys.argv[3:])
