//go:build darwin

package coreruntime

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"

	"sluice/internal/platform"
)

// The Darwin executable-proof mechanism was exercised only by disposable local
// probes on macOS 26.7.1 / Darwin 25.6.0 / arm64, Go 1.27.1, CGO_ENABLED=0 and
// an ad-hoc linker signature. That is not evidence for a signed release build
// or for the macOS 26.0 minimum-system target. The probes showed the kernel
// executable_file FSID/file-id of a POSIX_SPAWN_START_SUSPENDED child matches
// fgetattrlist on its held descriptor. The parser below is deliberately
// intolerant: the kernel-owned apple vector must follow the exact argv/env the
// caller spawned, must contain exactly one executable_file token, and that
// token must match the identity of the descriptor this package holds.
const (
	execProofMaxBytes  = 1 << 20
	execProofMaxTokens = 512
	execProofMaxToken  = 1024
	kernProcargs2      = 49

	attrBitMapCount = 5
	attrCMNFsid     = 0x00000004
	attrCMNFileID   = 0x02000000
)

// ErrExecutableProof reports missing, malformed, ambiguous or mismatched
// kernel evidence about the executable a suspended child actually mapped. It
// never contains argv, environment or file contents.
var ErrExecutableProof = errors.New("executable proof unavailable")

// ExecutableIdentity is one file's kernel identity. FSID uses the kernel's
// ipc_fsid_t word order: val[1] << 32 | val[0].
type ExecutableIdentity struct {
	FSID   uint64
	FileID uint64
}

// HeldExecutable is one immutable published version copy, opened without
// following a symlink and approved on that same descriptor. Stage publication
// writes a private temporary object, closes it and renames it into the versions
// tree, and no production caller reopens a published path for write; this
// handle is therefore the only live identity of the bytes a spawn may run.
type HeldExecutable struct {
	file      *os.File
	candidate Candidate
	identity  ExecutableIdentity
	mode      uint16
	nlink     uint16
	size      int64
	ctime     unix.Timespec
}

// OpenHeldExecutable opens one published candidate without following a final
// symlink and requires a current-user-owned regular 0700 single-link file. The
// frozen raw and code digests and the compiled Go module/command layout are
// re-verified on that descriptor before it is returned.
func OpenHeldExecutable(candidate Candidate) (*HeldExecutable, error) {
	if !heldExecutableLayout(candidate) {
		return nil, stageError(CodeCandidateInvalid)
	}
	fd, err := unix.Open(candidate.Path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, stageError(CodeCandidateInvalid)
	}
	f := os.NewFile(uintptr(fd), candidate.Path)
	held := &HeldExecutable{file: f, candidate: candidate}
	if err := held.verify(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return held, nil
}

// heldExecutableLayout repeats the published-layout shape rules without
// reopening the path: the caller's candidate must describe exactly one
// versions/<build-id>/<core-name> object.
func heldExecutableLayout(candidate Candidate) bool {
	if candidate.Build.Validate() != nil || candidate.CandidateID != candidate.Build.BuildID ||
		candidate.Path == "" || !filepath.IsAbs(candidate.Path) ||
		filepath.Clean(candidate.Path) != candidate.Path ||
		!platform.IsCoreExecutableName(filepath.Base(candidate.Path)) ||
		filepath.Base(filepath.Dir(candidate.Path)) != candidate.Build.BuildID ||
		filepath.Base(filepath.Dir(filepath.Dir(candidate.Path))) != platform.VersionsDirName {
		return false
	}
	return true
}

func (h *HeldExecutable) verify() error {
	fd := int(h.file.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return stageError(CodeCandidateInvalid)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Getuid() ||
		st.Mode&0o7777 != 0o700 || st.Nlink != 1 || st.Size <= 0 || st.Size > maxRuntimeFileSize {
		return stageError(CodeCandidateInvalid)
	}
	info, err := h.file.Stat()
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	if err := VerifyCandidateHandle(h.candidate, h.file, info); err != nil {
		return err
	}
	identity, err := fdExecutableIdentity(fd)
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	h.mode, h.nlink, h.size, h.ctime = st.Mode, st.Nlink, st.Size, st.Ctim
	h.identity = identity
	return nil
}

// Reverify re-proves the held object while a child is suspended: the descriptor
// must still describe the same mode, link count, size, ctime and kernel
// identity, and the same frozen raw/code digests and compiled layout.
func (h *HeldExecutable) Reverify() error {
	fd := int(h.file.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return stageError(CodeCandidateInvalid)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Getuid() ||
		st.Mode != h.mode || st.Nlink != h.nlink || st.Size != h.size ||
		st.Ctim.Sec != h.ctime.Sec || st.Ctim.Nsec != h.ctime.Nsec {
		return stageError(CodeCandidateInvalid)
	}
	info, err := h.file.Stat()
	if err != nil {
		return stageError(CodeCandidateInvalid)
	}
	if err := VerifyCandidateHandle(h.candidate, h.file, info); err != nil {
		return err
	}
	identity, err := fdExecutableIdentity(fd)
	if err != nil || identity != h.identity {
		return stageError(CodeCandidateInvalid)
	}
	return nil
}

// Identity reports the held descriptor's kernel file identity.
func (h *HeldExecutable) Identity() ExecutableIdentity { return h.identity }

// Path reports the published path this handle was opened from.
func (h *HeldExecutable) Path() string { return h.candidate.Path }

// Close releases the held descriptor.
func (h *HeldExecutable) Close() error { return h.file.Close() }

type attrList struct {
	BitmapCount uint16
	Reserved    uint16
	CommonAttr  uint32
	VolAttr     uint32
	DirAttr     uint32
	FileAttr    uint32
	ForkAttr    uint32
}

// fdExecutableIdentity reads ATTR_CMN_FSID and ATTR_CMN_FILEID from one open
// descriptor. The packed reply is exactly length; fsid_t; fileid, and a reply
// of any other size is not proof.
func fdExecutableIdentity(fd int) (ExecutableIdentity, error) {
	var al attrList
	al.BitmapCount = attrBitMapCount
	al.CommonAttr = attrCMNFsid | attrCMNFileID
	reply := make([]byte, 20)
	if _, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&al)),
		uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), 0, 0); errno != 0 {
		return ExecutableIdentity{}, errno
	}
	if binary.LittleEndian.Uint32(reply[0:4]) != uint32(len(reply)) {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	low := binary.LittleEndian.Uint32(reply[4:8])
	high := binary.LittleEndian.Uint32(reply[8:12])
	return ExecutableIdentity{
		FSID:   uint64(high)<<32 | uint64(low),
		FileID: binary.LittleEndian.Uint64(reply[12:20]),
	}, nil
}

// ReadProcessExecutableIdentity reads the bounded kernel KERN_PROCARGS2 region
// for pid and extracts the one executable_file token that follows the exact
// argv/env the caller passed to the spawn. Every earlier byte is matched, so an
// environment entry or trailing text shaped like the token can never forge
// proof; the region is scanned as NUL-separated tokens because redacted apple
// values are embedded empty strings, not an end marker.
func ReadProcessExecutableIdentity(pid int, argv, env []string) (ExecutableIdentity, error) {
	if pid <= 1 {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	mib := [3]int32{unix.CTL_KERN, kernProcargs2, int32(pid)}
	var size uintptr
	if _, _, errno := unix.Syscall6(unix.SYS_SYSCTL, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		0, uintptr(unsafe.Pointer(&size)), 0, 0); errno != 0 {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	if size < 6 || size > execProofMaxBytes {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	buf := make([]byte, size)
	got := size
	if _, _, errno := unix.Syscall6(unix.SYS_SYSCTL, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&got)), 0, 0); errno != 0 {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	if got < 6 || got > size {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	return parseProcessExecutableIdentity(buf[:got], argv, env)
}

func parseProcessExecutableIdentity(buf []byte, argv, env []string) (ExecutableIdentity, error) {
	if len(buf) < 6 || len(argv) < 1 {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	if int(int32(binary.LittleEndian.Uint32(buf[:4]))) != len(argv) {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	off := 4
	start := off
	for off < len(buf) && buf[off] != 0 {
		off++
	}
	if off >= len(buf) || off == start {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	off++
	for off < len(buf) && buf[off] == 0 {
		off++
	}
	if off >= len(buf) {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	expect := func(want string) error {
		s := off
		for off < len(buf) && buf[off] != 0 {
			off++
		}
		if off >= len(buf) || len(buf[s:off]) != len(want) || string(buf[s:off]) != want {
			return ErrExecutableProof
		}
		off++
		return nil
	}
	for _, value := range argv {
		if err := expect(value); err != nil {
			return ExecutableIdentity{}, err
		}
	}
	for _, value := range env {
		if err := expect(value); err != nil {
			return ExecutableIdentity{}, err
		}
	}
	var found ExecutableIdentity
	seen, duplicate, tokens := false, false, 0
	for off < len(buf) {
		if buf[off] == 0 {
			off++
			continue
		}
		s := off
		for off < len(buf) && buf[off] != 0 {
			off++
		}
		if off >= len(buf) {
			return ExecutableIdentity{}, ErrExecutableProof
		}
		token := buf[s:off]
		if len(token) > execProofMaxToken {
			return ExecutableIdentity{}, ErrExecutableProof
		}
		tokens++
		if tokens > execProofMaxTokens {
			return ExecutableIdentity{}, ErrExecutableProof
		}
		const key = "executable_file="
		if len(token) > len(key) && string(token[:len(key)]) == key {
			if seen {
				duplicate = true
			}
			value, ok := parseExecutableIdentityValue(token[len(key):])
			if !ok {
				return ExecutableIdentity{}, ErrExecutableProof
			}
			found, seen = value, true
		}
		off++
	}
	if !seen || duplicate {
		return ExecutableIdentity{}, ErrExecutableProof
	}
	return found, nil
}

func parseExecutableIdentityValue(value []byte) (ExecutableIdentity, bool) {
	comma := -1
	for i, c := range value {
		if c == ',' {
			if comma >= 0 {
				return ExecutableIdentity{}, false
			}
			comma = i
		}
	}
	if comma < 0 {
		return ExecutableIdentity{}, false
	}
	fsid, ok := parseProofHex(value[:comma])
	if !ok {
		return ExecutableIdentity{}, false
	}
	fileid, ok := parseProofHex(value[comma+1:])
	if !ok {
		return ExecutableIdentity{}, false
	}
	return ExecutableIdentity{FSID: fsid, FileID: fileid}, true
}

func parseProofHex(value []byte) (uint64, bool) {
	if len(value) < 3 || len(value) > 2+16 || value[0] != '0' || value[1] != 'x' {
		return 0, false
	}
	var out uint64
	for _, c := range value[2:] {
		var digit uint64
		switch {
		case c >= '0' && c <= '9':
			digit = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			digit = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = uint64(c-'A') + 10
		default:
			return 0, false
		}
		if out > ^uint64(0)>>4 {
			return 0, false
		}
		out = out<<4 | digit
	}
	return out, true
}
