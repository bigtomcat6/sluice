"""Portable promotion verifier: published vectors and the App's minisign fixture."""
import base64
import io
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch
from scripts.release import minisign, signing, updater_artifacts
from scripts.release.contract import ReleaseError, parse_identity

REPO = Path(__file__).resolve().parents[3]
# The App's native verifier tests embed an archive signed by a throwaway
# prehashed minisign key in the same box format tauri-cli emits. Read them from
# there so both verifiers are checked against the same bytes.
RUST_FIXTURE = (REPO/'apps/gui/src-tauri/tests/update_signature.rs').read_text()


def rust_constant(name):
    body = re.search(r'const '+name+r': &str = concat!\((.*?)\);', RUST_FIXTURE, re.S).group(1)
    return ''.join(re.findall(r'"([^"]*)"', body)).encode()


KEY = rust_constant('PUBLIC_KEY_BASE64')
WRONG_KEY = rust_constant('WRONG_KEY_BASE64')
SIGNATURE = rust_constant('SIGNATURE_BASE64')
WRONG_VERSION_KEY = rust_constant('WRONG_VERSION_KEY_BASE64')
WRONG_VERSION_SIGNATURE = rust_constant('WRONG_VERSION_SIGNATURE_BASE64')
ARCHIVE = base64.b64decode(rust_constant('ARCHIVE_BASE64'))
VERSION = '0.1.30'
FILENAME = 'Sluice-0.1.30-macos-arm64.app.tar.gz'

# RFC 8032 section 7.1, tests 1-3: (public key, message, signature).
RFC8032 = [
    ('d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a', '',
     'e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b'),
    ('3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c', '72',
     '92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00'),
    ('fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025', 'af82',
     '6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a'),
]


def rebox(encoded, line, mutate):
    """Re-encode a box after changing one decoded binary line."""
    lines = base64.b64decode(encoded).decode().split('\n')
    lines[line] = base64.b64encode(mutate(base64.b64decode(lines[line]))).decode()
    return base64.b64encode('\n'.join(lines).encode())


class Ed25519Tests(unittest.TestCase):
    def test_rfc8032_vectors_verify_and_any_change_fails(self):
        for public, message, signature in RFC8032:
            public, message, signature = map(bytes.fromhex, (public, message, signature))
            with self.subTest(message=message.hex()):
                self.assertTrue(minisign.verify_ed25519(public, message, signature))
                self.assertFalse(minisign.verify_ed25519(public, message+b'\0', signature))
                for index in (0, 31, 32, 63):
                    changed = bytearray(signature);changed[index] ^= 1
                    self.assertFalse(minisign.verify_ed25519(public, message, bytes(changed)))
                other = bytes.fromhex(RFC8032[0][0] if public != bytes.fromhex(RFC8032[0][0]) else RFC8032[1][0])
                self.assertFalse(minisign.verify_ed25519(other, message, signature))

    def test_non_canonical_or_degenerate_inputs_are_refused(self):
        public, message, signature = map(bytes.fromhex, RFC8032[1])
        s = int.from_bytes(signature[32:], 'little')
        # S + L is the same scalar mod L, but only S < L is accepted.
        self.assertFalse(minisign.verify_ed25519(public, message, signature[:32]+(s+minisign.L).to_bytes(32, 'little')))
        identity = bytes([1])+bytes(31)
        for key in (identity, identity[:31]+b'\x80', bytes(32), b'\xff'*32):
            self.assertFalse(minisign.verify_ed25519(key, message, signature))
        self.assertFalse(minisign.verify_ed25519(public[:31], message, signature))
        self.assertFalse(minisign.verify_ed25519(public, message, signature[:63]))


class MinisignBoxTests(unittest.TestCase):
    def verify(self, key=KEY, signature=SIGNATURE, archive=ARCHIVE):
        return minisign.verify_prehashed(key, signature, io.BytesIO(archive))

    def test_tauri_cli_fixture_verifies_and_returns_the_signed_comment(self):
        comment = self.verify()
        self.assertEqual(comment.split('\t')[1:], ['file:'+FILENAME, 'version:'+VERSION])

    def test_minisign_reference_vector_verifies(self):
        # minisign-verify 0.2.5's own prehashed stream vector for the message "test".
        key = base64.b64encode(b'untrusted comment: k\nRWQf6LRCGA9i53mlYecO4IzT51TGPpvWucNSCh1CBM0QTaLn73Y7GFO3\n')
        signature = base64.b64encode(
            b'untrusted comment: signature from minisign secret key\n'
            b'RUQf6LRCGA9i559r3g7V1qNyJDApGip8MfqcadIgT9CuhV3EMhHoN1mGTkUidF/z7SrlQgXdy8ofjb7bNJJylDOocrCo8KLzZwo=\n'
            b'trusted comment: timestamp:1556193335\tfile:test\n'
            b'y/rUw2y8/hOUYjZU71eHp/Wo1KZ40fGy2VJEDl34XMJM+TX48Ss/17u3IvIfbVR1FkZZSNCisQbuQY+bHwhEBg==\n')
        self.assertEqual(self.verify(key, signature, b'test'), 'timestamp:1556193335\tfile:test')
        with self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
            self.verify(key, signature, b'tesT')

    def test_wrong_key_tampered_bytes_and_tampered_comment_fail(self):
        cases = {
            'wrong key': dict(key=WRONG_KEY),
            'other release key': dict(key=WRONG_VERSION_KEY),
            'tampered archive': dict(archive=ARCHIVE[:-1]+bytes([ARCHIVE[-1] ^ 1])),
            'truncated archive': dict(archive=ARCHIVE[:-1]),
            'signature': dict(signature=rebox(SIGNATURE, 1, lambda raw: raw[:20]+bytes([raw[20] ^ 1])+raw[21:])),
            'global signature': dict(signature=rebox(SIGNATURE, 3, lambda raw: bytes([raw[0] ^ 1])+raw[1:])),
            'key id': dict(signature=rebox(SIGNATURE, 1, lambda raw: raw[:2]+bytes(8)+raw[10:])),
            'legacy algorithm': dict(signature=rebox(SIGNATURE, 1, lambda raw: b'Ed'+raw[2:])),
        }
        lines = base64.b64decode(SIGNATURE).decode().split('\n')
        lines[2] = lines[2].replace(VERSION, '0.1.99')
        cases['trusted comment'] = dict(signature=base64.b64encode('\n'.join(lines).encode()))
        for name, case in cases.items():
            with self.subTest(name), self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
                self.verify(**case)

    def test_authentic_box_for_another_release_still_verifies_its_own_key(self):
        # The crypto is release-agnostic; binding the comment is the caller's job.
        comment = self.verify(WRONG_VERSION_KEY, WRONG_VERSION_SIGNATURE)
        self.assertIn('version:0.1.31', comment)

    def test_malformed_boxes_and_oversize_archive_fail_closed(self):
        for name, signature in {'empty': b'', 'not base64': b'***',
                                'too large': b'A'*(minisign.SIGNATURE_LIMIT+4),
                                'three lines': base64.b64encode(b'untrusted comment: a\nb\ntrusted comment: c\n')}.items():
            with self.subTest(name), self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
                self.verify(signature=signature)
        for name, key in {'empty': b'', 'one line': base64.b64encode(b'untrusted comment: k\n'),
                          'short key': base64.b64encode(b'untrusted comment: k\nRWQ=\n')}.items():
            with self.subTest(name), self.assertRaisesRegex(ReleaseError, 'updater_pin_invalid'):
                self.verify(key=key)
        with patch.object(minisign, 'ARTIFACT_LIMIT', len(ARCHIVE)-1):
            with self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
                self.verify()


class PromotionVerifierTests(unittest.TestCase):
    """`verify_promoted` is what the Linux promotion job calls."""
    COMMIT = 'c'*40

    def setUp(self):
        self.root = Path(tempfile.mkdtemp(prefix='promotion-verifier-'))
        self.addCleanup(shutil.rmtree, self.root, True)
        self.archive = self.root/FILENAME;self.archive.write_bytes(ARCHIVE)
        self.signature = self.root/(FILENAME+'.sig');self.signature.write_bytes(SIGNATURE)
        self.identity = parse_identity(VERSION, self.COMMIT)
        self.key = KEY;self.calls = []
        command = patch.object(signing, 'command', self.command);command.start();self.addCleanup(command.stop)

    def command(self, args, **kwargs):
        args = [str(arg) for arg in args];self.calls.append(args)
        if args[:1] != ['git']:raise AssertionError(args)
        if args[3:4] == ['ls-tree']:
            self.assertIn(self.COMMIT, args)
            records = [b'100644 blob '+f'{index+1:040x}'.encode()+b'\t'+name.encode()+b'\0'
                       for index, name in enumerate(updater_artifacts.VERIFIER_SOURCES)]
            return subprocess.CompletedProcess(args, 0, b''.join(records), b'')
        if args[3:5] == ['cat-file', 'blob']:
            key_oid = f'{len(updater_artifacts.VERIFIER_SOURCES):040x}'
            self.assertEqual(args[5], key_oid)
            return subprocess.CompletedProcess(args, 0, self.key, b'')
        raise AssertionError(args)

    def test_promotion_needs_no_pinned_toolchain(self):
        # The release runner is Linux: no RELEASE_TOOLS_DIR, no Xcode Cloud
        # derived data, no cargo. Only Git reads of the candidate's own pin.
        updater_artifacts.verify_promoted(self.archive, self.signature, self.identity,
                                          env={'PATH': '/usr/bin:/bin'})
        self.assertTrue(self.calls)
        self.assertTrue(all(call[0] == 'git' for call in self.calls))

    def test_the_pin_comes_from_the_candidate_commit(self):
        self.key = WRONG_KEY
        with self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
            updater_artifacts.verify_promoted(self.archive, self.signature, self.identity, env={})
        self.key = b''
        with self.assertRaisesRegex(ReleaseError, 'updater_pin_unconfigured'):
            updater_artifacts.verify_promoted(self.archive, self.signature, self.identity, env={})

    def test_comment_must_name_this_archive_and_version(self):
        with self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
            updater_artifacts.verify_promoted(self.archive, self.signature,
                                              parse_identity('0.1.31', self.COMMIT), env={})
        self.key = WRONG_VERSION_KEY;self.signature.write_bytes(WRONG_VERSION_SIGNATURE)
        with self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
            updater_artifacts.verify_promoted(self.archive, self.signature, self.identity, env={})

    def test_links_missing_or_tampered_files_fail_closed(self):
        link = self.root/'link.sig';link.symlink_to(self.signature)
        cases = {'linked signature': (self.archive, link),
                 'missing archive': (self.root/'absent', self.signature)}
        for name, (archive, signature) in cases.items():
            with self.subTest(name), self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
                updater_artifacts.verify_promoted(archive, signature, self.identity, env={})
        self.archive.write_bytes(ARCHIVE+b'\0')
        with self.assertRaisesRegex(ReleaseError, 'updater_verification_failed'):
            updater_artifacts.verify_promoted(self.archive, self.signature, self.identity, env={})


if __name__ == '__main__':
    unittest.main()
