package coreruntime

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const (
	machMagic64        = 0xfeedfacf
	lcSegment64        = 0x19
	lcCodeSignature    = 0x1d
	segmentCommandMin  = 72
	maxLoadCommandSize = 16 << 20
	maxMachOBytes      = 512 << 20
)

var errInvalidMachO = errors.New("binary_invalid_macho")

// CodeSHA256 computes the same release code identity as the existing Python
// scripts/release/build_macos.py:code_sha256. It hashes the exact bytes with
// only signature-dependent content normalized: a signed input is copied and
// has its signature removed with the platform tool, and __LINKEDIT.vmsize is
// zeroed. The input ReaderAt and any source file are never modified.
func CodeSHA256(r io.ReaderAt) (string, error) {
	if r == nil {
		return "", errInvalidMachO
	}
	header, commands, signed, err := machoLoadCommands(r)
	if err != nil {
		return "", err
	}
	if signed {
		return dispatchSignedCopy(r)
	}
	return hashUnsigned(header, commands, r, int64(len(header)+len(commands)))
}

func machoLoadCommands(r io.ReaderAt) ([]byte, []byte, bool, error) {
	header := make([]byte, 32)
	if _, err := io.ReadFull(io.NewSectionReader(r, 0, int64(len(header))), header); err != nil {
		return nil, nil, false, errInvalidMachO
	}
	if binary.LittleEndian.Uint32(header[0:4]) != machMagic64 {
		return nil, nil, false, errInvalidMachO
	}
	ncmds := binary.LittleEndian.Uint32(header[16:20])
	sizeofcmds := binary.LittleEndian.Uint32(header[20:24])
	if uint64(sizeofcmds) > maxLoadCommandSize {
		return nil, nil, false, errInvalidMachO
	}
	commands := make([]byte, int(sizeofcmds))
	if _, err := io.ReadFull(io.NewSectionReader(r, int64(len(header)), int64(len(commands))), commands); err != nil {
		return nil, nil, false, errInvalidMachO
	}
	signed := false
	offset := 0
	for i := uint32(0); i < ncmds; i++ {
		if offset+8 > len(commands) {
			return nil, nil, false, errInvalidMachO
		}
		command := binary.LittleEndian.Uint32(commands[offset : offset+4])
		length := binary.LittleEndian.Uint32(commands[offset+4 : offset+8])
		if length < 8 || uint64(offset)+uint64(length) > uint64(len(commands)) {
			return nil, nil, false, errInvalidMachO
		}
		if command == lcCodeSignature {
			signed = true
		}
		offset += int(length)
	}
	if offset != len(commands) {
		return nil, nil, false, errInvalidMachO
	}
	return header, commands, signed, nil
}

func normalizedCommands(commands []byte) []byte {
	out := append([]byte(nil), commands...)
	offset := 0
	for offset+8 <= len(out) {
		command := binary.LittleEndian.Uint32(out[offset : offset+4])
		length := int(binary.LittleEndian.Uint32(out[offset+4 : offset+8]))
		if length < 8 || offset+length > len(out) {
			break
		}
		if command == lcSegment64 && length >= segmentCommandMin &&
			bytes.Equal(bytes.TrimRight(out[offset+8:offset+24], "\x00"), []byte("__LINKEDIT")) {
			binary.LittleEndian.PutUint64(out[offset+32:offset+40], 0)
		}
		offset += length
	}
	return out
}

func hashUnsigned(header, commands []byte, r io.ReaderAt, tailOffset int64) (string, error) {
	if tailOffset < 0 || tailOffset > maxMachOBytes {
		return "", errInvalidMachO
	}
	digest := sha256.New()
	if _, err := digest.Write(header); err != nil {
		return "", errInvalidMachO
	}
	if _, err := digest.Write(normalizedCommands(commands)); err != nil {
		return "", errInvalidMachO
	}
	remaining, err := io.Copy(digest, io.NewSectionReader(r, tailOffset, maxMachOBytes-tailOffset+1))
	if err != nil {
		return "", errInvalidMachO
	}
	if tailOffset+remaining > maxMachOBytes {
		return "", errInvalidMachO
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func hashSignedCopy(r io.ReaderAt) (string, error) {
	dir, err := os.MkdirTemp("", "router-macho-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	payload := filepath.Join(dir, "payload")
	f, err := os.OpenFile(payload, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	copied, copyErr := io.Copy(f, io.NewSectionReader(r, 0, maxMachOBytes+1))
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil || copied > maxMachOBytes {
		return "", errInvalidMachO
	}
	if err := removeCodeSignature(payload); err != nil {
		return "", err
	}
	return hashUnsignedFile(payload)
}

func hashUnsignedFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maxMachOBytes {
		return "", errInvalidMachO
	}
	header, commands, signed, err := machoLoadCommands(f)
	if err != nil {
		return "", err
	}
	if signed {
		return "", errInvalidMachO
	}
	return hashUnsigned(header, commands, f, int64(len(header)+len(commands)))
}
