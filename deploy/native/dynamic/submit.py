#!/usr/bin/python3 -I
"""Unprivileged ORG_PROVISIONER. No arguments, credentials or diagnostic output."""
import socket
import sys


def submit():
    data = sys.stdin.buffer.read(4097)
    if not 0 < len(data) <= 4096:
        return False
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(160)
        sock.connect('/run/cdrop-provision.sock')
        sock.sendall(data)
        sock.shutdown(socket.SHUT_WR)
        with sock.makefile('rb') as reply:
            return reply.read(4) == b'OK\n'


if __name__ == '__main__':
    try:
        sys.exit(0 if submit() else 1)
    except OSError:
        sys.exit(1)
