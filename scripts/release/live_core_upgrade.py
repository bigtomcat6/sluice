"""Canonical private native lifecycle preflight (no install/sign/download path).

The guardian owns its direct Popen handles. JSON, a pipe header or a future
descendant's self-report never transfers an OS process handle or creates custody.
The public entry accepts only same-source debug/tag fixture artifacts. It never
converts an ordinary signed App into a fixture or produces formal pair evidence.
"""
from __future__ import annotations

from dataclasses import dataclass, field
import _posixshmem
import array
import ctypes
import errno
import fcntl
import hashlib
import json
import os
from pathlib import Path
import plistlib
import re
import signal
import socket
import stat
import struct
import subprocess
import threading
import time
import uuid
import sqlite3

from scripts.release import lifecycle_fixed_descriptors as fixed

MODE = 'lifecyclefixture'
IDENTIFIER = 'local.sluice.gui.lifecycle-fixture'
LIMIT = 64 * 1024
SERVICES = ('com.apple.cfprefsd.daemon', 'com.apple.cfprefsd.daemon.system',
            'com.apple.cfprefsd.agent')
PARAMETERS = {'schema_version', 'nonce', 'writable_root', 'control_root',
              'synthetic_shm', 'data_endpoint', 'control_endpoint', 'fake_endpoint'}
NATIVE = {'schema_version', 'kind', 'test', 'build_mode', 'binding_sha256',
          'nonce', 'app', 'gui_sha256', 'source_tree_sha256', 'child_policy_sha256',
          'child_policy_parameters_sha256', 'parent_controls_sha256', 'gui_instance',
          'exit_fd', 'exit_device', 'exit_inode', 'entry'}
FIXTURE_SOURCE = {'schema_version', 'kind', 'test', 'build_mode', 'binding_sha256',
                  'version', 'source_commit', 'source_tree_sha256', 'source_dirty',
                  'build_stamp', 'router_sha256', 'router_code_sha256', 'gui_sha256',
                  'contract_sha256', 'pairing_sha256'}
PARENT_CONTROLS = {'schema_version','test','nonce','outer_root','outer_device','outer_inode',
                   'control_device','control_inode','uid','shm_device','shm_inode',
                   'bootstrap','shm','outside','inside','requested_policy_sha256',
                   'requested_parameters_sha256'}

# The candidate is deliberately fixed. Parameters are passed to sandbox-exec,
# never interpolated into executable SBPL. This has NOT established enforcement.
POLICY = b'''(version 1)
(allow default)
(deny network*)
(allow network-inbound (local ip (param "DATA_ENDPOINT"))
  (local ip (param "CONTROL_ENDPOINT")))
(allow network-outbound (remote ip (param "DATA_ENDPOINT"))
  (remote ip (param "CONTROL_ENDPOINT"))
  (remote ip (param "FAKE_ENDPOINT")))
(allow network* (local unix-socket) (remote unix-socket))
(deny user-preference*)
(deny mach-lookup
  (global-name "com.apple.cfprefsd.daemon")
  (global-name "com.apple.cfprefsd.daemon.system")
  (global-name "com.apple.cfprefsd.agent")
  (local-name "com.apple.cfprefsd.agent"))
(deny ipc-posix-shm* (ipc-posix-name-prefix "apple.cfprefs.")
  (ipc-posix-name (param "SYNTHETIC_SHM")))
(deny file-write* (require-not (subpath (param "WRITABLE_ROOT"))))
(deny file-read-data
  (require-all (require-not (subpath (param "WRITABLE_ROOT")))
    (regex #"(^|/)(Preferences|Saved Application State)(/|$)")))
'''


class FixtureError(Exception):
    pass


def decode(raw, fields, nullable=()):
    """Bounded, strict objects, recursively rejecting duplicates and nulls."""
    def pairs(items):
        result = {}
        for key, value in items:
            if key in result or value is None and key not in nullable:
                raise FixtureError('duplicate_or_null')
            result[key] = value
        return result
    try:
        if not isinstance(raw, bytes) or not 0 < len(raw) <= LIMIT:
            raise FixtureError('object_size')
        result = json.loads(raw, object_pairs_hook=pairs,
                            parse_constant=lambda _: fail('nonfinite_json'))
        if not isinstance(result, dict) or set(result) != set(fields):
            raise FixtureError('object_fields')
        return result
    except (ValueError, UnicodeError, RecursionError) as error:
        raise FixtureError('object_invalid') from error


def fail(code):
    raise FixtureError(code)


def encoded(value):
    return (json.dumps(value, sort_keys=True, separators=(',', ':'),
                       ensure_ascii=False, allow_nan=False) + '\n').encode()


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def hex_value(value, length):
    return isinstance(value, str) and re.fullmatch('[0-9a-f]{'+str(length)+'}', value) is not None


def canonical_path(value):
    if not isinstance(value, str) or not value.startswith('/') or '\0' in value:
        fail('path_invalid')
    if str(Path(value)) != value or '..' in Path(value).parts or any(ord(c) < 32 for c in value):
        fail('path_noncanonical')
    return Path(value)


def validate_parameters(value):
    value = decode(encoded(value), PARAMETERS)
    if type(value['schema_version']) is not int or value['schema_version'] != 1 or not hex_value(value['nonce'], 32):
        fail('parameters_identity')
    root = canonical_path(value['writable_root'])
    if canonical_path(value['control_root']) != root.parent / 'controls' or root.name != 'trial':
        fail('parameters_root')
    if value['synthetic_shm'] != '/mrt12'+value['nonce'][:8]:
        fail('parameters_shm')
    endpoints = [value[k] for k in ('data_endpoint', 'control_endpoint', 'fake_endpoint')]
    if len(set(endpoints)) != 3 or any(not isinstance(x, str) or
            not re.fullmatch(r'127\.0\.0\.1:[1-9][0-9]{3,4}', x) or
            not 1024 <= int(x.split(':')[1]) <= 65535 for x in endpoints):
        fail('parameters_endpoints')
    return value


def sandbox_defines(parameters):
    # Seatbelt only accepts the IPv4 loopback filter spelled localhost:port.
    command = []
    for key in ('writable_root', 'synthetic_shm', 'data_endpoint', 'control_endpoint', 'fake_endpoint'):
        value = parameters[key]
        if key.endswith('_endpoint'):
            value = 'localhost:'+value.split(':')[1]
        command.extend(['-D', key.upper()+'='+value])
    return command


def parent_bootstrap_positive(codes):
    # macOS 26 registers no cfprefsd.daemon.system (BOOTSTRAP_UNKNOWN_SERVICE, 1102).
    # Only that one service may be absent; the other two remain positive controls.
    return isinstance(codes, list) and len(codes) == 3 and codes[0] == 0 and codes[2] == 0 and codes[1] in (0, 1102)


def containment_pass(parent, child):
    # EACCES and EPERM remain separate raw results in receipts. Neither missing
    # resources nor unknown bootstrap services demonstrate a policy denial: a
    # service the parent could reach must be denied, one it could not reach is
    # no control and must not become reachable from the child.
    expected = [[1100] if code == 0 else [1100, 1102] for code in parent.get('bootstrap') or []]
    codes = child.get('bootstrap')
    return (parent_bootstrap_positive(parent.get('bootstrap')) and parent.get('shm') == 0
            and parent.get('outside') == 0 and parent.get('inside') == 0
            and isinstance(codes, list) and len(codes) == 3 and all(code in allowed for code, allowed in zip(codes, expected))
            and child.get('shm') in (errno.EACCES, errno.EPERM)
            and child.get('outside') in (errno.EACCES, errno.EPERM)
            and child.get('inside') == 0)


def cleanup_decision(intent, original, current):
    if not intent.get('started') or not original or not original.get('complete'):
        return 'preserve'
    if current is None:
        return 'absent'
    keys = ('pid', 'birth', 'uid', 'ppid', 'pgid')
    if any(key not in original or current.get(key) != original[key] for key in keys):
        return 'preserve'
    if current.get('zombie'):
        # Original creation was complete BEFORE any wait. Joining that retained
        # direct child needs no fabricated current mapped-image fact or signal.
        return 'join'
    if any(current.get(key) != original.get(key) for key in ('executable','raw_sha256')):
        return 'preserve'
    return 'signal'


class Notifications:
    def __init__(self, nonce, instance, raw_hash):
        if not hex_value(nonce, 32) or not hex_value(instance, 32) or not hex_value(raw_hash, 64):
            fail('channel_identity')
        self.header = f'MRT12:{nonce}:{instance}:{raw_hash}\n'.encode()
        self.pending = b''
        self.authenticated = False
        self.events = set()
        self.lost = False
        self.exited = False

    def feed(self, raw):
        if not isinstance(raw, bytes) or len(self.pending) + len(raw) > 4096:
            fail('channel_size')
        self.pending += raw
        if not self.authenticated:
            if not self.header.startswith(self.pending) and not self.pending.startswith(self.header):
                fail('channel_header')
            if len(self.pending) < len(self.header):
                return
            self.pending = self.pending[len(self.header):]
            self.authenticated = True
        while len(self.pending) >= 2:
            event, lost = self.pending[:2]
            self.pending = self.pending[2:]
            if event not in b'QRE' or not ord('0') <= lost <= ord('7') or event in self.events:
                fail('channel_event')
            self.events.add(event)
            self.lost |= lost != ord('0')
        # E is a notification only. Popen.wait is independent exit evidence.

    def eof(self):
        self.lost |= not self.authenticated or bool(self.pending) or ord('E') not in self.events


def file_identity(info):
    return {'device': info.st_dev, 'inode': info.st_ino, 'uid': info.st_uid,
            'mode': stat.S_IMODE(info.st_mode), 'size': info.st_size,
            'mtime_ns': info.st_mtime_ns, 'nlink': info.st_nlink}


def open_directory(path):
    """Resolve all components using original directory descriptors, no aliases."""
    fd = os.open('/', os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC)
    try:
        for part in canonical_path(str(path)).parts[1:]:
            before = os.stat(part, dir_fd=fd, follow_symlinks=False)
            if not stat.S_ISDIR(before.st_mode):
                fail('directory_alias')
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=fd)
            after = os.fstat(child)
            if (before.st_dev,before.st_ino) != (after.st_dev,after.st_ino):
                os.close(child)
                fail('directory_changed')
            os.close(fd); fd = child
        return fd
    except Exception:
        os.close(fd)
        raise


class OwnedRoot:
    """Exclusive tree and retained original descriptors; never adopts a tree."""
    def __init__(self, path, nonce):
        self.path = canonical_path(str(path))
        if not hex_value(nonce, 32):
            fail('root_nonce')
        self.nonce = nonce
        parent = open_directory(self.path.parent)
        try:
            self.parent_identity = file_identity(os.fstat(parent))
            os.mkdir(self.path.name, mode=0o700, dir_fd=parent)  # exclusive
            self.fd = os.open(self.path.name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=parent)
        finally:
            os.close(parent)
        self.original = file_identity(os.fstat(self.fd))
        self.directories = {'.': self.fd}
        self.files = {}
        self.child_slots = {}
        self.deleted = False
        self.write('.owner.json', encoded({'schema_version': 1, 'nonce': nonce,
                   'root': str(self.path), 'device': self.original['device'],
                   'inode': self.original['inode'], 'uid': self.original['uid']}))

    def revalidate(self):
        if self.deleted:
            fail('root_deleted')
        current = open_directory(self.path)
        try:
            now = os.fstat(current)
        finally:
            os.close(current)
        held = os.fstat(self.fd)
        if not stat.S_ISDIR(now.st_mode) or now.st_uid != os.getuid() or stat.S_IMODE(now.st_mode) != 0o700 or (
                now.st_dev, now.st_ino) != (held.st_dev, held.st_ino) or (
                now.st_dev, now.st_ino) != (self.original['device'], self.original['inode']):
            fail('root_replaced')
        raw = self.read('.owner.json')
        if decode(raw, {'schema_version', 'nonce', 'root', 'device', 'inode', 'uid'}) != {
                'schema_version': 1, 'nonce': self.nonce, 'root': str(self.path),
                'device': held.st_dev, 'inode': held.st_ino, 'uid': held.st_uid}:
            fail('root_marker')

    def parts(self, name):
        p = Path(name)
        if p.is_absolute() or str(p) != name or name in ('', '.') or '..' in p.parts:
            fail('relative_path')
        parent = str(p.parent)
        if parent not in self.directories:
            fail('unowned_parent')
        fd = self.directories[parent]
        current = open_directory(self.path / parent)
        try:
            st = os.fstat(current)
        finally:
            os.close(current)
        held = os.fstat(fd)
        if (st.st_dev, st.st_ino) != (held.st_dev, held.st_ino) or not stat.S_ISDIR(st.st_mode):
            fail('parent_replaced')
        return fd, p.name

    def mkdir(self, name):
        parent, leaf = self.parts(name)
        os.mkdir(leaf, mode=0o700, dir_fd=parent)
        self.directories[name] = os.open(leaf, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=parent)

    def write(self, name, raw, executable=False):
        parent, leaf = self.parts(name)
        if not isinstance(raw, bytes) or len(raw) > 256 * 1024 * 1024:
            fail('file_size')
        fd = os.open(leaf, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_CLOEXEC,
                     0o700 if executable else 0o600, dir_fd=parent)
        try:
            with os.fdopen(fd, 'wb', closefd=False) as stream:
                stream.write(raw)
                stream.flush()
                os.fsync(fd)
            self.files[name] = (file_identity(os.fstat(fd)), digest(raw))
        finally:
            os.close(fd)

    def read(self, name):
        parent, leaf = self.parts(name)
        fd = os.open(leaf, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=parent)
        try:
            before = os.fstat(fd)
            if not stat.S_ISREG(before.st_mode) or before.st_uid != os.getuid() or before.st_nlink != 1 or stat.S_IMODE(before.st_mode) not in (0o600, 0o700) or before.st_size > 256 * 1024 * 1024:
                fail('file_identity')
            raw = bytearray()
            while True:
                part = os.read(fd, 1024 * 1024)
                if not part:
                    break
                raw.extend(part)
                if len(raw) > before.st_size:
                    fail('file_grew')
            entry = os.stat(leaf, dir_fd=parent, follow_symlinks=False)
            if file_identity(before) != file_identity(os.fstat(fd)) or file_identity(before) != file_identity(entry):
                fail('file_changed')
            if name in self.files and self.files[name] != (file_identity(before), digest(raw)):
                fail('file_replaced')
            return bytes(raw)
        finally:
            os.close(fd)

    def remove(self, resolved):
        self.revalidate()
        if not resolved:
            fail('root_unresolved')
        actual = {str(p.relative_to(self.path)) for p in self.path.rglob('*')}
        if actual != set(self.files) | (set(self.directories) - {'.'}):
            fail('root_unknown_entry')
        # Validate every retained directory and immutable file before deleting.
        for name in self.directories:
            if name != '.':
                self.parts(name + '/placeholder')
        for name in self.files:
            self.read(name)
        for name in sorted(self.files, key=lambda n: len(Path(n).parts), reverse=True):
            self.read(name)
            parent, leaf = self.parts(name)
            os.unlink(leaf, dir_fd=parent)
        for name in sorted(set(self.directories) - {'.'}, key=lambda n: len(Path(n).parts), reverse=True):
            parent, leaf = self.parts(name)
            os.rmdir(leaf, dir_fd=parent)
            os.close(self.directories[name])
        if (os.stat(self.path, follow_symlinks=False).st_dev, os.stat(self.path, follow_symlinks=False).st_ino) != (self.original['device'], self.original['inode']):
            fail('root_replaced')
        parent = open_directory(self.path.parent)
        try:
            now = file_identity(os.fstat(parent))
            if any(now[k] != self.parent_identity[k] for k in ('device','inode','uid','mode')):
                fail('root_parent_changed')
            os.rmdir(self.path.name, dir_fd=parent)
        finally:
            os.close(parent)
        os.close(self.fd)
        self.deleted = True

    def prearm_child_slot(self, name):
        parent, leaf = self.parts(name)
        try:
            os.stat(leaf, dir_fd=parent, follow_symlinks=False)
        except FileNotFoundError:
            self.child_slots[name] = file_identity(os.fstat(parent))
            return
        fail('child_slot_exists')

    def accept_child_slot(self, name, created):
        # Only the receipt consumer calls this, after original exec+exit proof.
        self.revalidate()
        if name not in self.child_slots:
            fail('child_slot_not_prearmed')
        parent, leaf = self.parts(name)
        if any(file_identity(os.fstat(parent))[k] != self.child_slots[name][k]
               for k in ('device','inode','uid','mode')):
            fail('child_slot_parent_changed')
        created = decode(encoded(created), {'device','inode','uid','mode','nlink','size'})
        if any(type(v) is not int for v in created.values()) or created['uid'] != os.getuid() or created['mode'] != 0o600 or created['nlink'] != 1 or created['size'] != 0:
            fail('child_creation_identity')
        fd = os.open(leaf, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC, dir_fd=parent)
        try:
            current = file_identity(os.fstat(fd))
            if not stat.S_ISREG(os.fstat(fd).st_mode) or any(current[k] != value for k,value in created.items()) or os.read(fd, 1) != b'' or current != file_identity(os.stat(leaf,dir_fd=parent,follow_symlinks=False)) or current != file_identity(os.fstat(fd)):
                fail('child_creation_changed')
            self.files[name] = (current, digest(b''))
        finally:
            os.close(fd)
        del self.child_slots[name]


def read_artifact(path):
    """Read a supplied built artifact, not executable output or a script."""
    path = canonical_path(str(path))
    current = Path('/')
    for part in path.parts[1:]:
        current /= part
        if stat.S_ISLNK(current.lstat().st_mode):
            fail('artifact_symlink')
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_NONBLOCK)
    try:
        before = file_identity(os.fstat(fd))
        if not stat.S_ISREG(os.fstat(fd).st_mode) or before['nlink'] != 1 or not 0 < before['size'] <= 256*1024*1024:
            fail('artifact_type')
        with os.fdopen(fd, 'rb', closefd=False) as stream:
            raw = stream.read(256*1024*1024+1)
        if before != file_identity(os.fstat(fd)) or before != file_identity(path.lstat()):
            fail('artifact_changed')
        return raw
    finally:
        os.close(fd)


def macho_sections(raw):
    if len(raw) < 32 or struct.unpack_from('<II', raw) != (0xfeedfacf, 0x100000c):
        fail('artifact_not_arm64_macho')
    count, size = struct.unpack_from('<II', raw, 16)
    if count > 1024 or size > LIMIT or 32 + size > len(raw):
        fail('macho_commands')
    pos, result = 32, {}
    for _ in range(count):
        if pos + 8 > 32 + size:
            fail('macho_command')
        kind, length = struct.unpack_from('<II', raw, pos)
        if length < 8 or pos + length > 32 + size:
            fail('macho_command')
        if kind == 0x1d:
            if length != 16 or b'LC_CODE_SIGNATURE' in result:
                fail('macho_signature_command')
            offset2,length2 = struct.unpack_from('<II',raw,pos+8)
            if not length2 or offset2 < 32+size or offset2+length2 > len(raw):
                fail('macho_signature_bounds')
            result[b'LC_CODE_SIGNATURE'] = raw[offset2:offset2+length2]
        if kind == 0x19:
            if length < 72:
                fail('macho_segment')
            sections = struct.unpack_from('<I', raw, pos + 64)[0]
            if sections > (length - 72)//80:
                fail('macho_sections')
            for index in range(sections):
                offset = pos + 72 + 80*index
                name = raw[offset:offset+16].rstrip(b'\0')
                length2, offset2 = struct.unpack_from('<QI', raw, offset+40)
                if name in (b'__go_buildinfo', b'__mrt12facts'):
                    if offset2 + length2 > len(raw):
                        fail('macho_section_bounds')
                    if name == b'__mrt12facts' and (raw[pos+8:pos+24].rstrip(b'\0') != b'__DATA_CONST' or raw[offset+16:offset+32].rstrip(b'\0') != b'__DATA_CONST'):
                        fail('gui_stamp_segment')
                    if name in result:
                        fail('duplicate_buildinfo')
                    result[name] = raw[offset2:offset2+length2]
        pos += length
    if pos != 32 + size:
        fail('macho_trailing_commands')
    return result


def go_facts(raw):
    section = macho_sections(raw).get(b'__go_buildinfo', b'')
    if not 32 <= len(section) <= LIMIT or section[:16] != b'\xff Go buildinf:\x08\x02':
        fail('go_buildinfo')
    pos = 32
    def string():
        nonlocal pos
        size = 0
        for i in range(10):
            if pos >= len(section):
                fail('go_varint')
            value = section[pos]; pos += 1
            if i == 9 and value > 1:
                fail('go_varint')
            size |= (value & 127) << (i*7)
            if value < 128:
                break
        else:
            fail('go_varint')
        if pos + size > len(section):
            fail('go_string')
        value = section[pos:pos+size]; pos += size
        return value
    compiler, framed = string(), string()
    if not compiler or len(framed) < 33 or framed[-17] != 10:
        fail('go_frame')
    result = {}
    try:
        for line in framed[16:-16].decode().splitlines():
            if line.startswith('path\t'):
                key, value = 'path', line[5:]
            elif line.startswith('build\t') and '=' in line:
                key, value = line[6:].split('=', 1)
            else:
                continue
            if key in result:
                fail('go_duplicate_fact')
            result[key] = value
    except UnicodeError as error:
        raise FixtureError('go_utf8') from error
    return result


def compiled_identity(gui, router):
    """Positive discriminator for our known compiler outputs, no rewrite claim."""
    section = macho_sections(gui).get(b'__mrt12facts', b'')
    marker = b'MRT12_GUI_FACTS_V1\0'
    if len(section) != 512 or not section.startswith(marker) or gui.count(marker) != 1:
        fail('gui_static_facts')
    fields = section[len(marker):].split(b'\0', 3)
    if len(fields) != 4 or any(fields[3]):
        fail('gui_stamp_framing')
    facts = fields[:3]
    try:
        version, commit, source = [x.decode('ascii') for x in facts]
    except (ValueError, UnicodeError) as error:
        raise FixtureError('gui_static_facts') from error
    from scripts.release.contract import parse_identity, ReleaseError
    try:
        parse_identity(version, commit)
    except ReleaseError as error:
        raise FixtureError('compiled_release_identity') from error
    if not hex_value(source, 64):
        fail('compiled_source')
    go = go_facts(router)
    flags = go.get('-ldflags', '')
    if flags.startswith('"'):
        try:
            flags = json.loads(flags)
        except ValueError as error:
            raise FixtureError('go_flags') from error
    if not isinstance(flags, str) or any(c in flags for c in "'\"\\"):
        fail('go_flags')
    words, assignments, index = flags.split(), {}, 0
    while index < len(words):
        word = words[index]; index += 1
        if word == '-X':
            if index == len(words):
                fail('go_flags')
            word = words[index]; index += 1
        elif word.startswith('-X='):
            word = word[3:]
        else:
            continue
        if '=' not in word:
            fail('go_flags')
        key, value = word.split('=', 1)
        if not key or not value or key in assignments:
            fail('go_flags')
        assignments[key] = value
    modules = {'sluice/cmd/sluice': 'sluice',
               'model-router/cmd/model-router': 'model-router',
               'model-router/cmd/router': 'model-router',
               'local-llm-router/cmd/router': 'local-llm-router'}
    module = modules.get(go.get('path'))
    expected = {module + '/internal/app.Version': version,
                module + '/internal/app.Commit': commit,
                module + '/internal/coreruntime.fixtureSourceSHA256': source} if module else {}
    if (module is None or
            MODE not in re.split(r'[,\s]+', go.get('-tags', '')) or
            go.get('vcs.revision') != commit or go.get('vcs.modified') != 'true' or
            any(assignments.get(k) != v for k, v in expected.items())):
        fail('compiled_identity_mismatch')
    return {'version': version, 'commit': commit, 'source_tree_sha256': source,
            'source_dirty': True, 'go_build_facts': go,
            'gui_sha256': digest(gui), 'router_sha256': digest(router)}


class NotificationPipe:
    def __init__(self, root, instance, raw_hash):
        self._read,self._write=fixed.OwnedFD.pipe()
        self.read_fd,self.write_fd=self._read.fd,self._write.fd
        os.set_blocking(self.read_fd, False)
        os.set_blocking(self.write_fd, False)
        os.set_inheritable(self.read_fd, False)
        os.set_inheritable(self.write_fd, False)
        self.identity = file_identity(os.fstat(self.write_fd))
        self.creator = os.getpid()
        self.observation = Notifications(root.nonce, instance, raw_hash)
        self.closed = False
        self.resolved = False

    def close(self):
        if not self.closed:
            self._read.close();self._write.close()
            self.closed = True
            self.resolved = True


class DarwinIdentity:
    """Public libproc.h / sys/proc_info.h, fixed direct PID queries only."""
    class BSD(ctypes.Structure):
        _fields_ = [(n, ctypes.c_uint32) for n in (
            'flags', 'status', 'xstatus', 'pid', 'ppid', 'uid', 'gid', 'ruid',
            'rgid', 'svuid', 'svgid', 'reserved')] + [
            ('comm', ctypes.c_char*16), ('name', ctypes.c_char*32)] + [
            (n, ctypes.c_uint32) for n in ('nfiles', 'pgid', 'pjobc', 'tdev', 'tpgid')] + [
            ('nice', ctypes.c_int32), ('start_sec', ctypes.c_uint64), ('start_usec', ctypes.c_uint64)]

    def __init__(self):
        self.lib = ctypes.CDLL('/usr/lib/libSystem.B.dylib', use_errno=True)
        self.lib.proc_pidinfo.argtypes = [ctypes.c_int, ctypes.c_int, ctypes.c_uint64, ctypes.c_void_p, ctypes.c_int]
        self.lib.proc_pidinfo.restype = ctypes.c_int
        self.lib.proc_pidpath.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_uint32]
        self.lib.proc_pidpath.restype = ctypes.c_int

    def observe(self, pid):
        if type(pid) is not int or pid <= 0:
            fail('pid_invalid')
        def bsd():
            info = self.BSD()
            ctypes.set_errno(0)
            count = self.lib.proc_pidinfo(pid, 3, 0, ctypes.byref(info), ctypes.sizeof(info))
            if count == 0 and ctypes.get_errno() == errno.ESRCH:
                return None
            if count != ctypes.sizeof(info) or info.pid != pid or info.start_sec == 0:
                fail('identity_incomplete')
            return info
        before = bsd()
        if before is None:
            return None
        if before.status == 5:
            return {'pid':pid,'birth':[before.start_sec,before.start_usec],
                    'uid':before.uid,'ppid':before.ppid,'pgid':before.pgid,
                    'zombie':True,'complete':False}
        path = ctypes.create_string_buffer(4096)
        if self.lib.proc_pidpath(pid, path, len(path)) <= 0:
            after = bsd()
            if after is not None and after.status == 5 and (before.start_sec,before.start_usec)==(after.start_sec,after.start_usec):
                return {'pid':pid,'birth':[after.start_sec,after.start_usec],
                        'uid':after.uid,'ppid':after.ppid,'pgid':after.pgid,
                        'zombie':True,'complete':False}
            fail('identity_path_incomplete')
        executable = path.value.decode()
        raw_hash = digest(read_artifact(executable))
        after = bsd()
        keys = ('pid', 'ppid', 'uid', 'pgid', 'start_sec', 'start_usec')
        if after is None or any(getattr(before, k) != getattr(after, k) for k in keys):
            fail('identity_changed')
        second_path = ctypes.create_string_buffer(4096)
        if self.lib.proc_pidpath(pid,second_path,len(second_path)) <= 0 or second_path.value != path.value:
            fail('identity_exec_changed')
        return {'pid': pid, 'birth': [before.start_sec, before.start_usec],
                'uid': before.uid, 'ppid': before.ppid, 'pgid': before.pgid,
                'executable': executable, 'raw_sha256': raw_hash,
                'zombie': before.status == 5, 'complete': before.status != 5,
                'process_state': before.status}


@dataclass
class Launch:
    launch_id: str
    role: str
    plan: dict
    started: bool = False
    handle: object = None
    original: dict | None = None
    exec_observed: dict | None = None
    resolved: bool = False
    error: str | None = None
    exit_status: int | None = None
    _owner: object = field(default=None, repr=False, compare=False)
    fixed_stdio: object = field(default=None, repr=False, compare=False)


class SuspendedTool:
    """Direct successful posix_spawn ticket, never reconstructed from a PID."""
    def __init__(self, pid, authority):
        self.pid=pid;self._authority=authority;self._creator=os.getpid();self.returncode=None
    def wait(self, timeout):
        deadline=time.monotonic()+timeout
        while True:
            if self.returncode is not None:return self.returncode
            found,status=os.waitpid(self.pid,os.WNOHANG)
            if found==self.pid:
                self.returncode=os.waitstatus_to_exitcode(status);return self.returncode
            if time.monotonic()>=deadline:raise subprocess.TimeoutExpired('fixed_codesign',timeout)
            time.sleep(0.005)
    def send_signal(self, sig):
        if self._creator!=os.getpid() or sig not in (signal.SIGCONT,signal.SIGTERM,signal.SIGKILL):
            fail('inspection_handle_authority')
        os.kill(self.pid,sig)  # caller must first revalidate exact original identity


class SuspendedCodeSign:
    """Public Darwin spawn.h opaque API; only one fixed tool and argv exist."""
    def __init__(self):
        self.lib=ctypes.CDLL('/usr/lib/libSystem.B.dylib',use_errno=True)
        self._authority=object()
        pointer=ctypes.POINTER(ctypes.c_void_p)
        for name in ('posix_spawnattr_init','posix_spawnattr_destroy',
                     'posix_spawn_file_actions_init','posix_spawn_file_actions_destroy'):
            fn=getattr(self.lib,name);fn.argtypes=[pointer];fn.restype=ctypes.c_int
        self.lib.posix_spawnattr_setflags.argtypes=[pointer,ctypes.c_short]
        self.lib.posix_spawnattr_setpgroup.argtypes=[pointer,ctypes.c_int]
        self.lib.posix_spawn_file_actions_addopen.argtypes=[pointer,ctypes.c_int,ctypes.c_char_p,ctypes.c_int,ctypes.c_uint]
        self.lib.posix_spawn_file_actions_adddup2.argtypes=[pointer,ctypes.c_int,ctypes.c_int]
        self.lib.posix_spawn_file_actions_addchdir.argtypes=[pointer,ctypes.c_char_p]
        self.lib.posix_spawn.argtypes=[ctypes.POINTER(ctypes.c_int),ctypes.c_char_p,pointer,pointer,
                                      ctypes.POINTER(ctypes.c_char_p),ctypes.POINTER(ctypes.c_char_p)]
        for name in ('posix_spawnattr_setflags','posix_spawnattr_setpgroup',
                     'posix_spawn_file_actions_addopen','posix_spawn_file_actions_adddup2',
                     'posix_spawn_file_actions_addchdir','posix_spawn'):
            getattr(self.lib,name).restype=ctypes.c_int
    def tool_bytes(self):return read_artifact('/usr/bin/codesign')
    def start_suspended(self,payload,stdin,stdout,stderr,env):
        if set(env)!={'HOME','TMPDIR','PATH','LANG','GIT_OPTIONAL_LOCKS'} or env['HOME']!=str(payload.parent) or env['TMPDIR']!=str(payload.parent) or env['PATH']!='/usr/bin:/bin' or env['LANG']!='C' or env['GIT_OPTIONAL_LOCKS']!='0':
            fail('inspection_environment')
        attr=ctypes.c_void_p();actions=ctypes.c_void_p();attr_ready=actions_ready=False
        def checked(code):
            if code!=0:raise OSError(code,'fixed_posix_spawn_setup')
        try:
            checked(self.lib.posix_spawnattr_init(ctypes.byref(attr)));attr_ready=True
            checked(self.lib.posix_spawn_file_actions_init(ctypes.byref(actions)));actions_ready=True
            # public sys/spawn.h: START_SUSPENDED|CLOEXEC_DEFAULT|SETPGROUP.
            checked(self.lib.posix_spawnattr_setflags(ctypes.byref(attr),0x0080|0x4000|0x0002))
            checked(self.lib.posix_spawnattr_setpgroup(ctypes.byref(attr),0))
            checked(self.lib.posix_spawn_file_actions_adddup2(ctypes.byref(actions),stdin,0))
            checked(self.lib.posix_spawn_file_actions_adddup2(ctypes.byref(actions),stdout,1))
            checked(self.lib.posix_spawn_file_actions_adddup2(ctypes.byref(actions),stderr,2))
            checked(self.lib.posix_spawn_file_actions_addchdir(ctypes.byref(actions),os.fsencode(payload.parent)))
            args=[b'/usr/bin/codesign',b'--remove-signature',os.fsencode(payload)]
            argv=(ctypes.c_char_p*4)(*args,None)
            values=[(key+'='+value).encode() for key,value in sorted(env.items())]
            envp=(ctypes.c_char_p*(len(values)+1))(*values,None);pid=ctypes.c_int()
            # POSIX return value is an error number, not errno; nonzero creates
            # no child. Successful return is the original creation authority.
            checked(self.lib.posix_spawn(ctypes.byref(pid),args[0],ctypes.byref(actions),ctypes.byref(attr),argv,envp))
            return SuspendedTool(pid.value,self._authority)
        finally:
            if actions_ready:self.lib.posix_spawn_file_actions_destroy(ctypes.byref(actions))
            if attr_ready:self.lib.posix_spawnattr_destroy(ctypes.byref(attr))
    def resume(self,handle):
        if not isinstance(handle,SuspendedTool) or handle._authority is not self._authority:
            fail('inspection_handle_authority')
        handle.send_signal(signal.SIGCONT)
    def join(self,handle):
        if not isinstance(handle,SuspendedTool) or handle._authority is not self._authority:
            fail('inspection_handle_authority')
        return handle.wait(timeout=2)


class Guardian:
    """One outer ownership root; never searches for or adopts processes."""
    def __init__(self, root, observer=None, descriptor_snapshot=None):
        self.root = root
        self.observer = observer if observer is not None else DarwinIdentity()
        self.launches = []
        self.listeners = []
        self.controls = []
        self._failures = {}
        self._setup_failures = {}
        self._joined = {}
        self._gui_assessments = {}
        self._wire = None
        self._fixed_pending={}
        self._fd_attestor=fixed.FixedDescriptorAttestor(lambda pid:self.observer.observe(pid),descriptor_snapshot)
        self.parent = self.observer.observe(os.getpid())
        if not self.parent or not self.parent.get('complete'):
            fail('guardian_original_identity')

    def _runtime_identity(self,runtime):
        relative=str(Path(runtime).relative_to(self.root.path))
        if relative not in self.root.directories:fail('fixed_runtime_not_retained')
        return fixed.root_identity(runtime,self.root.directories[relative])

    def _inspection_context(self,raw,requesting_launch_id=None):
        # Already admitted bounded bootstrap comes before Describe/Source15.
        wire=self._wire
        if wire is None or not hex_value(wire.binding_sha256,64) or not hex_value(wire.source_sha256,64) or digest(raw) not in wire.artifacts:
            fail('inspection_admission_missing')
        relative=wire.runtime[0] if wire.runtime is not None else wire.bootstrap_runtime
        if relative is None:fail('inspection_runtime_unadmitted')
        binding=self.root.read(relative+'/.lifecycle-fixture.json')
        if digest(binding)!=wire.binding_sha256 or digest(self.root.read('compiled-source-manifest.json'))!=wire.source_sha256:
            fail('inspection_source_context')
        if requesting_launch_id is None:
            kind='bootstrap_describe';requesting_launch_id=self.root.nonce
        else:
            with wire.lock:actor=wire.actors.get(requesting_launch_id)
            if actor is None or not actor.get('acked') or actor.get('failed'):fail('inspection_requester_unadmitted')
            kind='runtime_actor'
        return {'kind':kind,'runtime_root':self._runtime_identity(self.root.path/relative),
                'binding_sha256':wire.binding_sha256,'source_tree_sha256':wire.source_sha256,
                'requesting_launch_id':requesting_launch_id}

    def _prepare_fixed(self,bundle,wire_plan,scope,launch_id):
        self.root.revalidate()
        if launch_id in self._fixed_pending or not hex_value(launch_id,32):fail('fixed_launch_replay')
        descriptor_plan=bundle.plan(nonce=self.root.nonce,launch_id=launch_id,scope=scope,
            **{k:wire_plan[k] for k in ('role','source_tree_sha256','binding_sha256','raw_sha256','operation_id','revision','ordinal')})
        if wire_plan['role']=='code_inspector':relative='inspector-fd-plan-'+launch_id+'.json'
        else:relative=str((Path(scope['runtime_root']['path'])/('.fixture-fd-'+launch_id+'.json')).relative_to(self.root.path))
        raw=fixed.encoded(descriptor_plan);self.root.write(relative,raw)
        self._fixed_pending[launch_id]=(bundle,descriptor_plan,relative)
        return {'fixed_launch_id':launch_id,'fd_plan_sha256':digest(raw),'fd_plan_path':relative}

    def prearm(self, role, plan):
        if role not in ('gui_paths_only','gui_quit','gui_schedule_idle','gui_core_controls','owned_helper','code_inspector'):fail('role_unsupported')
        self.root.revalidate()
        launch_id=plan.get('fixed_launch_id');prepared=self._fixed_pending.get(launch_id)
        if prepared is None:fail('fixed_actual_origins_missing')
        bundle,descriptors,relative=prepared
        raw=self.root.read(relative)
        if plan.get('fd_plan_path')!=relative or plan.get('fd_plan_sha256')!=digest(raw) or fixed.parse_plan(raw)!=descriptors or bundle.facts()[0]!=descriptors['objects']:
            fail('fixed_plan_changed')
        launch=Launch(launch_id,role,json.loads(encoded(plan)),_owner=self,fixed_stdio=bundle)
        launch.plan.update(root=str(self.root.path),nonce=self.root.nonce,root_identity=dict(self.root.original),creator=dict(self.parent),role=role)
        self.root.write('intent-'+launch.launch_id+'.json',encoded(launch.plan))
        self.launches.append(launch)
        return launch

    def _attest_fixed(self,descriptor_plan,creator,child,local):
        # Sole canonical owner. Inputs are immutable snapshots of this Guardian's
        # original registered edge, not a new arbitrary PID/FD query interface.
        try:return self._fd_attestor.attest(fixed.FixedEdge(descriptor_plan,creator,child,local,fixed._ADMITTED))
        except fixed.DescriptorError as error:fail('fixture_fixed_'+str(error))

    def verify_plan(self, launch):
        if launch not in self.launches or self.root.read('intent-'+launch.launch_id+'.json') != encoded(launch.plan):
            fail('launch_intent_changed')

    def _remember_failure(self, launch, reason):
        self._failures.setdefault(launch.launch_id, reason)
        launch.error = launch.error or reason

    def _admit_gui_assessment(self, launch, preflight, summary):
        if (launch._owner is not self or preflight.root is not self.root
                or preflight._armed_guardian is not self or launch not in self.launches
                or launch.role not in ('gui_paths_only','gui_quit','gui_schedule_idle','gui_core_controls') or self._joined.get(launch.launch_id) != 0
                or launch.launch_id in self._failures):
            fail('gui_assessment_unadmitted')
        self.verify_plan(launch)
        self.root.write('assessment-'+launch.launch_id+'.json',encoded({
            'launch_id':launch.launch_id,'nonce':self.root.nonce,
            'native_sha256':launch.plan['native_sha256'],'result':summary}))
        self._gui_assessments[launch.launch_id] = launch

    def register_started(self, launch, handle):
        if launch not in self.launches or launch.started or launch.resolved:
            fail('launch_state')
        # Irrevocable before any fallible tracking. No poll/wait/reap until the
        # direct original child observation, and never reclassify as not-created.
        launch.started, launch.handle = True, handle
        try:
            self.verify_plan(launch)
            original = self.observer.observe(handle.pid)
            if not original or not original.get('complete') or original['ppid'] != self.parent['pid'] or original['uid'] != self.parent['uid']:
                fail('child_original_incomplete')
            if original['executable'] not in launch.plan['exec_chain'] or original['raw_sha256'] != launch.plan['exec_chain'][original['executable']]:
                fail('child_original_exec')
            launch.original = original
            self.root.write('creation-'+launch.launch_id+'.json', encoded({
                'launch_id': launch.launch_id, 'state': 'started', 'original': original,
                'root': self.root.original, 'nonce': self.root.nonce}))
        except Exception as error:
            launch.error = type(error).__name__
            self._remember_failure(launch,'tracking_failed')
            raise FixtureError('started_untracked') from error
        return launch

    def observe_during_exec(self, pid):
        # sandbox-exec can exec between the observer's two path reads; ask again.
        try:return self.observer.observe(pid)
        except FixtureError as error:
            if str(error) in ('identity_changed','identity_exec_changed'):return None
            raise

    def observe_exec(self, launch, executable, raw_hash):
        self.verify_plan(launch)
        if launch.original is None or not launch.started or executable not in launch.plan['exec_chain'] or launch.plan['exec_chain'][executable] != raw_hash:
            fail('exec_not_prearmed')
        current = self.observer.observe(launch.handle.pid)
        if current is None or any(current.get(k) != launch.original.get(k) for k in ('pid', 'birth', 'uid', 'ppid', 'pgid')) or current['executable'] != executable or current['raw_sha256'] != raw_hash or not current.get('complete'):
            fail('exec_transition_unobserved')
        launch.exec_observed = current
        self.root.write('exec-'+launch.launch_id+'.json', encoded(current))
        return current

    def cleanup(self, *, remove_root=False):
        """Resolve each independent direct child even if a different one fails."""
        issues = [] if self.launches else [{'guardian': 'no_launch_evidence'}]
        for launch in self.launches:
            if launch.resolved:
                continue
            try:
                self.root.revalidate()
                if not launch.started or launch.original is None:
                    fail('unresolved_launch_intent')
                self.verify_plan(launch)
                if self._wire is not None:
                    with self._wire.lock:
                        descendants=[a for a in self._wire.actors.values() if a.get('parent_launch_id')==launch.launch_id]
                        if any(not a.get('exited') for a in descendants):
                            fail('owned_creator_has_unresolved_children')
                current = self.observer.observe(launch.handle.pid)
                original = launch.exec_observed or launch.original
                decision = cleanup_decision({'started': True}, original, current)
                if decision == 'preserve':
                    fail('child_identity_unresolved')
                if hasattr(launch.handle, 'normal_stop'):
                    launch.handle.normal_stop()
                try:
                    launch.exit_status = launch.handle.wait(timeout=0.25)
                except subprocess.TimeoutExpired:
                    # Prefer normal exit/join first. Signal only this exact
                    # direct handle after another full live identity check.
                    for sig in (signal.SIGTERM, signal.SIGKILL):
                        now = self.observer.observe(launch.handle.pid)
                        if cleanup_decision({'started': True}, original, now) not in ('signal', 'join'):
                            fail('child_identity_before_signal')
                        launch.handle.send_signal(sig)
                        try:
                            launch.exit_status = launch.handle.wait(timeout=2)
                            break
                        except subprocess.TimeoutExpired:
                            continue
                    else:
                        fail('child_alive')
                self._joined[launch.launch_id] = launch.exit_status
                if launch.exit_status != 0:
                    self._remember_failure(launch,'nonzero_exit')
                # A successful wait resolves our retained direct child only.
                launch.resolved = True
            except Exception as error:
                self._remember_failure(launch,'cleanup_failed')
                issues.append({'launch_id': launch.launch_id, 'error': str(error)})
        for listener in self.listeners:
            try:
                listener.close()
                if listener.fileno() != -1:
                    fail('listener_alive')
            except Exception as error:
                issues.append({'listener': type(error).__name__})
        for control in self.controls if all(item.resolved for item in self.launches) else []:
            try:
                control.close()
                if not control.resolved:
                    fail('control_unresolved')
            except Exception as error:
                issues.append({'control': type(error).__name__})
        for launch in self.launches:
            if launch.error is not None:
                self._remember_failure(launch,launch.error)
            if launch.launch_id in self._failures:
                issues.append({'launch_id':launch.launch_id,'failure':self._failures[launch.launch_id]})
            if launch.started and launch.resolved and launch.launch_id not in self._joined:
                issues.append({'launch_id':launch.launch_id,'failure':'original_join_unproven'})
            if launch.role in ('gui_paths_only','gui_quit','gui_schedule_idle','gui_core_controls') and self._gui_assessments.get(launch.launch_id) is not launch:
                issues.append({'launch_id':launch.launch_id,'assessment':'pending_or_failed'})
        if self._wire is not None and self._wire.unresolved():
            issues.append({'fixture_actors':'unresolved_or_active; no inferred absence'})
        for setup_id,failure in self._setup_failures.items():
            issues.append({'inspection_setup':setup_id,'failure':failure})
        resolved = not issues and all(item.resolved for item in self.launches)
        if remove_root and resolved:
            try:
                self.root.remove(True)
            except Exception as error:
                issues.append({'root': str(error)})
        return {'pass': not issues, 'issues': issues,
                'root_deleted': self.root.deleted,
                'known_launches': len(self.launches)}

    def launch_product(self, preflight, entry):
        """The closed native workflow; ordinary App launch is not this API."""
        if entry not in ('quit', 'schedule_idle', 'core_controls'):
            fail('native_entry_invalid')
        return preflight.launch_native(self, entry)

    def inspect_code(self, raw, *, boundary=None, requesting_launch_id=None):
        """One guardian-direct fixed tool, with acquisition ownership first."""
        setup_id=uuid.uuid4().hex;fds={};transferred=set();launch=None;stdin=None;bundle=None
        try:
            self.root.revalidate()
            if not isinstance(raw,bytes) or not 32<=len(raw)<=256*1024*1024:
                fail('inspection_input_size')
            if b'LC_CODE_SIGNATURE' not in macho_sections(raw):fail('inspection_input_unsigned')
            requesting=self._inspection_context(raw,requesting_launch_id)
            boundary=boundary if boundary is not None else SuspendedCodeSign()
            tool_raw=boundary.tool_bytes()
            if not isinstance(tool_raw,bytes) or not tool_raw:fail('inspection_tool_bytes')
            if 'inspection' not in self.root.directories:self.root.mkdir('inspection')
            inspection_id=setup_id;directory='inspection/'+inspection_id
            self.root.mkdir(directory)
            for name,data in [('input',raw),('payload',raw),('stdout',b''),('stderr',b'')]:
                self.root.write(directory+'/'+name,data)
            payload=self.root.path/directory/'payload'
            owned={}
            for name in ('input','payload','stdout','stderr'):
                parent,leaf=self.root.parts(directory+'/'+name)
                flags=os.O_RDONLY if name in ('input','payload') else os.O_WRONLY
                owned[name]=fixed.OwnedFD.open(leaf,flags|os.O_NOFOLLOW|os.O_CLOEXEC|os.O_NONBLOCK,dir_fd=parent)
                fds[name]=owned[name].fd
            stdin=fixed.OwnedFD.open_null()
            bundle=fixed.FixedStdio(stdin,owned['stdout'],owned['stderr'])
            outputs=OwnedOutputs(self.root,{directory+'/'+name:owned[name] for name in ('stdout','stderr')})
            self.controls.append(outputs)
            transferred.update(fds[name] for name in ('stdout','stderr'))
            env={'HOME':str(payload.parent),'TMPDIR':str(payload.parent),'PATH':'/usr/bin:/bin','LANG':'C','GIT_OPTIONAL_LOCKS':'0'}
            plan={'exec_chain':{'/usr/bin/codesign':digest(tool_raw)},
                  'argv':['/usr/bin/codesign','--remove-signature',str(payload)],'env':env,
                  'creation_kind':'guardian_direct_suspended_tool','inspection_id':inspection_id,
                  'input_raw_sha256':digest(raw),'input':file_identity(os.fstat(fds['input'])),
                  'payload_before':file_identity(os.fstat(fds['payload'])),
                  'stdio':{name:file_identity(os.fstat(fds[name])) for name in ('stdout','stderr')},
                  'directory':file_identity(os.fstat(self.root.directories[directory]))}
            direct_id=uuid.uuid4().hex
            scope={'kind':'guardian_direct_inspector','outer_root':fixed.root_identity(self.root.path,self.root.directories['.']),
                'inspection_directory':fixed.root_identity(payload.parent,self.root.directories[directory]),
                'inspection_id':inspection_id,'input_raw_sha256':digest(raw),'requesting_context':requesting}
            descriptor_wire={'role':'code_inspector','source_tree_sha256':requesting['source_tree_sha256'],
                'binding_sha256':requesting['binding_sha256'],'raw_sha256':digest(tool_raw),
                'operation_id':'','revision':0,'ordinal':1}
            plan.update(self._prepare_fixed(bundle,descriptor_wire,scope,direct_id))
            self.controls.append(bundle)
            launch=self.prearm('code_inspector',plan)
            handle=boundary.start_suspended(payload,stdin.fd,fds['stdout'],fds['stderr'],env)
            self.register_started(launch,handle)
            if launch.original.get('process_state')!=4:fail('inspection_not_suspended')
            descriptors=self._fixed_pending[launch.launch_id][1]
            attestation=self._attest_fixed(descriptors,self.parent,launch.original,None)
            self.root.write('inspector-fixed-ack-'+launch.launch_id+'.json',encoded({'fd_plan_sha256':plan['fd_plan_sha256'],'fixed':attestation}))
            self.verify_plan(launch);current=self.observer.observe(handle.pid)
            if cleanup_decision({'started':True},launch.original,current)!='signal' or current.get('process_state')!=4:
                fail('inspection_resume_identity')
            boundary.resume(handle);status=boundary.join(handle)
            launch.exit_status=status;launch.resolved=True;self._joined[launch.launch_id]=status
            if status!=0:fail('inspection_tool_failed')
            self.root.revalidate();self.verify_plan(launch)
            if {p.name for p in payload.parent.iterdir()}!={'input','payload','stdout','stderr'}:
                fail('inspection_unexpected_output')
            if self.root.read(directory+'/input')!=raw:fail('inspection_input_changed')
            parent,leaf=self.root.parts(directory+'/payload')
            fd=os.open(leaf,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK|os.O_CLOEXEC,dir_fd=parent)
            try:
                before=os.fstat(fd)
                if not stat.S_ISREG(before.st_mode) or before.st_uid!=os.getuid() or stat.S_IMODE(before.st_mode)!=0o600 or before.st_nlink!=1 or not 32<=before.st_size<=256*1024*1024:
                    fail('inspection_output_identity')
                with os.fdopen(fd,'rb',closefd=False) as stream:normalized=stream.read(256*1024*1024+1)
                meta=file_identity(before)
                if meta!=file_identity(os.fstat(fd)) or meta!=file_identity(os.stat(leaf,dir_fd=parent,follow_symlinks=False)):
                    fail('inspection_output_changed')
                if b'LC_CODE_SIGNATURE' in macho_sections(normalized):fail('inspection_output_still_signed')
                self.root.files[directory+'/payload']=(meta,digest(normalized))
            finally:os.close(fd)
            from scripts.release.build_macos import unsigned_snapshot_code_sha256
            code=unsigned_snapshot_code_sha256(payload);outputs.close();bundle.close()
            value={'schema_version':1,'kind':'fixed_code_inspection','test':True,
                'nonce':self.root.nonce,'launch_id':launch.launch_id,'inspection_id':inspection_id,
                'input':str(self.root.path/directory/'input'),'output':str(payload),
                'input_sha256':digest(raw),'output_sha256':digest(normalized),'code_sha256':code,
                'original':launch.original,'payload_before':plan['payload_before'],
                'payload_after':meta,'tool_exit':status,'mapped_image_proof':False}
            self.root.write('inspection-result-'+launch.launch_id+'.json',encoded(value))
            return value
        except BaseException as error:
            if launch is not None:
                self._remember_failure(launch,'inspection_failed')
            else:
                failure={'schema_version':1,'kind':'inspection_setup_failure','test':True,
                    'nonce':self.root.nonce,'inspection_id':setup_id,
                    'outcome':'not_created','reason':type(error).__name__}
                self._setup_failures[setup_id]=failure
                try:self.root.write('inspection-setup-failed-'+setup_id+'.json',encoded(failure))
                except Exception:pass  # memory failure fence still forbids root removal
            raise
        finally:
            for name,fd in fds.items():
                if fd not in transferred:owned[name].close()
            if stdin is not None and (launch is None or not launch.started):stdin.close()


class GuardianProtocol:
    """Fixed fixture wire owner. No product IPC or renderer process methods."""
    ROLES={'gui_paths_only','gui_observe','gui_quit','gui_schedule_idle','gui_core_controls',
           'bootstrap_describe','bootstrap_prepare','bootstrap_selection',
           'manager','core','successor'}
    PLAN={'role','executable','raw_sha256','source_tree_sha256','binding_sha256',
          'argv_sha256','env_sha256','policy_sha256','operation_id','revision','ordinal','fd_plan_sha256'}
    IDENTITY={'pid','birth','uid','ppid','pgid','executable','raw_sha256'}
    def __init__(self,guardian,binding_sha256=None,source_sha256=None):
        self.guardian=guardian
        self.root=guardian.root
        self.binding_sha256=binding_sha256;self.source_sha256=source_sha256
        self.lock=threading.RLock();self.changed=threading.Condition(self.lock)
        self.actors={self.root.nonce:{'launch_id':self.root.nonce,'role':'guardian',
            'child':json.loads(encoded(guardian.parent)),'acked':True,'failed':False}}
        self.keys={};self.aborted=False;self.abort_code=None;self.checkpoints={};self.checkpoint_plans={}
        self.artifacts={};self.runtime=None;self.bootstrap_runtime=None;self.inspections={}
        self.helper_slots={};self.gui_helper_slots={};self.helper_slots_declared=False;self.helper_slots_sealed=False
        self.sealed=False
        guardian._wire=self
    def register_artifact(self,gui_path,router_path):
        gui=read_artifact(gui_path);router=read_artifact(router_path)
        facts=compiled_identity(gui,router)
        if facts['source_tree_sha256']!=self.source_sha256:self.abort('fixture_artifact_source')
        for kind,raw in [('gui',gui),('go',router)]:
            raw_hash=digest(raw);value={'kind':kind,'facts':facts,'raw_sha256':raw_hash}
            if raw_hash in self.artifacts:
                if self.artifacts[raw_hash]!=value:self.abort('fixture_artifact_conflict')
                continue
            self.root.write('actor-artifact-'+raw_hash+'.json',encoded(value))
            self.artifacts[raw_hash]=value
    def declare_helper_slots(self,slots):
        """Canonical scenario definitions, never a peer/renderer allocator."""
        with self.lock:
            if self.helper_slots_declared or self.helper_slots_sealed or not isinstance(slots,list) or len(slots)>64:
                self.abort('fixture_helper_slots_sealed')
            declared={};keys=set()
            for raw in slots:
                slot=decode(encoded(raw),{'semantic_id','role','raw_sha256','ordinal'})
                if not isinstance(slot['semantic_id'],str) or not re.fullmatch(r'[a-z][a-z0-9_.-]{0,63}',slot['semantic_id']) or slot['role']!='bootstrap_selection' or not hex_value(slot['raw_sha256'],64) or type(slot['ordinal']) is not int or not 0<slot['ordinal']<2**64:
                    self.abort('fixture_helper_slot_schema')
                artifact=self.artifacts.get(slot['raw_sha256'])
                if artifact is None or artifact['kind']!='go':self.abort('fixture_helper_slot_artifact')
                require_native_facts(artifact['facts'])
                key=(slot['role'],slot['raw_sha256'],slot['ordinal'])
                if slot['semantic_id'] in declared or key in keys:self.abort('fixture_helper_slot_duplicate')
                declared[slot['semantic_id']]=slot;keys.add(key)
            self.root.write('helper-slot-plan.json',encoded({'schema_version':1,'kind':'fixture_helper_slot_plan','test':True,
                'nonce':self.root.nonce,'binding_sha256':self.binding_sha256,'source_tree_sha256':self.source_sha256,'slots':slots}))
            self.helper_slots=declared;self.helper_slots_declared=True
    def _helper_slot_context(self,instance,raw_sha256,slot=None):
        return {'schema_version':1,'kind':'fixture_helper_slot','test':True,'nonce':self.root.nonce,
            'binding_sha256':self.binding_sha256,'source_tree_sha256':self.source_sha256,'gui_instance':instance,
            'role':'bootstrap_selection','raw_sha256':raw_sha256,
            'slots':[] if slot is None else [{'semantic_id':slot['semantic_id'],'ordinal':slot['ordinal']}]}
    def bind_gui_helper_slot(self,instance,semantic_id):
        with self.lock:
            if not hex_value(instance,32) or instance in self.actors or instance in self.gui_helper_slots or self.runtime is None:
                self.abort('fixture_helper_slot_binding')
            if not isinstance(semantic_id,str):self.abort('fixture_helper_slot_unknown')
            slot=self.helper_slots.get(semantic_id)
            if slot is None:self.abort('fixture_helper_slot_unknown')
            value=self._helper_slot_context(instance,slot['raw_sha256'],slot)
            relative,_=self.runtime
            self.root.write(relative+'/.fixture-helper-slot-'+instance+'.json',encoded(value))
            self.gui_helper_slots[instance]=value
    def configure_runtime(self,runtime,socket_path):
        self.root.revalidate()
        relative=str(Path(runtime).relative_to(self.root.path))
        if relative not in self.root.directories or not Path(socket_path).is_relative_to(self.root.path/'controls'):
            self.abort('fixture_context_route')
        binding=self.root.read(relative+'/.lifecycle-fixture.json')
        if digest(binding)!=self.binding_sha256:self.abort('fixture_context_binding')
        self.runtime=(relative,str(socket_path))
    def _write_context(self,actor):
        relative,socket_path=self.runtime;st=os.fstat(self.root.directories[relative]);plan=actor['plan']
        value={'schema_version':1,'test':True,'kind':'fixture_coordination','nonce':self.root.nonce,
            'root':str(self.root.path/relative),'device':st.st_dev,'inode':st.st_ino,'uid':os.getuid(),
            'socket':socket_path,'guardian':self.actors[self.root.nonce]['child'],
            'launch_id':actor['launch_id'],'role':plan['role'],'executable':plan['executable'],
            'raw_sha256':plan['raw_sha256'],'source_tree_sha256':plan['source_tree_sha256'],
            'binding_sha256':plan['binding_sha256'],'policy_sha256':plan['policy_sha256'],
            'fd_plan_sha256':plan['fd_plan_sha256'],'outer_root':fixed.root_identity(self.root.path,self.root.fd)}
        # Strict coordinator schema carries only the portable original fields.
        value['guardian']={key:value['guardian'][key] for key in self.IDENTITY}
        if plan['role'].startswith('gui_'):
            artifact=self.artifacts[plan['raw_sha256']]
            router_raw=artifact['facts']['router_sha256']
            slot=self.gui_helper_slots.get(actor['launch_id'])
            slot_path=relative+'/.fixture-helper-slot-'+actor['launch_id']+'.json'
            if slot is None:
                slot=self._helper_slot_context(actor['launch_id'],router_raw)
                self.root.write(slot_path,encoded(slot))
            elif slot['raw_sha256']!=router_raw or self.root.read(slot_path)!=encoded(slot):
                self.abort('fixture_helper_slot_context_changed')
        self.root.write(relative+'/.fixture-coordinator-'+actor['launch_id']+'.json',encoded(value))
    def dispatch(self,raw,peer,fds=(),inspection_boundary=None):
        frame=decode(raw,{'schema_version','kind','nonce','sender','launch_id','body'})
        if frame['kind']!='inspect':
            if fds:self.abort('fixture_unexpected_descriptor')
            return self.handle(raw,peer),None
        if frame['schema_version']!=1 or frame['nonce']!=self.root.nonce or frame['launch_id']!=frame['sender']:
            self.abort('fixture_inspector_context')
        self.root.revalidate();actor=self._peer(frame['sender'],peer)
        if self.aborted:self.abort('fixture_aborted')
        body=decode(encoded(frame['body']),{'size','raw_sha256'})
        if len(fds)!=1:self.abort('fixture_inspector_descriptor_count')
        if body['raw_sha256'] not in self.artifacts:self.abort('fixture_inspector_unknown_raw')
        raw_input=read_snapshot(fds[0],body['size'],body['raw_sha256'])
        result=self.guardian.inspect_code(raw_input,boundary=inspection_boundary,requesting_launch_id=frame['sender'])
        self.inspections[body['raw_sha256']]=result
        parent,leaf=self.root.parts(str(Path(result['output']).relative_to(self.root.path)))
        fd=os.open(leaf,os.O_RDONLY|os.O_NOFOLLOW|os.O_CLOEXEC|os.O_NONBLOCK,dir_fd=parent)
        try:
            normalized=read_snapshot(fd,result['payload_after']['size'],result['output_sha256'])
            if file_identity(os.fstat(fd))!=result['payload_after']:self.abort('fixture_inspector_output_replaced')
            reply=self._reply(frame['launch_id'],'inspected',{
                'input_sha256':result['input_sha256'],'output_sha256':result['output_sha256'],
                'code_sha256':result['code_sha256'],'size':len(normalized)})
            return reply,fd
        except BaseException:
            os.close(fd);raise
    def unresolved(self):
        with self.lock:return self.aborted or any(not a.get('exited',False) for key,a in self.actors.items() if key!=self.root.nonce)
    def seal(self):
        with self.lock:
            if self.aborted or any(not a.get('acked') or a.get('failed') for a in self.actors.values()):
                fail('fixture_graph_not_sealable')
            self.sealed=True
    def creator_joined(self, launch_id, creator, child, exit_code, wait_kind):
        with self.lock:
            actor=self.actors.get(launch_id)
            if (not actor or not actor.get('acked') or actor.get('failed') or actor.get('exited')
                    or not self._same(actor['creator'],creator)
                    or any(actor['child'].get(k)!=child.get(k) for k in self.IDENTITY)
                    or type(exit_code) is not int or wait_kind not in ('creator_wait4','guardian_popen')):
                self.abort('fixture_join_binding')
        now=self.guardian.observer.observe(child['pid'])
        if now is not None and now.get('birth')==child['birth']:
            self.abort('fixture_join_generation_present')
        self.root.write('actor-joined-'+launch_id+'.json',encoded({
            'launch_id':launch_id,'creator':actor['creator'],'child':actor['child'],
            'exit_code':exit_code,'wait_kind':wait_kind,'observed_after_wait':now,
            'handle_transferred':False}))
        with self.lock:
            actor['exited']=True
            if exit_code!=0:actor['failed']=True;self.aborted=True

    def direct_joined(self, launch):
        if (launch._owner is not self.guardian or launch.handle is None
                or not launch.resolved or self.guardian._joined.get(launch.launch_id)!=launch.exit_status):
            self.abort('fixture_direct_wait_missing')
        actor=self.actors.get(launch.launch_id)
        if actor is not None:
            self.creator_joined(launch.launch_id,self.guardian.parent,
                launch.exec_observed or launch.original,launch.exit_status,'guardian_popen')
    def abort(self,code):
        with self.changed:
            self.aborted=True;self.abort_code=self.abort_code or code;self.changed.notify_all()
            for item in self.checkpoint_plans.values():item["release"].set()
        fail(code)
    def _same(self,a,b,parent=True):
        keys=('pid','birth','uid','pgid','executable','raw_sha256')+(('ppid',) if parent else ())
        return a is not None and b is not None and a.get('complete') and b.get('complete') and all(a.get(k)==b.get(k) for k in keys)
    def _peer(self,sender,peer):
        with self.lock:record=self.actors.get(sender)
        if not record or not record.get('acked') or record.get('failed'):
            self.abort('fixture_peer_unadmitted')
        original=record['child']
        if not self._same(original,peer) or not self._same(original,self.guardian.observer.observe(peer['pid'])):
            self.abort('fixture_peer_identity')
        return record
    def _reply(self,launch_id,status,body=None):
        return {'schema_version':1,'nonce':self.root.nonce,'launch_id':launch_id,
                'status':status,'body':body or {}}
    def _read_fd_plan(self,plan,launch_id):
        if self.runtime is None or not hex_value(launch_id,32) or launch_id=='0'*32:self.abort('fixture_fd_route')
        relative,_=self.runtime
        raw=self.root.read(relative+'/.fixture-fd-'+launch_id+'.json')
        if digest(raw)!=plan['fd_plan_sha256']:self.abort('fixture_fd_digest')
        try:descriptors=fixed.parse_plan(raw)
        except fixed.DescriptorError:self.abort('fixture_fd_schema')
        if any(descriptors[k]!=plan[k] for k in ('role','raw_sha256','source_tree_sha256','binding_sha256','operation_id','revision','ordinal')) or descriptors['nonce']!=self.root.nonce or descriptors['launch_id']!=launch_id:
            self.abort('fixture_fd_binding')
        scope=descriptors['scope']
        if scope['outer_root']!=fixed.root_identity(self.root.path,self.root.fd) or scope.get('runtime_root')!=self.guardian._runtime_identity(self.root.path/relative):
            self.abort('fixture_fd_root')
        return descriptors,raw

    def _ack(self,actor):
        # Snapshot under a short table lock; all observers/hash/FD/file work is
        # outside it. The exact immutable state is rechecked before publication.
        with self.lock:
            if actor.get('acked'):return True
            if self.aborted or actor.get('failed'):fail('fixture_aborted')
            if actor.get('acking') or not actor.get('original_persisted') or not actor.get('armed') or actor.get('child') is None or actor.get('entry') is None:return False
            token=object();actor['acking']=token
            keys=('launch_id','parent_launch_id','creator','child','entry','plan','fd_plan','local_fixed')
            snapshot=json.loads(encoded({key:actor[key] for key in keys}))
        try:
            original=snapshot['child'];creator=snapshot['creator'];entry=snapshot['entry']
            parent=self.guardian.observer.observe(creator['pid']);child=self.guardian.observer.observe(original['pid'])
            if not self._same(creator,parent) or not self._same(original,child) or not self._same(original,entry) or child['ppid']!=creator['pid']:
                self.abort('fixture_original_edge_lost')
            raw=self.root.read('actor-fd-plan-'+actor['launch_id']+'.json')
            if digest(raw)!=snapshot['plan']['fd_plan_sha256'] or fixed.parse_plan(raw)!=snapshot['fd_plan']:
                self.abort('fixture_fd_plan_changed')
            attestation=self.guardian._attest_fixed(snapshot['fd_plan'],creator,original,snapshot['local_fixed'])
            value={'schema_version':1,'nonce':self.root.nonce,**snapshot,'fixed_attestation':attestation}
            with self.lock:
                if self.aborted or actor.get('failed') or actor.get('acking') is not token or any(actor[key]!=snapshot[key] for key in keys):
                    self.abort('fixture_ack_state_changed')
            self.root.write('actor-ack-'+actor['launch_id']+'.json',encoded(value))
            with self.changed:
                if self.aborted or actor.get('failed') or actor.get('acking') is not token or any(actor[key]!=snapshot[key] for key in keys):
                    self.abort('fixture_ack_state_changed')
                actor['acked']=True;actor.pop('acking',None);self.changed.notify_all()
            return True
        except BaseException:
            with self.changed:
                self.aborted=True;actor['failed']=True;actor.pop('acking',None);self.changed.notify_all()
                for item in self.checkpoint_plans.values():item['release'].set()
            raise
    def _plan(self,body,parent=None):
        plan=decode(encoded(body),self.PLAN)
        if plan['role'] not in self.ROLES:self.abort('fixture_role_unsupported')
        for key in ('raw_sha256','source_tree_sha256','binding_sha256','argv_sha256','env_sha256','policy_sha256','fd_plan_sha256'):
            if not hex_value(plan[key],64):self.abort('fixture_plan_hash')
        if self.binding_sha256 is None or self.source_sha256 is None or plan['binding_sha256']!=self.binding_sha256 or plan['source_tree_sha256']!=self.source_sha256:
            self.abort('fixture_plan_context')
        executable=canonical_path(plan['executable'])
        if not executable.is_relative_to(self.root.path) or digest(read_artifact(executable))!=plan['raw_sha256']:
            self.abort('fixture_plan_executable')
        artifact=self.artifacts.get(plan['raw_sha256'])
        if artifact is not None and artifact['kind']=='go':require_native_facts(artifact['facts'])
        expected='gui' if plan['role'].startswith('gui_') else 'go'
        if artifact is None or artifact['kind']!=expected:self.abort('fixture_plan_unregistered_bytes')
        if plan['operation_id']!='' and not hex_value(plan['operation_id'],32):self.abort('fixture_plan_operation')
        if any(type(plan[k]) is not int or not 0<=plan[k]<2**64 for k in ('revision','ordinal')):
            self.abort('fixture_plan_revision')
        # Closed roles are the helper purposes; no caller-defined purpose key.
        # Correlation survives replacement creators. Target/manual ordinal1 and
        # the same operation's restore ordinal2 remain distinct fixed effects.
        role=plan['role'];ordinal=plan['ordinal']
        if role in ('core','successor'):
            if not hex_value(plan['operation_id'],32) or plan['revision']==0 or ordinal not in ((1,2) if role=='core' else (1,)):
                self.abort('fixture_effect_correlation')
        elif role=='manager':
            if ordinal!=1:self.abort('fixture_manager_correlation')
        elif role.startswith('bootstrap_'):
            if ordinal==0:self.abort('fixture_helper_correlation')
            if role=='bootstrap_selection':
                bound=self.gui_helper_slots.get(parent)
                if bound is None or bound['raw_sha256']!=plan['raw_sha256'] or len(bound['slots'])!=1 or bound['slots'][0]['ordinal']!=ordinal:
                    self.abort('fixture_helper_slot_mismatch')
        return plan
    def _checkpoint_fact(self,raw):
        fact=decode(encoded(raw),{'name','purpose','operation_id','expected_revision','next_revision','content_sha256','ordinal','request_digest'})
        phases={name:('main',i+1) for i,name in enumerate((
            'journal.main.before_fsync','journal.main.after_fsync','journal.main.before_rename',
            'journal.main.after_rename_before_dirsync','journal.main.after_dirsync_before_marker_clear','journal.main.after_marker_clear'))}
        phases['manager.reply.before_send']=('accepted_reply',1)
        for purpose in ('stop_if_idle','target_launch','restore_launch','target_activation','restore_activation','manual_launch'):
            for ordinal,phase in enumerate(('before_call','after_call'),1):phases['engine.'+purpose+'.'+phase]=(purpose,ordinal)
        if not isinstance(fact['name'],str) or phases.get(fact['name'])!=(fact['purpose'],fact['ordinal']) or type(fact['ordinal']) is not int:
            self.abort('fixture_checkpoint_schema')
        if not hex_value(fact['content_sha256'],64) or (fact['operation_id']!='' and not hex_value(fact['operation_id'],32)) or (fact['request_digest']!='' and not hex_value(fact['request_digest'],64)):
            self.abort('fixture_checkpoint_digest')
        expected=fact['expected_revision'];nxt=fact['next_revision']
        if any(type(v) is not int or not 0<=v<2**64 for v in (expected,nxt)):self.abort('fixture_checkpoint_revision')
        if fact['purpose']=='main':
            if nxt!=expected+1:self.abort('fixture_checkpoint_cas')
        elif expected==0 or expected!=nxt or not hex_value(fact['operation_id'],32) or (fact['purpose']=='accepted_reply' and not hex_value(fact['request_digest'],64)):
            self.abort('fixture_checkpoint_revision')
        return fact
    def _checkpoint_key(self,launch,fact):
        return (launch,fact['name'],fact['operation_id'],fact['expected_revision'],fact['next_revision'],fact['ordinal'])
    def arm_checkpoint(self,launch,fact,directive):
        fact=self._checkpoint_fact(fact)
        if directive not in ('continue','hold','drop_reply') or (directive=='drop_reply' and fact['purpose']!='accepted_reply'):
            self.abort('fixture_checkpoint_directive')
        with self.lock:
            actor=self.actors.get(launch);key=self._checkpoint_key(launch,fact)
            if self.aborted or not actor or not actor.get('acked') or actor.get('failed') or key in self.checkpoint_plans or key in self.checkpoints:
                self.abort('fixture_checkpoint_plan')
            self.checkpoint_plans[key]={'fact':fact,'directive':directive,'entered':threading.Event(),'release':threading.Event()}
    def checkpoint_entered(self,launch,fact):
        with self.lock:return self.checkpoint_plans[self._checkpoint_key(launch,fact)]['entered']
    def release_checkpoint(self,launch,fact,directive='continue'):
        if directive not in ('continue','drop_reply') or (directive=='drop_reply' and fact['purpose']!='accepted_reply'):
            self.abort('fixture_checkpoint_directive')
        with self.lock:
            plan=self.checkpoint_plans.get(self._checkpoint_key(launch,fact))
            if not plan or plan['fact']!=fact or plan['directive']!='hold' or not plan['entered'].is_set() or plan['release'].is_set():
                self.abort('fixture_checkpoint_release')
            plan['directive']=directive;plan['release'].set()
    def _checkpoint(self,frame,peer):
        launch=frame['launch_id']
        if frame['sender']!=launch:self.abort('fixture_checkpoint_sender')
        self._peer(launch,peer)
        fact=self._checkpoint_fact(frame['body']);key=self._checkpoint_key(launch,fact)
        with self.lock:
            if self.aborted:self.abort('fixture_aborted')
            if key in self.checkpoints:self.abort('fixture_checkpoint_replay')
            plan=self.checkpoint_plans.get(key)
            if plan is not None and plan['fact']!=fact:self.abort('fixture_checkpoint_plan_mismatch')
            self.checkpoints[key]=fact
            if plan is not None:plan['entered'].set()
        self.root.write('actor-checkpoint-'+digest(encoded([launch,fact]))+'.json',encoded({'launch_id':launch,'fact':fact,'directive':plan['directive'] if plan is not None else 'continue'}))
        # Never hold the actor-table lock across a wait, OS observation or effect.
        if plan is not None and plan['directive']=='hold' and not plan['release'].wait(2):
            self.abort('fixture_checkpoint_deadline')
        with self.lock:
            if self.aborted:self.abort('fixture_aborted')
            directive=plan['directive'] if plan is not None else 'continue'
        self.root.write('actor-checkpoint-result-'+digest(encoded([launch,fact]))+'.json',encoded({'launch_id':launch,'fact':fact,'directive':directive}))
        return self._reply(launch,directive)
    def handle(self,raw,peer):
        frame=decode(raw,{'schema_version','kind','nonce','sender','launch_id','body'})
        if type(frame['schema_version']) is not int or frame['schema_version']!=1 or frame['nonce']!=self.root.nonce or not hex_value(frame['sender'],32) or not hex_value(frame['launch_id'],32):
            self.abort('fixture_frame_context')
        self.root.revalidate()
        if self.aborted:fail('fixture_aborted')
        kind=frame['kind'];launch_id=frame['launch_id']
        if kind=='checkpoint':return self._checkpoint(frame,peer)
        if kind=='prearm':
            if self.sealed:self.abort('fixture_graph_sealed')
            creator=self._peer(frame['sender'],peer)
            plan=self._plan(frame['body'],frame['sender'])
            descriptors,descriptor_raw=self._read_fd_plan(plan,launch_id)
            key=(self.binding_sha256,plan['role'],plan['operation_id'],plan['raw_sha256'],plan['ordinal'])
            with self.changed:
                if launch_id in self.actors:self.abort('fixture_prearm_id')
                if plan['role'].startswith('gui_'):self.helper_slots_sealed=True
                if key in self.keys:self.abort('fixture_launch_key_already_reserved')
                actor={'launch_id':launch_id,'parent_launch_id':frame['sender'],'role':plan['role'],
                    'plan':plan,'fd_plan':descriptors,'creator':json.loads(encoded(creator['child'])),
                    'child':None,'entry':None,'local_fixed':None,'acked':False,'failed':False,
                    'armed':False,'original_persisted':False}
                self.actors[launch_id]=actor;self.keys[key]=launch_id
            try:
                self.root.write('actor-fd-plan-'+launch_id+'.json',descriptor_raw)
                self.root.write('actor-intent-'+launch_id+'.json',encoded(actor))
                self._write_context(actor)
                with self.changed:
                    if self.aborted or actor['failed']:fail('fixture_aborted')
                    actor['armed']=True;self.changed.notify_all()
            except BaseException:
                with self.changed:actor['failed']=True
                self.abort('fixture_prearm_persistence')
            return self._reply(launch_id,'allocated')
        with self.lock:actor=self.actors.get(launch_id)
        if actor is None or actor['role']=='guardian':self.abort('fixture_launch_unknown')
        if kind=='register_started':
            creator=self._peer(frame['sender'],peer)
            if frame['sender']!=actor['parent_launch_id'] or not self._same(actor['creator'],creator['child']):
                self.abort('fixture_creator_mismatch')
            body=decode(encoded(frame['body']),{'child'})
            claimed=decode(encoded(body['child']),self.IDENTITY)
            pid=claimed['pid']
            if type(pid) is not int or pid<=0:self.abort('fixture_child_pid')
            actual=self.guardian.observer.observe(pid)
            if actual is None or not actual.get('complete') or actual['ppid']!=peer['pid'] or any(actual.get(k)!=claimed[k] for k in self.IDENTITY) or actual['executable']!=actor['plan']['executable'] or actual['raw_sha256']!=actor['plan']['raw_sha256']:
                self.abort('fixture_child_original_incomplete')
            with self.changed:
                duplicate=actor['child'] is not None
                if duplicate and not self._same(actor['child'],actual):self.abort('fixture_child_registration_changed')
                if not duplicate:actor['child']=json.loads(encoded(actual))
            if not duplicate:
                self.root.write('actor-original-'+launch_id+'.json',encoded({'creator':actor['creator'],'child':actual,'launch_id':launch_id,'nonce':self.root.nonce}))
                with self.changed:actor['original_persisted']=True;self.changed.notify_all()
            return self._reply(launch_id,'ack' if self._ack(actor) else 'pending')
        if kind=='child_entry':
            if frame['sender']!=launch_id:self.abort('fixture_entry_sender')
            entry=decode(encoded(frame['body']),{'role','executable','raw_sha256','source_tree_sha256','binding_sha256','policy_sha256','argv_sha256','env_sha256','fd_plan_sha256','local_fixed'})
            plan=actor['plan']
            if any(entry[k]!=plan[k] for k in entry if k!='local_fixed') or entry['local_fixed']!=fixed.expected_local(actor['fd_plan']) or not self._same(peer,self.guardian.observer.observe(peer['pid'])) or peer['ppid']!=actor['creator']['pid'] or peer['executable']!=plan['executable'] or peer['raw_sha256']!=plan['raw_sha256']:
                self.abort('fixture_child_entry_identity')
            with self.changed:
                if actor['entry'] is not None and not self._same(actor['entry'],peer):self.abort('fixture_entry_changed')
                actor['entry']=json.loads(encoded(peer));actor['local_fixed']=entry['local_fixed'];self.changed.notify_all()
            return self._reply(launch_id,'ack' if self._ack(actor) else 'pending')
        if kind=='wait_ack':
            decode(encoded(frame['body']),set())
            if frame['sender']==actor['parent_launch_id']:self._peer(frame['sender'],peer)
            elif frame['sender']!=launch_id or not self._same(actor.get('entry'),peer):self.abort('fixture_ack_peer')
            return self._reply(launch_id,'ack' if self._ack(actor) else 'pending')
        if kind=='creator_joined':
            creator=self._peer(frame['sender'],peer)
            if frame['sender']!=actor['parent_launch_id'] or actor['role']!='core':
                self.abort('fixture_join_creator')
            body=decode(encoded(frame['body']),{'child','exit_code','wait_kind'})
            child=decode(encoded(body['child']),self.IDENTITY)
            if body['wait_kind']!='creator_wait4':self.abort('fixture_join_wait_kind')
            self.creator_joined(launch_id,creator['child'],child,body['exit_code'],body['wait_kind'])
            return self._reply(launch_id,'joined')
        self.abort('fixture_message_unsupported')


class DarwinControls:
    """Fixed public transport calls. Constructing this object performs no call."""
    def __init__(self):
        self.lib = ctypes.CDLL('/usr/lib/libSystem.B.dylib', use_errno=True)
        self.lib.bootstrap_look_up.argtypes = [ctypes.c_uint, ctypes.c_char_p,
                                              ctypes.POINTER(ctypes.c_uint)]
        self.lib.bootstrap_look_up.restype = ctypes.c_int
        self.lib.mach_port_deallocate.argtypes = [ctypes.c_uint, ctypes.c_uint]
        self.lib.mach_port_deallocate.restype = ctypes.c_int

    def bootstrap(self):
        results = []
        for name in SERVICES:
            right = ctypes.c_uint()
            result = self.lib.bootstrap_look_up(
                ctypes.c_uint.in_dll(self.lib, 'bootstrap_port').value,
                name.encode(), ctypes.byref(right))
            if result == 0 and self.lib.mach_port_deallocate(
                    ctypes.c_uint.in_dll(self.lib, 'mach_task_self_').value, right.value) != 0:
                fail('bootstrap_right_release')
            results.append(result)
        return results

    def shm_open(self, name, create):
        if not re.fullmatch(r'/mrt12[0-9a-f]{8}', name):
            fail('shm_name')
        flags = os.O_RDWR | os.O_CLOEXEC | (os.O_CREAT | os.O_EXCL if create else 0)
        # shm_open is variadic: through ctypes on arm64 the mode never arrives.
        return _posixshmem.shm_open(name, flags, 0o600)

    def shm_unlink(self, name):
        if not re.fullmatch(r'/mrt12[0-9a-f]{8}', name):
            fail('shm_name')
        _posixshmem.shm_unlink(name)


class ParentControls:
    """Retained synthetic controls, prepared only in a later authorized phase."""
    def __init__(self, root, parameters, boundary=None):
        self.root = root
        self.parameters = validate_parameters(parameters)
        self.boundary = boundary if boundary is not None else DarwinControls()
        self.shm_fd = None
        self.shm_identity = None
        self.resolved = False
        self.prepared = False

    def prepare(self):
        if self.prepared:
            fail('controls_replay')
        self.root.revalidate()
        self.prepared = True
        nonce = self.root.nonce
        if self.parameters['nonce'] != nonce or self.parameters['writable_root'] != str(self.root.path/'trial'):
            fail('controls_binding')
        bootstrap = self.boundary.bootstrap()
        if not parent_bootstrap_positive(bootstrap):
            fail('parent_bootstrap_not_positive')
        # Exclusivity, full nonce binding and retained fstat precede child launch.
        self.shm_fd = self.boundary.shm_open(self.parameters['synthetic_shm'], True)
        self.shm_identity = file_identity(os.fstat(self.shm_fd))
        if self.shm_identity['uid'] != os.getuid() or self.shm_identity['mode'] != 0o600:
            fail('parent_shm_identity')
        positive = self.boundary.shm_open(self.parameters['synthetic_shm'], False)
        try:
            if file_identity(os.fstat(positive)) != self.shm_identity:
                fail('parent_shm_replaced')
        finally:
            os.close(positive)
        self.root.write('controls/parent-'+nonce+'.json', b'{}\n')
        self.root.write('trial/parent-'+nonce+'.json', b'{}\n')
        info = os.fstat(self.root.directories['controls'])
        return {'schema_version': 1, 'test': True, 'nonce': nonce,
                'outer_root': str(self.root.path),
                'outer_device': self.root.original['device'],
                'outer_inode': self.root.original['inode'],
                'control_device': info.st_dev, 'control_inode': info.st_ino,
                'uid': os.getuid(), 'shm_device': self.shm_identity['device'],
                'shm_inode': self.shm_identity['inode'],
                'bootstrap': bootstrap, 'shm': 0, 'outside': 0, 'inside': 0,
                'requested_policy_sha256': digest(POLICY),
                'requested_parameters_sha256': digest(encoded(self.parameters))}

    def close(self):
        if self.resolved:
            return
        if self.shm_fd is not None:
            # Never unlink a replacement object just because its short name matches.
            current = self.boundary.shm_open(self.parameters['synthetic_shm'], False)
            try:
                if file_identity(os.fstat(current)) != self.shm_identity or file_identity(os.fstat(self.shm_fd)) != self.shm_identity:
                    fail('shm_cleanup_identity')
                self.boundary.shm_unlink(self.parameters['synthetic_shm'])
            finally:
                os.close(current)
            os.close(self.shm_fd)
            self.shm_fd = None
        self.resolved = True


def private_environment(root, runtime, instance):
    trial = root.path/'trial'
    return {'HOME': str(trial/'home'), 'TMPDIR': str(trial/'tmp'),
            **{'XDG_'+key+'_HOME': str(trial/'xdg'/key.lower())
               for key in ('CONFIG', 'DATA', 'STATE', 'CACHE')},
            'XDG_RUNTIME_DIR': str(trial/'xdg/runtime'),
            'PATH': str(trial/'tools')+':/usr/bin:/bin:/usr/sbin:/sbin',
            'MODELROUTER_OPENCODE_CONFIG_DIR': str(trial/'opencode-config'),
            'MODELROUTER_AUTOSTART_TEST': '1', 'ROUTER_TEST_INSTANCE': '1',
            'ROUTER_TEST_RUNTIME_ROOT': str(runtime),
            'GUI_LIFECYCLE_ROOT': str(trial), 'GUI_LIFECYCLE_INSTANCE': instance}


@dataclass
class Preflight:
    root: OwnedRoot
    app: Path
    runtime: Path
    facts: dict
    binding_raw: bytes
    parameters: dict
    inventory: dict
    channel: NotificationPipe | None = None
    controls: ParentControls | None = None
    native_raw: bytes | None = None
    instance: str = field(default_factory=lambda: uuid.uuid4().hex)
    _armed_guardian: Guardian | None = field(default=None, repr=False)

    def arm_controls(self, guardian, boundary=None, *, entry='paths_only', shared=None):
        """No App launch; fixed actual controls need separate runtime GO."""
        if self.controls is not None or self.channel is not None:
            fail('preflight_replay')
        if guardian.root is not self.root:
            fail('guardian_root_mismatch')
        self._armed_guardian = guardian
        if entry not in ('paths_only','quit','schedule_idle','core_controls'):fail('native_entry_invalid')
        rel_runtime = str(self.runtime.relative_to(self.root.path))
        if shared is None:
            self.controls = ParentControls(self.root, self.parameters, boundary)
            guardian.controls.append(self.controls)  # before fallible setup
            parent_raw = encoded(self.controls.prepare())
            self.root.write(rel_runtime+'/native-parent-controls.json', parent_raw)
        else:
            if shared._armed_guardian is not guardian or shared.runtime!=self.runtime or shared.controls.resolved:
                fail('native_shared_controls')
            self.controls=shared.controls
            parent_raw=self.root.read(rel_runtime+'/native-parent-controls.json')
        self.channel = NotificationPipe(self.root, self.instance, self.facts['gui_sha256'])
        guardian.controls.append(self.channel)
        native = {'schema_version': 1, 'kind': 'native_lifecycle_fixture',
                  'test': True, 'build_mode': MODE, 'binding_sha256': digest(self.binding_raw),
                  'nonce': self.root.nonce, 'app': str(self.app),
                  'gui_sha256': self.facts['gui_sha256'],
                  'source_tree_sha256': self.facts['source_tree_sha256'],
                  'child_policy_sha256': digest(POLICY),
                  'child_policy_parameters_sha256': digest(encoded(self.parameters)),
                  'parent_controls_sha256': digest(parent_raw),
                  'gui_instance': self.instance, 'exit_fd': self.channel.write_fd,
                  'exit_device': self.channel.identity['device'],
                  'exit_inode': self.channel.identity['inode'], 'entry': entry}
        self.native_raw = encoded(native)
        decode(self.native_raw, NATIVE)
        self.root.write(rel_runtime+'/native-gui/'+self.instance+'.json', self.native_raw)
        return native

    def launch_paths_only(self, guardian):
        return self.launch_native(guardian, 'paths_only')

    def launch_native(self, guardian, entry):
        """Fixed first native recipe; Stage3a tests MUST NOT call this method."""
        if guardian.root is not self.root or self._armed_guardian is not guardian:
            fail('guardian_root_mismatch')
        if self.native_raw is None or self.channel is None or self.controls is None:
            fail('preflight_not_armed')
        if entry not in ('paths_only','quit','schedule_idle','core_controls') or decode(self.native_raw,NATIVE)['entry']!=entry:
            fail('native_entry_invalid')
        self.verify_inventory()
        require_native_facts(self.facts)
        wire=guardian._wire
        if wire is None or wire.guardian is not guardian or wire.binding_sha256!=digest(self.binding_raw):
            fail('fixture_coordinator_required')
        gui = self.app/'Contents/MacOS/sluice-gui'
        profile = self.runtime/'native-child.sb'
        env = private_environment(self.root, self.runtime, self.instance)
        command = ['/usr/bin/sandbox-exec', '-f', str(profile), *sandbox_defines(self.parameters), str(gui)]
        env['ROUTER_FIXTURE_LAUNCH_ID']=self.instance
        # CoreFoundation adds this at load unless present; the entry hash covers the whole environment.
        env['__CF_USER_TEXT_ENCODING']='0x%X:0:0'%os.getuid()
        wire_plan={'role':'gui_'+entry,'executable':str(gui),'raw_sha256':self.facts['gui_sha256'],
            'source_tree_sha256':self.facts['source_tree_sha256'],'binding_sha256':digest(self.binding_raw),
            'policy_sha256':digest(POLICY),'argv_sha256':digest(encoded([str(gui)])),
            'env_sha256':digest(encoded(sorted(k+'='+v for k,v in env.items()))),
            'operation_id':'','revision':0,'ordinal':1}
        def coordinate(kind,body):
            return wire.handle(encoded({'schema_version':1,'kind':kind,'nonce':self.root.nonce,
                'sender':self.root.nonce,'launch_id':self.instance,'body':body}),guardian.parent)
        exec_chain = {str(gui): self.facts['gui_sha256'],
                      '/usr/bin/sandbox-exec': digest(read_artifact(Path('/usr/bin/sandbox-exec')))}
        stdout = str((self.runtime/('native-'+self.instance+'.stdout')).relative_to(self.root.path))
        stderr = str((self.runtime/('native-'+self.instance+'.stderr')).relative_to(self.root.path))
        events = str((self.runtime/'native-events.jsonl').relative_to(self.root.path))
        self.root.write(stdout, b''); self.root.write(stderr, b'')
        if events not in self.root.files:self.root.write(events, b'')
        self.root.prearm_child_slot('trial/containment-'+self.root.nonce+'.json')
        self.root.prearm_child_slot('controls/denied-'+self.root.nonce+'.json')
        # Stdio are mutable output objects: retain exact handles, not their empty
        # content hashes, and do not treat future output as immutable source.
        fds=[];owned=[];stdin=None;launch=None
        try:
            stdin=fixed.OwnedFD.open_null()
            for name in (stdout,stderr,events):
                parent,leaf=self.root.parts(name)
                origin=fixed.OwnedFD.open(leaf,os.O_WRONLY|os.O_NOFOLLOW|os.O_CLOEXEC,dir_fd=parent)
                owned.append(origin);fds.append(origin.fd)
            bundle=fixed.FixedStdio(stdin,owned[0],owned[1],self.channel._write)
            scope={'kind':'runtime_actor','outer_root':fixed.root_identity(self.root.path,self.root.fd),
                   'runtime_root':guardian._runtime_identity(self.runtime)}
            direct=guardian._prepare_fixed(bundle,wire_plan,scope,self.instance)
            wire_plan['fd_plan_sha256']=direct['fd_plan_sha256']
            outputs=OwnedOutputs(self.root,dict(zip((stdout,stderr,events),owned)))
            self._outputs=outputs
            guardian.controls.extend((outputs,bundle))
            coordinate('prearm',wire_plan)
            plan = {'role': 'gui_'+entry, 'argv': command, 'env': env,
                    'exec_chain': exec_chain, 'requested_policy_sha256': digest(POLICY),
                    'requested_parameters_sha256': digest(encoded(self.parameters)),
                    'native_sha256': digest(self.native_raw),
                    'stdio': [file_identity(os.fstat(fd)) for fd in fds],
                    'notification': self.channel.identity,
                    'notification_fd': self.channel.write_fd, 'app_inventory': self.inventory,
                    'child_slots': dict(self.root.child_slots),'entry':entry,**direct}
            launch = guardian.prearm('gui_'+entry, plan)
            try:
                handle = subprocess.Popen(command, env=env, cwd=self.root.path/'trial',
                                          stdin=stdin.fd, stdout=fds[0], stderr=fds[1],
                                          pass_fds=(self.channel.write_fd,), close_fds=True,
                                          start_new_session=True)
            except OSError:
                launch.resolved = True  # Popen raised before returning a handle.
                guardian._remember_failure(launch,'popen_failed')
                raise
            guardian.register_started(launch, handle)
            deadline=time.monotonic()+2
            while True:
                current=guardian.observe_during_exec(handle.pid)
                if current is not None and current.get('executable')==str(gui):
                    guardian.observe_exec(launch,str(gui),self.facts['gui_sha256']);break
                if time.monotonic()>=deadline:wire.abort('gui_exec_deadline')
                time.sleep(.005)
            claimed={k:launch.exec_observed[k] for k in wire.IDENTITY}
            response=coordinate('register_started',{'child':claimed})
            # The debug GUI hashes its own and the Core's bytes before child_entry.
            deadline=time.monotonic()+30
            while response['status']!='ack':
                if time.monotonic()>=deadline:wire.abort('gui_ack_deadline')
                time.sleep(.005);response=coordinate('wait_ack',{})
            return launch
        except Exception:
            # After attachment Guardian keeps original handles even on tracking
            # failure. Before attachment no child could have started.
            if 'outputs' not in locals():
                for origin in owned:origin.close()
            raise
        finally:
            if stdin is not None and (launch is None or not launch.started):stdin.close()

    def verify_inventory(self):
        self.root.revalidate()
        actual = {}
        for path in self.app.rglob('*'):
            if path.is_symlink() or not (path.is_dir() or path.is_file()):
                fail('app_special_entry')
            if path.is_file():
                name = str(path.relative_to(self.root.path))
                actual[str(path.relative_to(self.app))] = digest(self.root.read(name))
        if actual != self.inventory:
            fail('app_inventory_changed')
        rel = str(self.runtime.relative_to(self.root.path))
        if self.root.read(rel+'/.lifecycle-fixture.json') != self.binding_raw or self.root.read(rel+'/native-child.sb') != POLICY or self.root.read(rel+'/native-child-parameters.json') != encoded(self.parameters):
            fail('preflight_bytes_changed')

    def assess_containment(self, launch):
        """Consume the actual native result; notifications are not exit proof."""
        owner = launch._owner
        if owner is None or owner.root is not self.root or self._armed_guardian is not owner:
            fail('guardian_root_mismatch')
        try:
            if launch.launch_id in owner._failures:
                fail('gui_assessment_failed')
            summary = self._assess_containment(launch)
            owner._admit_gui_assessment(launch,self,summary)
            return summary
        except Exception:
            owner._remember_failure(launch,'gui_assessment_failed')
            raise

    def _assess_containment(self, launch):
        self.verify_inventory()
        gui = str(self.app/'Contents/MacOS/sluice-gui')
        if (not launch.resolved or launch.exit_status != 0 or not launch.original
                or not launch.exec_observed or launch.exec_observed['executable'] != gui
                or launch.exec_observed['raw_sha256'] != self.facts['gui_sha256']
                or self.native_raw is None):
            fail('preflight_original_exit_unproven')
        fields = {'schema_version','test','build_mode','nonce','gui_instance','pid','sequence',
                  'exit_observation_lost','wall_ms','monotonic_elapsed_ms','binding_sha256',
                  'native_sha256','requested_child_policy_sha256',
                  'requested_child_policy_parameters_sha256','registry','registry_is_live_proof',
                  'kind','value'}
        rel = str(self.runtime.relative_to(self.root.path))
        if (self.native_raw != self.root.read(rel+'/native-gui/'+self.instance+'.json')
                or digest(self.native_raw) != launch.plan.get('native_sha256')):
            fail('native_object_changed')
        events = self.root.read(rel+'/native-events.jsonl')
        if not 0 < len(events) <= 1024*1024 or not events.endswith(b'\n') or len(events.splitlines()) > 128:
            fail('native_events_size')
        rows = [(raw,_product_json(raw)) for raw in events.splitlines()]
        selected = [(raw,item) for raw,item in rows if item['kind'] == 'containment_controls' and item['gui_instance']==self.instance]
        if len(selected) != 1:
            fail('containment_record_count')
        raw,item = selected[0]
        item=decode(raw, fields, nullable={'registry','release_error','created'})
        if (type(item['schema_version']) is not int or item['schema_version'] != 1
                or item['test'] is not True or item['build_mode'] != MODE
                or item['nonce'] != self.root.nonce or item['gui_instance'] != self.instance
                or item['pid'] != launch.original['pid']
                or item['binding_sha256'] != digest(self.binding_raw)
                or item['native_sha256'] != digest(self.native_raw)
                or item['requested_child_policy_sha256'] != digest(POLICY)
                or item['requested_child_policy_parameters_sha256'] != digest(encoded(self.parameters))
                or item['kind'] != 'containment_controls'
                or decode(self.native_raw,NATIVE)['entry']=='paths_only' and item['registry'] is not None
                or item['registry_is_live_proof'] is not False):
            fail('containment_envelope')
        value = decode(encoded(item['value']), {'bootstrap','shm','outside','inside','parent_positive','pass','scope'}, nullable={'release_error','created'})
        if not isinstance(value['bootstrap'], list) or len(value['bootstrap']) != 3:
            fail('containment_bootstrap')
        codes = []
        for index,outcome in enumerate(value['bootstrap'] + [value['shm'],value['outside'],value['inside']]):
            outcome = decode(encoded(outcome), {'kind','code','release_error','created'}, nullable={'release_error','created'})
            if type(outcome['code']) is not int or outcome['release_error'] is not None or index < 5 and outcome['created'] is not None:
                fail('containment_result')
            codes.append(outcome['code'])
        kinds = [v['kind'] for v in value['bootstrap']+[value['shm'],value['outside'],value['inside']]]
        # containment_pass below binds an unknown kind to a service the parent also found absent.
        if kinds[:1]+kinds[2:] != ['denied']*4+['allowed'] or kinds[1] not in ('denied','unknown'):
            fail('containment_not_denied')
        parent_raw = self.root.read(rel+'/native-parent-controls.json')
        native = decode(self.native_raw, NATIVE)
        if digest(parent_raw) != native['parent_controls_sha256']:
            fail('parent_controls_changed')
        parent = decode(parent_raw, PARENT_CONTROLS)
        if (type(parent['schema_version']) is not int or parent['schema_version'] != 1
                or parent['test'] is not True or parent['nonce'] != self.root.nonce
                or parent['outer_root'] != str(self.root.path)
                or parent['requested_policy_sha256'] != digest(POLICY)
                or parent['requested_parameters_sha256'] != digest(encoded(self.parameters))
                or not isinstance(parent['bootstrap'],list) or len(parent['bootstrap']) != 3
                or any(type(v) is not int for v in parent['bootstrap']+[parent['shm'],parent['outside'],parent['inside']])):
            fail('parent_controls_invalid')
        passed = containment_pass(parent, {'bootstrap':codes[:3], 'shm':codes[3], 'outside':codes[4], 'inside':codes[5]})
        if not passed or value['parent_positive'] is not True or value['pass'] is not True:
            fail('containment_controls_failed')
        self.root.accept_child_slot('trial/containment-'+self.root.nonce+'.json', value['inside']['created'])
        return {'pass': True, 'scope': 'fixed paired controls only',
                'global_confinement': 'UNKNOWN', 'daemon_audit_semantics': 'UNKNOWN',
                'requested_policy_sha256': digest(POLICY), 'observed_envelope_sha256': digest(raw)}


def build_preflight(path, gui_path, router_path, contract_path, endpoints, source_manifest):
    """Assemble supplied actual built bytes; never builds/signs/downloads/execs.

    Only proven unsigned router inputs reach the existing release code-identity
    owner. Signed-code inspection needs a future fixed owned inspector and is
    deliberately unsupported before any copy/subprocess/ambient temporary path.
    """
    gui, router, contract_raw = map(read_artifact, (gui_path, router_path, contract_path))
    if b'LC_CODE_SIGNATURE' in macho_sections(router):
        fail('signed_inspection_unsupported')
    facts = compiled_identity(gui, router)
    if not isinstance(source_manifest, bytes) or digest(source_manifest) != facts['source_tree_sha256']:
        fail('source_manifest_mismatch')
    contract = decode(contract_raw, {'schema_version', 'version', 'commit',
        'code_sha256', 'os', 'arch', 'min_system', 'manager_ipc', 'capabilities',
        'control_contract', 'formats', 'pairing'})
    if contract['schema_version'] != 1 or contract['version'] != facts['version'] or contract['commit'] != facts['commit'] or contract['os'] != 'darwin' or contract['arch'] != 'arm64' or not hex_value(contract['code_sha256'], 64):
        fail('contract_identity')
    root = OwnedRoot(path, uuid.uuid4().hex)
    root.write('compiled-source-manifest.json', source_manifest)
    for name in ('controls', 'trial', 'trial/home', 'trial/home/runtime',
                 'trial/home/runtime/native-gui', 'trial/state', 'trial/tmp',
                 'trial/xdg', 'trial/xdg/config', 'trial/xdg/data', 'trial/xdg/state',
                 'trial/xdg/cache', 'trial/xdg/runtime', 'trial/native',
                 'trial/native/logs', 'trial/native/caches', 'trial/opencode-config', 'trial/tools'):
        root.mkdir(name)
    trial, runtime = root.path/'trial', root.path/'trial/home/runtime'
    parameters = validate_parameters({'schema_version': 1, 'nonce': root.nonce,
        'writable_root': str(trial), 'control_root': str(root.path/'controls'),
        'synthetic_shm': '/mrt12'+root.nonce[:8], **endpoints})
    app_rel = 'trial/原生 生命周期 '+root.nonce[:8]+'.app'
    for name in (app_rel, app_rel+'/Contents', app_rel+'/Contents/MacOS', app_rel+'/Contents/Resources'):
        root.mkdir(name)
    runtime_st = os.fstat(root.directories['trial/home/runtime'])
    binding = {'schema_version': 1, 'test': True, 'build_mode': MODE,
        'nonce': root.nonce, 'trial_root': str(trial), 'home': str(trial/'home'),
        'runtime_root': str(runtime), 'config_path': str(trial/'config.toml'),
        'state_dir': str(trial/'state'), 'device': runtime_st.st_dev,
        'inode': runtime_st.st_ino, 'uid': os.getuid()}
    binding_raw = encoded(binding)
    root.write('trial/home/runtime/.lifecycle-fixture.json', binding_raw)
    root.write('trial/home/runtime/native-child.sb', POLICY)
    root.write('trial/home/runtime/native-child-parameters.json', encoded(parameters))
    root.write('trial/config.toml', ('schema_version = 4\n[server]\ndata_addr = '+
        json.dumps(parameters['data_endpoint'])+'\ncontrol_addr = '+json.dumps(parameters['control_endpoint'])+'\n').encode())
    root.write(app_rel+'/Contents/MacOS/sluice-gui', gui, executable=True)
    root.write(app_rel+'/Contents/MacOS/sluice', router, executable=True)
    from scripts.release.build_macos import code_sha256
    return _finish_preflight(root, app_rel, runtime, facts, binding_raw, parameters,
                             contract_raw, contract, code_sha256(root.path/app_rel/'Contents/MacOS/sluice'))


def _finish_preflight(root, app_rel, runtime, facts, binding_raw, parameters, contract_raw, contract, code_identity):
    if code_identity != contract['code_sha256']:
        fail('contract_code_identity')
    root.write(app_rel+'/Contents/Resources/core-runtime-contract.json', contract_raw)
    source = {'schema_version': 1, 'kind': 'lifecycle_fixture_app', 'test': True,
        'build_mode': MODE, 'binding_sha256': digest(binding_raw),
        'version': facts['version'], 'source_commit': facts['commit'],
        'source_tree_sha256': facts['source_tree_sha256'], 'source_dirty': True,
        'build_stamp': 'same-source-'+facts['source_tree_sha256'][:16],
        'router_sha256': facts['router_sha256'], 'router_code_sha256': contract['code_sha256'],
        'gui_sha256': facts['gui_sha256'], 'contract_sha256': digest(contract_raw), 'pairing_sha256': contract['pairing']['evidence']}
    decode(encoded(source), FIXTURE_SOURCE)
    root.write(app_rel+'/Contents/Resources/lifecycle-fixture-build.json', encoded(source))
    root.write(app_rel+'/Contents/Info.plist', plistlib.dumps({
        'CFBundleIdentifier': IDENTIFIER, 'CFBundleExecutable': 'sluice-gui',
        'CFBundlePackageType': 'APPL', 'CFBundleName': 'Sluice lifecycle fixture',
        'CFBundleShortVersionString': facts['version'].split('-')[0],
        'CFBundleVersion': '1', 'LSMinimumSystemVersion': contract['min_system']}))
    app = root.path/app_rel
    inventory = {str(p.relative_to(app)): digest(root.read(str(p.relative_to(root.path))))
                 for p in app.rglob('*') if p.is_file()}
    result = Preflight(root, app, runtime, facts, binding_raw, parameters, inventory)
    result.verify_inventory()
    return result


def require_native_facts(facts):
    # Static readers truthfully report CGO0; execution admission needs libproc.
    if facts['go_build_facts'].get('CGO_ENABLED') != '1':
        fail('fixture_native_cgo_required')


@dataclass
class Bootstrap:
    root: OwnedRoot
    app: Path
    runtime: Path
    facts: dict
    binding_raw: bytes
    parameters: dict
    guardian: Guardian
    protocol: GuardianProtocol
    _finished: bool = False
    _describe_attempted: bool = False

    def _validate(self):
        self.root.revalidate()
        if self.protocol.guardian is not self.guardian or self.guardian.root is not self.root:
            fail('bootstrap_guardian_changed')
        if self._finished or self.protocol.aborted:
            fail('bootstrap_closed')
        if self.root.read('trial/home/runtime/.lifecycle-fixture.json') != self.binding_raw:
            fail('bootstrap_binding_changed')
        require_native_facts(self.facts)
        for name,key in [('sluice-gui','gui_sha256'),('sluice','router_sha256')]:
            if digest(self.root.read(str((self.app/'Contents/MacOS'/name).relative_to(self.root.path)))) != self.facts[key]:
                fail('bootstrap_bytes_changed')

    def code_identity(self, raw):
        self._validate()
        if digest(raw) != self.facts['router_sha256']:
            fail('bootstrap_inspector_input')
        if b'LC_CODE_SIGNATURE' in macho_sections(raw):
            result=self.protocol.inspections.get(digest(raw))
            if result is None:result=self.guardian.inspect_code(raw)
            return result['code_sha256']
        from scripts.release.build_macos import unsigned_snapshot_code_sha256
        return unsigned_snapshot_code_sha256(self.app/'Contents/MacOS/sluice')

    def describe_plan(self):
        self._validate()
        executable=str(self.app/'Contents/MacOS/sluice')
        argv=[executable,'supervise','describe']
        env=self.environment()
        # The launch-ID value is replaced after prearm; the plan hashes that
        # exact future value in describe(), not a mutable ambient environment.
        return {'role':'bootstrap_describe','executable':executable,
            'raw_sha256':self.facts['router_sha256'],
            'source_tree_sha256':self.facts['source_tree_sha256'],
            'binding_sha256':digest(self.binding_raw),'policy_sha256':digest(POLICY),
            'argv_sha256':digest(encoded(argv)),
            'env_sha256':digest(encoded(sorted(k+'='+v for k,v in env.items()))),
            'operation_id':'','revision':0,'ordinal':1}

    def environment(self):
        trial=self.root.path/'trial'
        return {'HOME':str(trial/'home'),'TMPDIR':str(trial/'tmp'),
            'ROUTER_TEST_INSTANCE':'1','ROUTER_TEST_RUNTIME_ROOT':str(self.runtime),
            'XDG_CONFIG_HOME':str(trial/'xdg/config'),'XDG_DATA_HOME':str(trial/'xdg/data'),
            'XDG_STATE_HOME':str(trial/'xdg/state'),'XDG_CACHE_HOME':str(trial/'xdg/cache'),
            'XDG_RUNTIME_DIR':str(trial/'xdg/runtime'),'PATH':str(trial/'tools')+':/usr/bin:/bin:/usr/sbin:/sbin',
            'GIT_OPTIONAL_LOCKS':'0'}

    def describe(self):
        """Fixed admitted bootstrap, before final formats/Source15 context."""
        self._validate()
        if self._describe_attempted or self.guardian.launches or self.protocol.keys:fail('bootstrap_describe_replay')
        self._describe_attempted=True
        server=GuardianServer(self.protocol).open()
        self.protocol.configure_runtime(self.runtime,server.path)
        launch_id=uuid.uuid4().hex
        env=dict(self.environment(),ROUTER_FIXTURE_LAUNCH_ID=launch_id)
        plan=self.describe_plan();plan['env_sha256']=digest(encoded(sorted(k+'='+v for k,v in env.items())))
        peer=self.guardian.parent
        def request(kind,body):return self.protocol.handle(encoded({'schema_version':1,'kind':kind,'nonce':self.root.nonce,'sender':self.root.nonce,'launch_id':launch_id,'body':body}),peer)
        directory='bootstrap-describe-'+launch_id;self.root.mkdir(directory)
        owned={};stdin=None;launch=None;outputs=None
        try:
            stdin=fixed.OwnedFD.open_null()
            for name in ('stdout','stderr'):
                path=directory+'/'+name;self.root.write(path,b'')
                parent,leaf=self.root.parts(path)
                owned[path]=fixed.OwnedFD.open(leaf,os.O_WRONLY|os.O_NOFOLLOW|os.O_CLOEXEC,dir_fd=parent)
            stdout=owned[directory+'/stdout'];stderr=owned[directory+'/stderr']
            bundle=fixed.FixedStdio(stdin,stdout,stderr)
            scope={'kind':'bootstrap_describe','outer_root':fixed.root_identity(self.root.path,self.root.fd),
                   'runtime_root':self.guardian._runtime_identity(self.runtime)}
            direct=self.guardian._prepare_fixed(bundle,plan,scope,launch_id)
            plan['fd_plan_sha256']=direct['fd_plan_sha256']
            outputs=OwnedOutputs(self.root,owned);self.guardian.controls.extend((outputs,bundle))
            request('prearm',plan)
            argv=[plan['executable'],'supervise','describe']
            launch=self.guardian.prearm('owned_helper',{'exec_chain':{plan['executable']:plan['raw_sha256']},
                'argv':argv,'env':env,'protocol_launch_id':launch_id,**direct})
            handle=subprocess.Popen(argv,env=env,stdin=stdin.fd,stdout=stdout.fd,stderr=stderr.fd,start_new_session=True)
            self.guardian.register_started(launch,handle)
            claimed={k:launch.original[k] for k in self.protocol.IDENTITY}
            response=request('register_started',{'child':claimed});deadline=time.monotonic()+2
            while response['status']!='ack':
                if time.monotonic()>=deadline:self.protocol.abort('bootstrap_ack_deadline')
                time.sleep(.005);response=request('wait_ack',{})
            status=handle.wait(timeout=2)
            launch.exit_status=status;launch.resolved=True;self.guardian._joined[launch.launch_id]=status
            self.protocol.direct_joined(launch)
            if status!=0:fail('bootstrap_describe_failed')
            outputs.close();bundle.close()
            raw=self.root.read(directory+'/stdout')
            if len(raw)>LIMIT:fail('bootstrap_describe_size')
            self.root.write('bootstrap-describe-result.json',raw)
            return raw
        except BaseException:
            if launch is not None:self.guardian._remember_failure(launch,'bootstrap_describe_failed')
            self.protocol.aborted=True
            if outputs is None:
                for origin in owned.values():origin.close()
            raise
        finally:
            if stdin is not None and (launch is None or not launch.started):stdin.close()

    def finish(self, raw):
        """Consume actual Describe; never invent format or pairing evidence."""
        self._validate()
        if self.root.read('bootstrap-describe-result.json') != raw:
            fail('bootstrap_describe_unowned')
        value=decode(raw,{'build_mode','build','os','arch','min_system',
            'manager_ipc','capabilities','control_contract','formats'})
        build=decode(encoded(value['build']),{'build_id','version','commit','binary_sha256','code_sha256'})
        if value['build_mode']!=MODE or value['os']!='darwin' or value['arch']!='arm64' or build['version']!=self.facts['version'] or build['commit']!=self.facts['commit'] or build['binary_sha256']!=self.facts['router_sha256']:
            fail('bootstrap_describe_identity')
        code=self.code_identity(self.root.read(str((self.app/'Contents/MacOS/sluice').relative_to(self.root.path))))
        if build['code_sha256']!=code:fail('bootstrap_describe_code')
        contract={key:value[key] for key in ('os','arch','min_system','manager_ipc','capabilities','control_contract','formats')}
        contract.update(schema_version=1,version=build['version'],commit=build['commit'],code_sha256=code,
                        pairing={'source_build_id':'','evidence':''})
        result=_finish_preflight(self.root,str(self.app.relative_to(self.root.path)),self.runtime,
            self.facts,self.binding_raw,self.parameters,encoded(contract),contract,code)
        self._finished=True
        return result


def prepare_bootstrap(path, gui_path, router_path, endpoints, source_manifest, *, observer=None):
    """Private compiled-helper context, before signed Describe/formats/Source15.

    No child/tool/socket is started here. The actual fixed route is describe().
    """
    gui,router=map(read_artifact,(gui_path,router_path))
    facts=compiled_identity(gui,router);require_native_facts(facts)
    if not isinstance(source_manifest,bytes) or digest(source_manifest)!=facts['source_tree_sha256']:
        fail('source_manifest_mismatch')
    root=OwnedRoot(path,uuid.uuid4().hex)
    root.write('compiled-source-manifest.json',source_manifest)
    for name in ('controls','trial','trial/home','trial/home/runtime','trial/home/runtime/native-gui',
                 'trial/state','trial/tmp','trial/xdg','trial/xdg/config','trial/xdg/data',
                 'trial/xdg/state','trial/xdg/cache','trial/xdg/runtime','trial/native',
                 'trial/native/logs','trial/native/caches','trial/opencode-config','trial/tools'):
        root.mkdir(name)
    trial=root.path/'trial';runtime=trial/'home/runtime'
    parameters=validate_parameters({'schema_version':1,'nonce':root.nonce,
        'writable_root':str(trial),'control_root':str(root.path/'controls'),
        'synthetic_shm':'/mrt12'+root.nonce[:8],**endpoints})
    st=os.fstat(root.directories['trial/home/runtime'])
    binding=encoded({'schema_version':1,'test':True,'build_mode':MODE,'nonce':root.nonce,
        'trial_root':str(trial),'home':str(trial/'home'),'runtime_root':str(runtime),
        'config_path':str(trial/'config.toml'),'state_dir':str(trial/'state'),
        'device':st.st_dev,'inode':st.st_ino,'uid':os.getuid()})
    root.write('trial/home/runtime/.lifecycle-fixture.json',binding)
    root.write('trial/home/runtime/native-child.sb',POLICY)
    root.write('trial/home/runtime/native-child-parameters.json',encoded(parameters))
    root.write('trial/config.toml',('schema_version = 4\n[server]\ndata_addr = '+json.dumps(parameters['data_endpoint'])+'\ncontrol_addr = '+json.dumps(parameters['control_endpoint'])+'\n').encode())
    app_rel='trial/原生 生命周期 '+root.nonce[:8]+'.app'
    for name in (app_rel,app_rel+'/Contents',app_rel+'/Contents/MacOS',app_rel+'/Contents/Resources'):
        root.mkdir(name)
    root.write(app_rel+'/Contents/MacOS/sluice-gui',gui,executable=True)
    root.write(app_rel+'/Contents/MacOS/sluice',router,executable=True)
    guardian=Guardian(root,observer);protocol=GuardianProtocol(guardian,digest(binding),facts['source_tree_sha256'])
    protocol.register_artifact(root.path/app_rel/'Contents/MacOS/sluice-gui',root.path/app_rel/'Contents/MacOS/sluice')
    protocol.bootstrap_runtime='trial/home/runtime'
    return Bootstrap(root,root.path/app_rel,runtime,facts,binding,parameters,guardian,protocol)


class OwnedOutputs:
    """Retain the originally created mutable stdio handles until child join."""
    def __init__(self, root, handles):
        self.root = root
        self._origins={name:value for name,value in handles.items() if isinstance(value,fixed.OwnedFD)}
        self.handles={name:value.fd if isinstance(value,fixed.OwnedFD) else value for name,value in handles.items()}
        self.original = {name:file_identity(os.fstat(fd)) for name,fd in self.handles.items()}
        self.resolved = False

    def close(self):
        if self.resolved:
            return
        self.root.revalidate()
        for name, fd in self.handles.items():
            original, current = self.original[name], file_identity(os.fstat(fd))
            if any(original[k] != current[k] for k in ('device', 'inode', 'uid', 'mode', 'nlink')):
                fail('stdio_handle_changed')
            parent, leaf = self.root.parts(name)
            reader = os.open(leaf, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC, dir_fd=parent)
            try:
                if file_identity(os.fstat(reader)) != current or current['size'] > 16*1024*1024:
                    fail('stdio_entry_changed')
                with os.fdopen(reader, 'rb', closefd=False) as stream:
                    raw = stream.read(16*1024*1024+1)
                if len(raw) != current['size'] or file_identity(os.fstat(reader)) != current:
                    fail('stdio_grew')
                self.root.files[name] = (current, digest(raw))
            finally:
                os.close(reader)
        for name,fd in self.handles.items():
            if name in self._origins:self._origins[name].close()
            else:os.close(fd)
        self.resolved = True


def send_frame(connection,raw,fds=()):
    if not isinstance(raw,bytes) or not 0<len(raw)<=LIMIT or len(fds)>8:
        fail('fixture_transport_size')
    ancillary=[(socket.SOL_SOCKET,socket.SCM_RIGHTS,array.array('i',fds))] if fds else []
    header=struct.pack('!I',len(raw))
    sent=connection.sendmsg([header],ancillary)
    if sent<=0:fail('fixture_transport_closed')
    connection.sendall(header[sent:]+raw)


def receive_frame(connection):
    # Every received descriptor is ours to close on ANY rejection, including
    # MSG_CTRUNC. Unknown ancillary never grants a numeric descriptor authority.
    received=[];header=b'';body=b''
    def take(count):
        data,ancillary,flags,_=connection.recvmsg(count,socket.CMSG_SPACE(8*array.array('i').itemsize))
        bad=False
        for level,kind,value in ancillary:
            if level!=socket.SOL_SOCKET or kind!=socket.SCM_RIGHTS:
                bad=True;continue
            numbers=array.array('i')
            if len(value)%numbers.itemsize:bad=True
            numbers.frombytes(value[:len(value)//numbers.itemsize*numbers.itemsize])
            received.extend(numbers)
            for fd in numbers:os.set_inheritable(fd,False)
        if bad or flags&(socket.MSG_CTRUNC|socket.MSG_TRUNC) or len(received)>1:
            fail('fixture_transport_ancillary')
        return data
    try:
        while len(header)<4:
            part=take(4-len(header))
            if not part:fail('fixture_transport_truncated')
            header+=part
        size=struct.unpack('!I',header)[0]
        if not 0<size<=LIMIT:fail('fixture_transport_size')
        while len(body)<size:
            part=take(size-len(body))
            if not part:fail('fixture_transport_truncated')
            body+=part
        if take(1):fail('fixture_transport_extra')
        return body,received
    except BaseException as error:
        for fd in received:
            try:os.close(fd)
            except OSError:pass
        if isinstance(error,(OSError,TimeoutError)):raise FixtureError('fixture_transport_io') from error
        raise


def read_snapshot(fd,size,raw_sha256):
    if type(size) is not int or not 32<=size<=256*1024*1024 or not hex_value(raw_sha256,64):
        fail('fixture_snapshot_size')
    before=os.fstat(fd)
    if not stat.S_ISREG(before.st_mode) or before.st_nlink!=1 or before.st_uid!=os.getuid() or before.st_size!=size or fcntl.fcntl(fd,fcntl.F_GETFL)&os.O_ACCMODE!=os.O_RDONLY or os.get_inheritable(fd):
        fail('fixture_snapshot_descriptor')
    raw=os.pread(fd,size+1,0)
    if len(raw)!=size or digest(raw)!=raw_sha256 or file_identity(before)!=file_identity(os.fstat(fd)):
        fail('fixture_snapshot_changed')
    return raw


class GuardianServer:
    """One bounded connection at a time; no process authority from a frame."""
    def __init__(self,protocol):
        self.protocol=protocol;self.root=protocol.root
        self.listener=None;self.path=self.root.path/'controls/guardian.sock'
        self.stopped=threading.Event();self.thread=None;self.original=None;self.resolved=False
    def open(self):
        self.root.revalidate();self.root.parts('controls/guardian.sock')
        if self.listener is not None:fail('fixture_server_replay')
        listener=socket.socket(socket.AF_UNIX,socket.SOCK_STREAM)
        try:
            listener.set_inheritable(False);listener.bind(str(self.path));os.chmod(self.path,0o600)
            self.original=file_identity(self.path.lstat());listener.listen(8);listener.settimeout(.1)
            self.listener=listener
            self.protocol.guardian.controls.append(self)
            self.thread=threading.Thread(target=self.serve,name='fixture-guardian',daemon=True);self.thread.start()
        except BaseException:
            listener.close();raise
        return self
    def peer(self,connection):
        # sys/un.h LOCAL_PEERPID=2 at SOL_LOCAL=0; getpeereid is the public
        # same-user credential boundary. No client-supplied PID is consulted.
        lib=ctypes.CDLL('/usr/lib/libSystem.B.dylib',use_errno=True)
        lib.getpeereid.argtypes=[ctypes.c_int,ctypes.POINTER(ctypes.c_uint),ctypes.POINTER(ctypes.c_uint)]
        lib.getpeereid.restype=ctypes.c_int
        user=ctypes.c_uint();group=ctypes.c_uint()
        if lib.getpeereid(connection.fileno(),ctypes.byref(user),ctypes.byref(group))!=0:fail('fixture_peer_credentials')
        uid=user.value
        pid=struct.unpack('i',connection.getsockopt(0,2,4))[0]
        if uid!=os.getuid():fail('fixture_peer_uid')
        identity=self.protocol.guardian.observer.observe(pid)
        if identity is None or not identity.get('complete') or identity['uid']!=uid:fail('fixture_peer_incomplete')
        return identity
    def serve_one(self,connection):
        fds=[];output=None
        try:
            connection.settimeout(1)
            peer=self.peer(connection);raw,fds=receive_frame(connection)
            response,output=self.protocol.dispatch(raw,peer,fds)
            send_frame(connection,encoded(response),[] if output is None else [output])
            # The reply is delivered; a client that already closed is not a failure.
            try:connection.shutdown(socket.SHUT_WR)
            except OSError as error:
                if error.errno!=errno.ENOTCONN:raise
        except Exception as error:
            self.protocol.aborted=True
            self.protocol.abort_code=self.protocol.abort_code or str(error) or type(error).__name__
        finally:
            for fd in fds:os.close(fd)
            if output is not None:os.close(output)
            connection.close()
    def serve(self):
        while not self.stopped.is_set():
            try:connection,_=self.listener.accept()
            except socket.timeout:continue
            except OSError:
                if not self.stopped.is_set():self.protocol.aborted=True
                break
            self.serve_one(connection)
    def close(self):
        if self.listener is None:return
        self.stopped.set();self.listener.close();self.thread.join(timeout=2)
        if self.thread.is_alive():fail('fixture_server_unjoined')
        self.root.revalidate();self.root.parts('controls/guardian.sock')
        if file_identity(self.path.lstat())!=self.original:fail('fixture_socket_replaced')
        self.path.unlink();self.listener=None;self.resolved=True


# The three-argument entry consumes actual compiler artifacts, not a packaged
# production App or a caller-supplied execution callback. Seed bytes are inputs;
# only this invocation's authenticated A/B/A observations create private pairing.
UPGRADE_INPUT = 'Contents/Resources/native-upgrade-input.json'
SOURCE_INPUT = 'Contents/Resources/native-upgrade-source.json'
SEED_FILES = ('config.toml', 'state/router.json', 'state/data-token',
              'state/control-token', 'state/session-hmac-key', 'state/credential-key',
              'state/router.db')
# A seed is measured before any run, so it must already be in the protected
# spelling the current Core writes. A plaintext seed would be converted during
# the first run and could never satisfy the exact-byte seed comparisons.
# Keep actual owners alive after a failed cleanup; a result path is not custody.
# A subsequent invocation is refused rather than layering another native run.
_retained_native_runs = []


def _product_json(raw):
    def pairs(items):
        result={}
        for key,value in items:
            if key in result:fail('native_response_duplicate')
            result[key]=value
        return result
    if not isinstance(raw,bytes) or not 0<len(raw)<=LIMIT:fail('native_response_size')
    try:return json.loads(raw,object_pairs_hook=pairs,parse_constant=lambda _:fail('native_response_nonfinite'))
    except (ValueError,UnicodeError):fail('native_response_invalid')


def admit_seed_database(path, raw):
    """Read-only prerequisite check of the admitted closed seed, not runtime proof."""
    def closed_snapshot():
        for suffix in ('-wal','-shm','-journal'):
            try:os.lstat(str(path)+suffix)
            except FileNotFoundError:continue
            fail('native_fixture_seed_database_not_closed')
        if read_artifact(path)!=raw:fail('native_fixture_seed_database_changed')
    closed_snapshot()
    if not 100<=len(raw)<=32*1024*1024 or not raw.startswith(b'SQLite format 3\0'):
        fail('native_fixture_seed_database_invalid')
    database=None
    try:
        # immutable avoids even read-only SQLite creating/reading WAL sidecars.
        # Input bytes and sidecar absence are revalidated after closing SQLite.
        # This works on Python 3.9 without Connection.deserialize or temp copies.
        database=sqlite3.connect(path.as_uri()+'?mode=ro&immutable=1',uri=True)
        deadline=time.monotonic()+3
        remaining=100000
        def bounded():
            nonlocal remaining
            remaining-=1
            return int(remaining<=0 or time.monotonic()>=deadline)
        database.set_progress_handler(bounded,1000)
        database.execute('PRAGMA query_only=ON')
        database.execute('PRAGMA trusted_schema=OFF')
        if database.execute('PRAGMA integrity_check(1)').fetchall()!=[('ok',)]:
            fail('native_fixture_seed_database_invalid')
        for table in ('request_records','session_bindings'):
            schema=database.execute('SELECT type, sql FROM sqlite_master WHERE name=?',(table,)).fetchall()
            if len(schema)!=1 or schema[0][0]!='table' or not isinstance(schema[0][1],str) or re.match(r'CREATE\s+TABLE\b',schema[0][1],re.I) is None:
                fail('native_fixture_seed_database_tables')
            rows=database.execute('SELECT 1 FROM '+table+' LIMIT 65').fetchall()
            if not 0<len(rows)<=64:fail('native_fixture_seed_database_rows')
    except sqlite3.Error:
        fail('native_fixture_seed_database_invalid')
    finally:
        if database is not None:database.close()
    closed_snapshot()


def upgrade_inputs(old_app,candidate_app,work):
    """Read-only admission, before root creation, listener or subprocess."""
    if os.uname().sysname!='Darwin' or os.uname().machine!='arm64':fail('native_darwin_arm64_required')
    apps=[canonical_path(str(Path(p))) for p in (old_app,candidate_app)]
    destination=canonical_path(str(Path(work)))
    if apps[0]==apps[1] or any(destination.is_relative_to(p) or p.is_relative_to(destination) for p in apps):
        fail('native_upgrade_paths_overlap')
    artifacts=[]
    for app in apps:
        if not app.is_dir() or app.is_symlink():fail('native_fixture_app_required')
        gui=read_artifact(app/'Contents/MacOS/sluice-gui')
        router=read_artifact(app/'Contents/MacOS/sluice')
        facts=compiled_identity(gui,router);require_native_facts(facts)
        source=read_artifact(app/SOURCE_INPUT)
        if digest(source)!=facts['source_tree_sha256']:fail('native_fixture_source_required')
        marker=decode(read_artifact(app/UPGRADE_INPUT),{'schema_version','kind','test','source_sha256','seed_sha256'})
        if (marker['schema_version']!=1 or marker['kind']!='native_upgrade_fixture_input' or marker['test'] is not True
                or marker['source_sha256']!=digest(source) or not hex_value(marker['seed_sha256'],64)):
            fail('native_fixture_input_required')
        artifacts.append({'gui':gui,'router':router,'facts':facts,'source':source,'input':marker})
    a,b=artifacts
    if (a['source']!=b['source'] or a['facts']['commit']!=b['facts']['commit']
            or a['facts']['version']==b['facts']['version'] or a['facts']['router_sha256']==b['facts']['router_sha256']):
        fail('native_fixture_same_source_distinct_builds_required')
    seed_root=apps[0]/'Contents/Resources/native-upgrade-seed'
    seed={name:read_artifact(seed_root/name) for name in SEED_FILES}
    seed_hash=digest(encoded({name:digest(raw) for name,raw in seed.items()}))
    if any(item['input']['seed_sha256']!=seed_hash for item in artifacts):fail('native_fixture_seed_digest')
    if any(len(raw)>32*1024*1024 for raw in seed.values()):fail('native_fixture_seed_size')
    try:config=seed['config.toml'].decode()
    except UnicodeError:fail('native_fixture_seed_config')
    if config.count('@DATA_ENDPOINT@')!=1 or config.count('@CONTROL_ENDPOINT@')!=1:
        fail('native_fixture_seed_endpoints')
    for name in ('data-token','control-token'):
        if re.fullmatch(rb'[A-Za-z0-9_-]{43}',seed['state/'+name]) is None:fail('native_fixture_seed_token')
    if len(seed['state/session-hmac-key'])!=32:fail('native_fixture_seed_hmac')
    if len(seed['state/credential-key'])!=32:fail('native_fixture_seed_credential_key')
    try:router=json.loads(seed['state/router.json'])
    except (ValueError,UnicodeError):fail('native_fixture_seed_router')
    # Reuse the single protected-spelling owner so admission and smoke_upgrade
    # agree on what the current Core may legitimately write.
    from scripts.release.smoke import _protected_router_shape
    if _protected_router_shape(router) is None:fail('native_fixture_seed_router')
    admit_seed_database(seed_root/'state/router.db',seed['state/router.db'])
    # Ordinary signed Apps cannot satisfy the positive compiled stamp above.
    # No application bytes are changed here, and no preexisting pair is trusted.
    parent=open_directory(destination.parent);os.close(parent)
    if destination.exists():fail('native_upgrade_work_must_be_new')
    return artifacts,seed,seed_hash


class NativeUpgrade:
    """One fixed happy path, with Guardian-owned manager and native GUI actors.

    It intentionally does not exercise a GUI-origin manager losing its parent.
    Product effects remain the existing manager protocol and compiled UI controls.
    """
    def __init__(self, artifacts, seed, seed_hash, work):
        self.artifacts=artifacts;self.seed=seed;self.seed_hash=seed_hash;self.work=work
        self.bootstrap=None;self.manager=None;self.native=[];self.assessed=False
        self.readability_proof=None;self.cleanup_result=None

    def _wait(self, predicate, seconds, code):
        end=time.monotonic()+seconds
        while time.monotonic()<end:
            if self.wire.aborted:fail('native_coordinator_aborted:'+str(self.wire.abort_code))
            value=predicate()
            if value:return value
            time.sleep(.05)
        fail(code)

    def _join(self, launch, timeout=35):
        # No Popen poll/wait precedes original child capture + completed ACK.
        status=launch.handle.wait(timeout=timeout)
        launch.exit_status=status;launch.resolved=True;self.guardian._joined[launch.launch_id]=status
        self.wire.direct_joined(launch)
        if hasattr(launch,'_outputs'):launch._outputs.close()
        if status!=0:
            self.guardian._remember_failure(launch,'native_nonzero_exit');fail('native_nonzero_exit')

    def _normal_end(self, launch):
        self.guardian.verify_plan(launch)
        now=self.guardian.observer.observe(launch.handle.pid)
        if cleanup_decision({'started':True},launch.exec_observed or launch.original,now)!='signal':
            fail('native_direct_stop_identity')
        launch.handle.send_signal(signal.SIGTERM)
        self._join(launch)

    def _go(self, recipe, artifact, app, *, staged=None):
        """Fixed existing roles/argv only; no public arbitrary-process API."""
        facts=artifact['facts'];executable=app/'Contents/MacOS/sluice'
        if recipe=='describe':role='bootstrap_describe';args=['supervise','describe']
        elif recipe=='prepare':role='bootstrap_prepare';args=['supervise','bootstrap','--source-app',str(app)]
        elif recipe=='manager':
            role='manager';executable=staged
            if executable is None or executable.parent.parent!=self.runtime/'versions' or executable.name!='sluice':
                fail('native_staged_manager_path')
            args=['supervise','run','--test-runtime-root',str(self.runtime)]
        elif recipe=='readability':
            role='core';executable=staged
            if executable is None or executable.parent.parent!=self.runtime/'versions' or executable.name!='sluice':
                fail('native_staged_readability_path')
            args=['--config',str(self.trial/'config.toml'),'--state-dir',str(self.trial/'state'),'serve']
        else:fail('native_recipe_invalid')
        if digest(read_artifact(executable))!=facts['router_sha256']:fail('native_recipe_bytes')
        launch_id=uuid.uuid4().hex
        env=dict(self.bootstrap.environment(),ROUTER_FIXTURE_LAUNCH_ID=launch_id)
        argv=[str(executable),*args]
        plan={'role':role,'executable':str(executable),'raw_sha256':facts['router_sha256'],
            'source_tree_sha256':facts['source_tree_sha256'],'binding_sha256':digest(self.bootstrap.binding_raw),
            'policy_sha256':digest(POLICY),'argv_sha256':digest(encoded(argv)),
            'env_sha256':digest(encoded(sorted(k+'='+v for k,v in env.items()))),
            'operation_id':launch_id if role=='core' else '', 'revision':1 if role=='core' else 0,
            'ordinal':1 if role in ('core','manager') else len(self.guardian.launches)+1}
        command=['/usr/bin/sandbox-exec','-f',str(self.runtime/'native-child.sb'),*sandbox_defines(self.bootstrap.parameters),*argv]
        directory='native-go-'+launch_id;self.root.mkdir(directory)
        origins={};stdin=None;launch=None
        try:
            stdin=fixed.OwnedFD.open_null()
            for name in ('stdout','stderr'):
                relative=directory+'/'+name;self.root.write(relative,b'')
                parent,leaf=self.root.parts(relative)
                origins[relative]=fixed.OwnedFD.open(leaf,os.O_WRONLY|os.O_NOFOLLOW|os.O_CLOEXEC,dir_fd=parent)
            stdout,stderr=origins.values();bundle=fixed.FixedStdio(stdin,stdout,stderr)
            scope={'kind':'bootstrap_describe' if role=='bootstrap_describe' else 'runtime_actor','outer_root':fixed.root_identity(self.root.path,self.root.fd),
                   'runtime_root':self.guardian._runtime_identity(self.runtime)}
            direct=self.guardian._prepare_fixed(bundle,plan,scope,launch_id);plan['fd_plan_sha256']=direct['fd_plan_sha256']
            outputs=OwnedOutputs(self.root,origins);self.guardian.controls.extend((outputs,bundle))
            def coordinate(kind,body):
                return self.wire.handle(encoded({'schema_version':1,'kind':kind,'nonce':self.root.nonce,
                    'sender':self.root.nonce,'launch_id':launch_id,'body':body}),self.guardian.parent)
            coordinate('prearm',plan)
            chain={str(executable):facts['router_sha256'],'/usr/bin/sandbox-exec':digest(read_artifact(Path('/usr/bin/sandbox-exec')))}
            launch=self.guardian.prearm('owned_helper',{'argv':command,'env':env,'exec_chain':chain,**direct})
            launch._outputs=outputs;launch._stdout=directory+'/stdout'
            handle=subprocess.Popen(command,env=env,cwd=self.trial,stdin=stdin.fd,stdout=stdout.fd,
                stderr=stderr.fd,close_fds=True,start_new_session=True)
            self.guardian.register_started(launch,handle)
            self._wait(lambda: (self.guardian.observe_during_exec(handle.pid) or {}).get('executable')==str(executable),2,'native_exec_timeout')
            self.guardian.observe_exec(launch,str(executable),facts['router_sha256'])
            reply=coordinate('register_started',{'child':{k:launch.exec_observed[k] for k in self.wire.IDENTITY}})
            if reply['status']!='ack':self._wait(lambda:coordinate('wait_ack',{})['status']=='ack',2,'native_ack_timeout')
            return launch
        except BaseException:
            if launch is not None:self.guardian._remember_failure(launch,'native_launch_failed')
            else:
                for origin in origins.values():origin.close()
                if stdin is not None:stdin.close()
            raise

    def _result(self, launch):
        self._join(launch)
        return _product_json(self.root.read(launch._stdout))

    def _rpc(self, method, payload=None, status=None):
        request={'v':1,'id':uuid.uuid4().hex,'method':method,'payload':payload or {}}
        if status is not None:
            request['expected_revision']=status['revision']
            if method in ('stop','schedule_idle_restart'):request['expected_core']=status['core']['identity']
        raw=encoded(request)
        with socket.socket(socket.AF_UNIX,socket.SOCK_STREAM) as connection:
            connection.settimeout(3);connection.connect(str(self.runtime/'manager.sock'))
            # Actual local peer must be the original direct manager, not a path/PID report.
            peer=GuardianServer(self.wire).peer(connection)
            if not self.wire._same(peer,self.manager.exec_observed or self.manager.original):fail('native_manager_peer')
            send_frame(connection,raw);body,fds=receive_frame(connection)
            for fd in fds:os.close(fd)
            if fds:fail('native_manager_descriptor')
        response=_product_json(body)
        if set(response)!={'v','id','result','error'} or response['v']!=1 or response['id']!=request['id']:
            fail('native_manager_reply')
        if response['error'] is not None:fail('native_manager_refused:'+str(response['error'].get('code')))
        if not isinstance(response['result'],dict):fail('native_manager_refused')
        return request['id'],response['result']

    def _status(self):
        _,result=self._rpc('status')
        if set(result)!={'kind','status'} or result['kind']!='status':fail('native_manager_status')
        status=result['status']
        if status['manager_build']['binary_sha256']!=self.artifacts[0]['facts']['router_sha256'] or status['auto_policy']['enabled']:
            fail('native_manager_identity_or_auto_policy')
        return status

    def _action(self, method, payload, status=None):
        operation,result=self._rpc(method,payload,status or self._status())
        if result.get('kind')!='accepted' or result.get('operation_id')!=operation:fail('native_action_ack')
        def complete():
            current=self._status()
            receipt=next((x for x in current['recent_commands'] if x['id']==operation),None)
            if receipt and receipt['state']=='failed':fail('native_action_failed')
            return current if receipt and receipt['state']=='completed' else None
        return self._wait(complete,45,'native_action_timeout')

    def _database(self):
        path=self.trial/'state/router.db'
        if path.is_symlink() or path.stat().st_size>32*1024*1024:fail('native_seed_database')
        with sqlite3.connect(path.as_uri()+'?mode=ro',uri=True) as db:
            if db.execute('PRAGMA integrity_check').fetchall()!=[('ok',)]:fail('native_database_integrity')
            result={}
            for table in ('request_records','session_bindings'):
                rows=db.execute('SELECT * FROM '+table+' LIMIT 65').fetchall()
                if not 0<len(rows)<=64:fail('native_seed_nonempty_bounded_required')
                result[table]=sorted([repr(row) for row in rows])
            return result

    def _readability(self, artifact, app, staged):
        from scripts.release.smoke import _get
        launch=self._go('readability',artifact,app,staged=staged)
        port=int(self.bootstrap.parameters['control_endpoint'].split(':')[1])
        token=self.seed['state/control-token'].decode()
        def ready():
            try:raw=_get(port,'/api/v3/snapshot',token)
            except (OSError,TimeoutError):return None
            snapshot=_product_json(raw);core=snapshot.get('core',{})
            if core.get('pid')!=launch.handle.pid or core.get('version')!=artifact['facts']['version'] or core.get('commit')!=artifact['facts']['commit']:
                fail('native_readability_core_identity')
            if snapshot.get('data_state')!='ready':return None
            return snapshot
        snapshot=self._wait(ready,15,'native_readability_timeout')
        # The actual Core opened config, credentials, migrations and sessions;
        # authenticated projections plus unchanged rows are required each time.
        if not snapshot.get('sessions') or not snapshot.get('recent_requests'):fail('native_seed_not_projected')
        self._normal_end(launch)
        database=self._database()
        for name,raw in self.seed.items():
            if name in ('config.toml','state/router.db'):continue
            if not os.path.lexists(self.trial/name) or read_artifact(self.trial/name)!=raw:
                fail('native_seed_credentials_changed')
        return {'launch_id':launch.launch_id,'snapshot_sha256':digest(encoded(snapshot)),'database':database,
            'raw_sha256':artifact['facts']['router_sha256'],'version':artifact['facts']['version'],
            'actual_executable':str(staged)}

    def _native(self, preflight, entry, shared=None):
        preflight.arm_controls(self.guardian,entry=entry,shared=shared)
        launch=self.guardian.launch_product(preflight,entry);self.native.append((preflight,launch))
        self._join(launch,{'schedule_idle':110,'core_controls':180}.get(entry,25))
        preflight._outputs.close()
        containment=preflight.assess_containment(launch)
        rows=[_product_json(raw) for raw in self.root.read('trial/home/runtime/native-events.jsonl').splitlines()]
        rows=[row for row in rows if row.get('gui_instance')==preflight.instance]
        for index,row in enumerate(rows):
            if (row.get('sequence')!=index or row.get('pid')!=launch.original['pid']
                    or row.get('nonce')!=self.root.nonce or row.get('native_sha256')!=digest(preflight.native_raw)
                    or row.get('binding_sha256')!=digest(preflight.binding_raw) or row.get('exit_observation_lost')!=0):
                fail('native_event_identity')
        if any(row['kind']=='renderer_failed' for row in rows):fail('native_renderer_failed')
        kinds=[row['kind'] for row in rows]
        if not all(kind in kinds for kind in ('native_store','renderer_mounted','renderer_observed')):
            fail('native_rendered_receipt_required')
        store=next(row['value'] for row in rows if row['kind']=='native_store')
        if store!={'persistent':False,'restorable':False,'frame_autosave':False}:fail('native_store_receipt')
        channel=preflight.channel
        while True:
            try:raw=os.read(channel.read_fd,4096)
            except BlockingIOError:break
            if not raw:break
            channel.observation.feed(raw)
        channel.observation.eof()
        if channel.observation.lost or ord('Q') not in channel.observation.events:
            fail('native_ordinary_quit_required')
        observed=[row['value'] for row in rows if row['kind'] in ('renderer_mounted','renderer_observed')]
        steps=None
        if entry=='core_controls':steps=core_control_steps(rows,self.artifacts[0]['facts']['router_sha256'])
        if entry=='schedule_idle':
            if (observed[0]['core_build']['binary_sha256']!=self.artifacts[0]['facts']['router_sha256']
                    or observed[-1]['core_build']['binary_sha256']!=self.artifacts[1]['facts']['router_sha256']
                    or observed[-1]['snapshot']['status']['job']['state']!='completed'):
                fail('native_reconnect_and_switch_unproven')
        self.root.write('native-assessment-'+launch.launch_id+'.json',encoded({'containment':containment,'entry':entry,
            'observations':observed,'manager_origin':'guardian_direct','gui_parent_loss':'NOT_RUN'}))
        return steps if entry=='core_controls' else observed

    def _remove_owned(self, relative):
        # Only an already read/verified Guardian-created or accepted slot object.
        self.root.read(relative)
        parent,leaf=self.root.parts(relative);os.unlink(leaf,dir_fd=parent);del self.root.files[relative]

    def _move_app(self, source, destination):
        old=str(source.relative_to(self.root.path));new=str(destination.relative_to(self.root.path))
        self.root.revalidate()
        src_parent,src_leaf=self.root.parts(old);dst_parent,dst_leaf=self.root.parts(new)
        if destination.exists():fail('native_replacement_destination_exists')
        os.rename(src_leaf,dst_leaf,src_dir_fd=src_parent,dst_dir_fd=dst_parent)
        for mapping in (self.root.directories,self.root.files):
            for name in list(mapping):
                if name==old or name.startswith(old+'/'):mapping[new+name[len(old):]]=mapping.pop(name)
        self.root.revalidate()

    def run(self, *, readability_source=None, core_controls=False):
        ports=[]
        for _ in range(3):
            with socket.socket() as listener:
                listener.bind(('127.0.0.1',0));port=listener.getsockname()[1]
                if port in ports:fail('native_endpoint_collision')
                ports.append(port)
        endpoints=dict(zip(('data_endpoint','control_endpoint','fake_endpoint'),['127.0.0.1:'+str(p) for p in ports]))
        a,b=self.artifacts
        # Input admission already read the same artifacts. Recheck before the
        # canonical bootstrap copies them and starts its admitted Describe.
        boot=prepare_bootstrap(self.work,a['app']/'Contents/MacOS/sluice-gui',
            a['app']/'Contents/MacOS/sluice',endpoints,a['source'])
        self.bootstrap=boot;self.root=boot.root;self.guardian=boot.guardian;self.wire=boot.protocol
        if boot.facts!=a['facts']:fail('native_source_changed_after_preflight')
        self.runtime=boot.runtime;self.trial=self.root.path/'trial'
        pa=boot.finish(boot.describe())
        app_b=self.trial/'候选 B.app';relative=str(app_b.relative_to(self.root.path))
        for part in ('','/Contents','/Contents/MacOS','/Contents/Resources'):self.root.mkdir(relative+part)
        self.root.write(relative+'/Contents/MacOS/sluice-gui',b['gui'],executable=True)
        self.root.write(relative+'/Contents/MacOS/sluice',b['router'],executable=True)
        self.wire.register_artifact(app_b/'Contents/MacOS/sluice-gui',app_b/'Contents/MacOS/sluice')
        description=self._result(self._go('describe',b,app_b))
        build=description.get('build',{})
        if (description.get('build_mode')!=MODE or build.get('binary_sha256')!=b['facts']['router_sha256']
                or build.get('version')!=b['facts']['version'] or build.get('commit')!=b['facts']['commit']):
            fail('native_candidate_description')
        # Seed is explicitly synthetic. Copy only its closed file inventory.
        self._remove_owned('trial/config.toml')
        for name,raw in self.seed.items():
            if name=='config.toml':raw=raw.replace(b'@DATA_ENDPOINT@',endpoints['data_endpoint'].encode()).replace(b'@CONTROL_ENDPOINT@',endpoints['control_endpoint'].encode())
            self.root.write('trial/'+name,raw)
        contract={key:description[key] for key in ('os','arch','min_system','manager_ipc','capabilities','control_contract','formats')}
        contract.update(schema_version=1,version=build['version'],commit=build['commit'],code_sha256=build['code_sha256'],
            pairing={'source_build_id':'','evidence':''})
        if readability_source is None:
            # Stage both exact binaries WITHOUT pairing in this separate root.
            # No published version is changed when the later native root gains
            # its pair: each root has its own binding and immutable version tree.
            _finish_preflight(self.root,relative,self.runtime,b['facts'],boot.binding_raw,boot.parameters,
                encoded(contract),contract,build['code_sha256'])
            ca=self._result(self._go('prepare',a,pa.app));cb=self._result(self._go('prepare',b,app_b))
            before=self._database();proof=[]
            for artifact,app,candidate in ((a,pa.app,ca),(b,app_b,cb),(a,pa.app,ca)):
                result=self._readability(artifact,app,Path(candidate['path']))
                if result['database']!=before:fail('native_readability_rows_changed')
                proof.append(result)
            self.wire.seal()
            if self.wire.unresolved():fail('native_readability_actors_unresolved')
            self.readability_proof={'seed_sha256':self.seed_hash,'runs':proof,'root':str(self.root.path),
                'binding_sha256':digest(boot.binding_raw),'source_tree_sha256':a['facts']['source_tree_sha256'],
                'config_sha256':digest(read_artifact(self.trial/'config.toml')),
                'endpoints':endpoints,'formal_pairing':False}
            self.root.write('private-readability.json',encoded(self.readability_proof))
            return {'status':'PASS','native_gui_installation':'NOT_RUN','root':str(self.root.path)}
        data=readability_source
        if (not isinstance(data,NativeUpgrade) or data.readability_proof is None
                or not data.cleanup_result or not data.cleanup_result['pass'] or data.wire.unresolved()
                or data.seed_hash!=self.seed_hash or data.artifacts!=self.artifacts
                or data.root.read('private-readability.json')!=encoded(data.readability_proof)):
            fail('native_actual_readability_owner_required')
        for run in data.readability_proof['runs']:
            actor=data.wire.actors[run['launch_id']]
            if not actor.get('exited') or data.guardian._joined.get(run['launch_id'])!=0:
                fail('native_readability_original_wait_missing')
        self.root.write('private-readability-origin.json',encoded(data.readability_proof))
        pair={'schema_version':1,'kind':'lifecycle_fixture_pair','test':True,'binding_sha256':digest(boot.binding_raw),
            'source_build_id':a['facts']['commit']+'-'+a['facts']['router_sha256'],
            'target_binary_sha256':b['facts']['router_sha256'],'source_tree_sha256':b['facts']['source_tree_sha256'],
            'seed_sha256':self.seed_hash,'forward_readable':True,'backward_readable':True}
        pair_raw=encoded(pair);pair_hash=digest(pair_raw)
        self.root.write('private-pair-origin.json',encoded({'pair_sha256':pair_hash,
            'use_binding_sha256':digest(boot.binding_raw),'measurement_binding_sha256':data.readability_proof['binding_sha256'],
            'measurement_root':str(data.root.path),'measurement_receipt_sha256':digest(encoded(data.readability_proof)),
            'source_tree_sha256':a['facts']['source_tree_sha256'],'seed_template_sha256':self.seed_hash,
            'a_raw_sha256':a['facts']['router_sha256'],'b_raw_sha256':b['facts']['router_sha256'],
            'native_config_sha256':digest(read_artifact(self.trial/'config.toml')),
            'native_endpoints':endpoints,'config_relocation':'only the two explicit endpoint placeholders',
            'formal_pairing':False}))
        self.root.mkdir('trial/home/runtime/fixture-pairing')
        self.root.write('trial/home/runtime/fixture-pairing/'+pair_hash+'.json',pair_raw)
        contract['pairing']={'source_build_id':pair['source_build_id'],'evidence':pair_hash}
        pb=_finish_preflight(self.root,relative,self.runtime,b['facts'],boot.binding_raw,boot.parameters,
            encoded(contract),contract,build['code_sha256'])
        candidate=self._result(self._go('prepare',a,pa.app))
        staged=Path(candidate['path']);candidate_id=candidate['candidate_id']
        self.manager=self._go('manager',a,pa.app,staged=staged)
        def manager_ready():
            try:return self._status()
            except (OSError,TimeoutError):return None
        self._wait(manager_ready,10,'native_manager_start_timeout')
        self._action('configure_target',{'config_path':str(self.trial/'config.toml'),
            'state_dir':str(self.trial/'state'),'source':'bundled','candidate_id':candidate_id})
        live=self._action('start',{'candidate_id':candidate_id})
        original=live['core']['identity']
        if live['core']['build']['binary_sha256']!=a['facts']['router_sha256']:fail('native_source_core')
        # Settings are new and private, with auto-start disabled. GUI connects to
        # the already live original manager and never needs a selection helper.
        config_dir=self.trial/'native'
        # Guard's canonical native configuration path is checked below by setup.
        if str(config_dir.relative_to(self.root.path)) not in self.root.directories:
            self.root.mkdir(str(config_dir.relative_to(self.root.path)))
        self.root.write(str((config_dir/'gui-settings.json').relative_to(self.root.path)),encoded({
            'router_source':'bundled','router_path':'','config_path':str(self.trial/'config.toml'),
            'state_dir':str(self.trial/'state'),'auto_start_core':False}))
        self.wire.declare_helper_slots([])
        if core_controls:return self._run_core_controls(pa,original,pair_hash,data)
        self._native(pa,'quit')
        if self._status()['core']['identity']!=original:fail('native_quit_changed_core')
        self._remove_owned('trial/containment-'+self.root.nonce+'.json')
        installed=pa.app
        self._move_app(installed,self.trial/'已退出 A.app')
        self._move_app(pb.app,installed);pb.app=installed
        self._native(pb,'schedule_idle',shared=pa)
        current=self._status()
        if current['core']['build']['binary_sha256']!=b['facts']['router_sha256'] or current['core']['identity']==original:
            fail('native_target_core_unproven')
        self.wire.seal()
        self._action('stop',{'confirmed_inflight':True},current)
        self._wait(lambda: all(actor.get('exited') for actor in self.wire.actors.values() if actor.get('role')=='core'),5,'native_creator_join_missing')
        if self._database()!=data.readability_proof['runs'][0]['database']:
            fail('native_switch_rows_changed')
        for name,raw in self.seed.items():
            if name in ('config.toml','state/router.db'):continue
            if not os.path.lexists(self.trial/name) or read_artifact(self.trial/name)!=raw:
                fail('native_switch_credentials_changed')
        # Seal success only after GUI observation and the actual product stop.
        self.assessed=True
        self.root.write('native-case-assessment.json',encoded({'pass':True,'private_fixture':True,
            'formal_pairing':False,'gui_origin_manager_parent_loss':'NOT_RUN','pair_sha256':pair_hash}))
        self._normal_end(self.manager)
        return {'status':'PASS','private_fixture':True,'native_gui_installation':'PASS',
            'gui_origin_manager_parent_loss':'NOT_RUN','formal_signed_pair':'NOT_RUN',
            'pair_sha256':pair_hash,'root':str(self.root.path)}

    def _run_core_controls(self, preflight, original, pair_hash, data):
        """GUI card and menu bar against the Guardian-direct real manager."""
        steps=self._native(preflight,'core_controls')
        current=self._status()
        self.guardian.verify_plan(self.manager)
        if steps[0]['identity']!=original or current['core']['identity']!=steps[-1]['identity']:
            fail('core_controls_identity_chain')
        cores=[actor for actor in self.wire.actors.values() if actor.get('role')=='core']
        if len(cores)!=CORE_CONTROL_CORES or sum(1 for actor in cores if not actor.get('exited'))!=1:
            fail('core_controls_creator_join_missing')
        self.wire.seal()
        self._action('stop',{'confirmed_inflight':True},current)
        self._wait(lambda: all(actor.get('exited') for actor in self.wire.actors.values() if actor.get('role')=='core'),5,'native_creator_join_missing')
        if self._database()!=data.readability_proof['runs'][0]['database']:
            fail('core_controls_rows_changed')
        for name,raw in self.seed.items():
            if name in ('config.toml','state/router.db'):continue
            if not os.path.lexists(self.trial/name) or read_artifact(self.trial/name)!=raw:
                fail('core_controls_credentials_changed')
        self.assessed=True
        self.root.write('native-case-assessment.json',encoded({'pass':True,'private_fixture':True,
            'formal_pairing':False,'steps':steps,'pair_sha256':pair_hash}))
        self._normal_end(self.manager)
        return {'status':'PASS','root':str(self.root.path),'steps':steps}

    def cleanup(self):
        errors=[]
        if self.bootstrap is None:return {'pass':False,'issues':['bootstrap_not_retained']}
        if self.manager is not None and not self.manager.resolved:
            try:
                status=self._status()
                if status['core']['state']=='verified':self._action('stop',{'confirmed_inflight':True},status)
                self._wait(lambda:all(a.get('exited') for a in self.wire.actors.values() if a.get('role')=='core'),5,'native_cleanup_nested_join')
            except Exception as error:errors.append(type(error).__name__)
        try:self.wire.seal()
        except Exception as error:errors.append(type(error).__name__)
        result=self.guardian.cleanup(remove_root=False)
        if errors:result['pass']=False;result['typed_stop_errors']=errors
        self.cleanup_result=result
        return result


# Guardian's first Core, then card start, card restart, menu restart, menu start.
CORE_CONTROL_CORES=5
CORE_CONTROL_SEQUENCE=(
    ('card_stop','core_stopped',None),('card_start','renderer_observed',None),
    ('card_restart','renderer_observed',None),('menu_restart','menu_action','restart'),
    ('menu_restart_result','renderer_observed',None),('menu_stop','menu_action','stop'),
    ('menu_stop_result','core_stopped',None),('menu_start','menu_action','start'),
    ('menu_start_result','renderer_observed',None))


def core_control_steps(rows,router_sha256):
    """Exact native receipts in order; every proved Core is new and the same A build."""
    kinds=[];attempts={}
    for row in rows:
        if row['kind'] in ('containment_controls','native_store'):continue
        # Reopening a dialog the page closed repeats the row, never a mutation.
        if kinds and row['kind']=='menu_action' and kinds[-1]['kind']=='menu_action' and kinds[-1]['value']==row['value']:
            attempts[row['value']['item']]+=1
            continue
        if row['kind']=='menu_action':attempts[row['value']['item']]=1
        kinds.append(row)
    if not kinds or kinds[0]['kind']!='renderer_mounted' or len(kinds)!=len(CORE_CONTROL_SEQUENCE)+1:
        fail('core_controls_receipts')
    steps=[];seen=[]
    def proved(name,value):
        identity=value['registry_identity']
        if identity in seen or value['core_build']['binary_sha256']!=router_sha256:fail('core_controls_new_core_unproven')
        if value['snapshot']['native_seam']['compatibility'] is None:fail('core_controls_new_core_unproven')
        seen.append(identity);steps.append({'step':name,'result':'PASS','identity':identity})
    proved('mounted',kinds[0]['value'])
    for row,(name,kind,item) in zip(kinds[1:],CORE_CONTROL_SEQUENCE):
        if row['kind']!=kind:fail('core_controls_receipts')
        if kind=='renderer_observed':proved(name,row['value'])
        elif kind=='menu_action':
            if row['value']!={'item':item}:fail('core_controls_receipts')
            steps.append({'step':name,'result':'PASS','menu_clicks':attempts[item]})
        else:
            status=row['value']['snapshot']['status']
            if status['core'].get('identity') is not None or status.get('manual_stop') is not None:
                fail('core_controls_stop_unproven')
            steps.append({'step':name,'result':'PASS'})
    if steps[-1].get('identity') is None:fail('core_controls_receipts')
    return steps


def run_live_core_upgrade(old_app,candidate_app,work):
    """Validate before effects; once execution starts every failure is FAILED."""
    try:
        if _retained_native_runs:fail('native_prior_cleanup_unresolved')
        artifacts,seed,seed_hash=upgrade_inputs(old_app,candidate_app,work)
    except (FixtureError,OSError) as error:
        return {'status':'NOT_RUN','code':str(error) if isinstance(error,FixtureError) else 'native_fixture_input_missing',
            'accepted_input':'same-source CGO1 debug/tag native_upgrade_fixture_input',
            'native_gui_installation':'NOT_RUN','formal_signed_pair':'NOT_RUN'}
    for artifact,path in zip(artifacts,(old_app,candidate_app)):artifact['app']=Path(path)
    data=NativeUpgrade(artifacts,seed,seed_hash,Path(work));runners=[data];result=None
    try:
        data.run()
        if not data.cleanup()['pass']:fail('native_readability_cleanup_failed')
        runner=NativeUpgrade(artifacts,seed,seed_hash,Path(work)/'native-upgrade');runners.append(runner)
        result=runner.run(readability_source=data)
        result['readability_root']=str(data.root.path)
        result['core_controls']={'status':'NOT_RUN'}
        if not runner.cleanup()['pass']:fail('native_upgrade_cleanup_failed')
        controls=NativeUpgrade(artifacts,seed,seed_hash,Path(work)/'core-controls');runners.append(controls)
        result['core_controls']={'status':'FAILED'}
        result['core_controls']=controls.run(readability_source=data,core_controls=True)
    except Exception as error:
        result={'status':'FAILED','code':str(error) if isinstance(error,FixtureError) else type(error).__name__,
            'native_gui_installation':'FAILED','formal_signed_pair':'NOT_RUN','root':str(work)}
        aborted=[runner.wire.abort_code for runner in runners if runner.bootstrap is not None and runner.wire.abort_code]
        if aborted:result['coordinator_abort']=aborted[0]
    finally:
        cleanups=[]
        for runner in runners:
            if runner.bootstrap is not None:
                try:cleanup=runner.cleanup_result or runner.cleanup()
                except Exception as error:cleanup={'pass':False,'issues':[type(error).__name__]}
                if not cleanup['pass']:
                    result['status']='FAILED';_retained_native_runs.append(runner)
                else:
                    for fd in reversed(list(runner.root.directories.values())):
                        try:os.close(fd)
                        except OSError:
                            result['status']='FAILED';cleanup['pass']=False
                            cleanup.setdefault('issues',[]).append('root_descriptor_close_failed')
                cleanups.append({'root':str(runner.root.path),**cleanup})
        if cleanups:
            result['cleanup']=cleanups
            result['root_preserved']=True
    return result
