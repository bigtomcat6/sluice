"""Owned socketpairs/regular files only; no actor, inspector or native process."""
import array
import fcntl
import os
from pathlib import Path
import socket
import struct
import tempfile
import unittest
from unittest import mock
from scripts.release import live_core_upgrade as live


class TransportTests(unittest.TestCase):
    def pair(self):
        a,b=socket.socketpair();self.addCleanup(a.close);self.addCleanup(b.close)
        a.settimeout(.1);b.settimeout(.1)
        return a,b
    def file(self,mode=os.O_RDONLY):
        t=tempfile.TemporaryDirectory();self.addCleanup(t.cleanup)
        path=Path(t.name)/'snapshot';path.write_bytes(b'x'*32);path.chmod(0o600)
        fd=os.open(path,mode|os.O_CLOEXEC);self.addCleanup(os.close,fd)
        return fd
    def test_one_readonly_snapshot_fd_received_cloexec_and_hash_bound(self):
        a,b=self.pair();fd=self.file()
        live.send_frame(a,b'{}',[fd]);a.shutdown(socket.SHUT_WR)
        raw,fds=live.receive_frame(b)
        try:
            self.assertEqual(raw,b'{}');self.assertEqual(len(fds),1)
            self.assertTrue(fcntl.fcntl(fds[0],fcntl.F_GETFD)&fcntl.FD_CLOEXEC)
            self.assertEqual(live.read_snapshot(fds[0],32,live.digest(b'x'*32)),b'x'*32)
            with self.assertRaises(live.FixtureError):live.read_snapshot(fds[0],32,'a'*64)
        finally:
            for item in fds:os.close(item)
    def test_access_type_size_and_exact_fd_count_refused(self):
        for mode in (os.O_WRONLY,os.O_RDWR):
            fd=self.file(mode)
            with self.assertRaises(live.FixtureError):live.read_snapshot(fd,32,live.digest(b'x'*32))
        fd=self.file()
        with self.assertRaises(live.FixtureError):live.read_snapshot(fd,31,live.digest(b'x'*32))
        a,b=self.pair();live.send_frame(a,b'{}',[fd,fd]);a.shutdown(socket.SHUT_WR)
        with self.assertRaises(live.FixtureError):live.receive_frame(b)
        r,w=os.pipe();self.addCleanup(os.close,r);self.addCleanup(os.close,w)
        with self.assertRaises(live.FixtureError):live.read_snapshot(r,32,live.digest(b'x'*32))
    def test_truncated_oversized_extra_bytes_and_ancillary_refused(self):
        for data in (struct.pack('!I',3)+b'{}',struct.pack('!I',65537),struct.pack('!I',2)+b'{}x'):
            a,b=self.pair();a.sendall(data);a.shutdown(socket.SHUT_WR)
            with self.assertRaises(live.FixtureError):live.receive_frame(b)
        a,b=self.pair();fd=self.file()
        a.sendmsg([struct.pack('!I',2)],[(socket.SOL_SOCKET,socket.SCM_RIGHTS,array.array('i',[fd]*12))]);a.sendall(b'{}');a.shutdown(socket.SHUT_WR)
        with self.assertRaises(live.FixtureError):live.receive_frame(b)

    def test_all_received_descriptors_closed_on_count_and_truncation_rejection(self):
        for truncated in (False,True):
            original=self.file();incoming=[os.dup(original) for _ in range(2 if not truncated else 8)]
            class Connection:
                def recvmsg(self,*_):
                    return struct.pack('!I',2),[(socket.SOL_SOCKET,socket.SCM_RIGHTS,array.array('i',incoming).tobytes())],socket.MSG_CTRUNC if truncated else 0,None
            closed=[];close=os.close
            def record(fd):closed.append(fd);close(fd)
            with mock.patch.object(live.os,'close',side_effect=record):
                with self.assertRaises(live.FixtureError):live.receive_frame(Connection())
            self.assertEqual(closed,incoming)
            for fd in incoming:
                with self.assertRaises(OSError):fcntl.fcntl(fd,fcntl.F_GETFD)
    def test_inheritable_snapshot_refuses_before_read(self):
        fd=self.file();os.set_inheritable(fd,True)
        try:
            with self.assertRaises(live.FixtureError):live.read_snapshot(fd,32,live.digest(b'x'*32))
        finally:os.set_inheritable(fd,False)
