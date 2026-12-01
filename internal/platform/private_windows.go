//go:build windows

package platform

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// Windows header constants.
const (
	sddlRevision1            = 1
	seFileObject             = 1
	fileFlagOpenReparsePoint = 0x00200000
)

var (
	advapi32                 = syscall.NewLazyDLL("advapi32.dll")
	procConvertStringSDDL    = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procSDDLToString         = advapi32.NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")
	procSetNamedSecurity     = advapi32.NewProc("SetNamedSecurityInfoW")
	procGetNamedSecurity     = advapi32.NewProc("GetNamedSecurityInfoW")
	procGetSecurityInfo      = advapi32.NewProc("GetSecurityInfo")
	procSetSecurityInfo      = advapi32.NewProc("SetSecurityInfo")
	procGetSDDescriptorOwner = advapi32.NewProc("GetSecurityDescriptorOwner")
	procGetSDDescriptorDacl  = advapi32.NewProc("GetSecurityDescriptorDacl")
	procReOpenFile           = kernel32.NewProc("ReOpenFile")
)

// Access rights needed to read and rewrite the owner/DACL of a handle created
// by os.Root, whose GENERIC_WRITE access does not include WRITE_DAC/WRITE_OWNER.
const (
	accessReadControl = 0x00020000
	accessWriteDAC    = 0x00040000
	accessWriteOwner  = 0x00080000
	accessSynchronize = 0x00100000
)

// createDirectory is the native publication boundary. Tests hold its return
// after the real syscall; production always uses CreateDirectory directly.
var createDirectory = syscall.CreateDirectory

// mkdirPrivate publishes a directory with its final owner and protected DACL.
// Unlike mkdir-then-protect, no competing initializer can see an inherited DACL.
func mkdirPrivate(path string) error {
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	descriptor, err := securityDescriptor("O:" + sid + privateSDDL(sid, true))
	if err != nil {
		return err
	}
	defer syscall.LocalFree(syscall.Handle(descriptor))

	nativePath, err := extendedNativePath(path)
	if err != nil {
		return err
	}
	p, err := syscall.UTF16PtrFromString(nativePath)
	if err != nil {
		return err
	}
	attrs := syscall.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(syscall.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}
	if err := createDirectory(p, &attrs); err != nil {
		// Keep the Win32 errno: its Is method maps both already-exists
		// codes to os.ErrExist, as required by mkdirChain's competing creator.
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return nil
}

// extendedNativePath resolves relative paths and adds the extended prefix for
// long paths, retaining UNC/device forms. The raw syscalls lack os.Mkdir's
// long-path handling.
func extendedNativePath(path string) (string, error) {
	nativePath, err := syscall.FullPath(path)
	if err != nil {
		return "", err
	}
	if len(nativePath) >= 248 && !strings.HasPrefix(nativePath, `\\?\`) &&
		!strings.HasPrefix(nativePath, `\??\`) && !strings.HasPrefix(nativePath, `\\.\`) {
		if strings.HasPrefix(nativePath, `\\`) {
			nativePath = `\\?\UNC\` + nativePath[2:]
		} else {
			nativePath = `\\?\` + nativePath
		}
	}
	return nativePath, nil
}

const createPrivateTempRetries = 10000

// createPrivateTemp creates a uniquely named staging file with its final owner
// and protected DACL applied atomically at native creation (CreateFile with
// CREATE_NEW and a SECURITY_ATTRIBUTES descriptor). Because the policy is set
// by creation, no SetSecurityInfo/SetNamedSecurityInfo call is needed and the
// handle's ordinary GENERIC_READ|GENERIC_WRITE access is sufficient (those calls
// would require WRITE_OWNER/WRITE_DAC). There is no pathname reopen or fallback.
func createPrivateTemp(dir, pattern string) (*os.File, error) {
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	descriptor, err := securityDescriptor("O:" + sid + privateSDDL(sid, false))
	if err != nil {
		return nil, err
	}
	defer syscall.LocalFree(syscall.Handle(descriptor))
	attrs := syscall.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(syscall.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}
	prefix, suffix := splitTempPattern(pattern)
	for i := 0; i < createPrivateTempRetries; i++ {
		name, err := randomTempName(prefix, suffix)
		if err != nil {
			return nil, err
		}
		full := filepath.Join(dir, name)
		nativePath, err := extendedNativePath(full)
		if err != nil {
			return nil, err
		}
		p, err := syscall.UTF16PtrFromString(nativePath)
		if err != nil {
			return nil, err
		}
		handle, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
			syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, &attrs, syscall.CREATE_NEW,
			syscall.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, &os.PathError{Op: "createtemp", Path: full, Err: err}
		}
		return os.NewFile(uintptr(handle), full), nil
	}
	return nil, &os.PathError{Op: "createtemp", Path: filepath.Join(dir, prefix+"*"+suffix), Err: syscall.EEXIST}
}

func splitTempPattern(pattern string) (string, string) {
	if i := strings.LastIndex(pattern, "*"); i >= 0 {
		return pattern[:i], pattern[i+1:]
	}
	return pattern, ""
}

func randomTempName(prefix, suffix string) (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return prefix + strconv.FormatUint(binary.LittleEndian.Uint64(buf[:]), 36) + suffix, nil
}

// checkPrivateObject verifies an existing Router-owned object: not a reparse
// point, the expected type, owned by the current user, and carrying exactly the
// approved current-user/SYSTEM protected DACL. It never rewrites the object.
func checkPrivateObject(path string, wantDir bool) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(path))
	}
	if info.IsDir() != wantDir {
		return nil, platErr(CodeUnsafePath, "%s is not the expected object type", filepath.Base(path))
	}
	if !wantDir && !info.Mode().IsRegular() {
		return nil, platErr(CodeUnsafePath, "%s is not a regular file", filepath.Base(path))
	}
	if err := verifyPrivateDACL(path, wantDir); err != nil {
		return nil, err
	}
	return info, nil
}

// privatizeNewObject applies the current-user owner and the approved protected
// current-user/SYSTEM DACL to an object this process just created. chmod is
// never treated as proof of Windows security.
func privatizeNewObject(path string, isDir bool) error {
	return applyPrivateDACL(path, isDir)
}

// openPrivateFile opens path without following a final reparse point and
// returns the handle that ReadPrivateFile validates and reads. It is the narrow
// seam deterministic replacement tests override; production always uses the
// reparse-safe OS open, and it is not a general filesystem abstraction.
var openPrivateFile = func(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// Obtain directory handles too, so checkPrivateHandle rejects their type
	// before reading rather than misclassifying the open as a permission failure.
	handle, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil,
		syscall.OPEN_EXISTING, fileFlagOpenReparsePoint|syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

// ReadPrivateFile opens path without following a final reparse point and
// validates the opened handle (regular disk file, current-user owner, approved
// protected DACL) before reading at most maxBytes bytes from that same handle.
// The handle is opened with FILE_FLAG_OPEN_REPARSE_POINT, so a swapped-in
// symlink or other reparse point is seen as such rather than followed.
func ReadPrivateFile(path string, maxBytes int64) ([]byte, error) {
	f, err := openPrivateFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := checkPrivateHandle(syscall.Handle(f.Fd()), path); err != nil {
		return nil, err
	}
	return readBounded(f, maxBytes)
}

// openFileIdentity captures path's no-follow identity without applying the
// private policy. A pathname Lstat leaves Windows file IDs unresolved until
// os.SameFile loads them, which would describe a replacement introduced later;
// an attribute-only handle resolves the ID eagerly. Requesting no access keeps
// this usable on files the caller may not read, and delete sharing keeps the
// handle from blocking the replacement the caller must observe.
func openFileIdentity(path string) (*FileIdentity, error) {
	nativePath, err := extendedNativePath(path)
	if err != nil {
		return nil, err
	}
	p, err := syscall.UTF16PtrFromString(nativePath)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(p, 0,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, fileFlagOpenReparsePoint|syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(handle), path)
	info, err := f.Stat()
	f.Close()
	if err != nil {
		return nil, err
	}
	return &FileIdentity{info: info}, nil
}

// privateFileIdentity opens path without following a final reparse point and
// returns the policy-validated identity of that handle. The handle is released
// before return; any later comparison uses the eagerly resolved identity.
func privateFileIdentity(path string) (*FileIdentity, error) {
	f, err := openPrivateFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := checkPrivateHandle(syscall.Handle(f.Fd()), path); err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return &FileIdentity{info: info}, nil
}

// holdOpenFile is a no-op on Windows: the identity is already resolved from the
// original handle, and a retained duplicate without delete sharing would block
// the pathname replacement the staging check must observe.
func holdOpenFile(*os.File) (*os.File, error) {
	return nil, nil
}

// verifyPrivateHandle applies the Windows privacy policy to an opened handle so
// the policy and the read always refer to the same object.
func verifyPrivateHandle(f *os.File, name string) error {
	return checkPrivateHandle(syscall.Handle(f.Fd()), name)
}

// privatizePinnedHandle applies the current-user owner and approved protected
// DACL through an opened descriptor created below an os.Root. The descriptor is
// reopened in place because os.Root's GENERIC_WRITE access cannot set a DACL or
// owner.
func privatizePinnedHandle(f *os.File, isDir bool) error {
	handle, err := reopenPrivateHandle(syscall.Handle(f.Fd()))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(handle)
	return applyPrivateHandleDACL(handle, isDir)
}

// reopenPrivateHandle requests the security rights on the same file object, so
// no pathname is resolved and a replacement cannot redirect the policy change.
func reopenPrivateHandle(handle syscall.Handle) (syscall.Handle, error) {
	reopened, _, callErr := procReOpenFile.Call(
		uintptr(handle),
		uintptr(accessReadControl|accessWriteDAC|accessWriteOwner|accessSynchronize),
		uintptr(syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE),
		uintptr(fileFlagOpenReparsePoint|syscall.FILE_FLAG_BACKUP_SEMANTICS),
	)
	if reopened == uintptr(syscall.InvalidHandle) {
		return 0, fmt.Errorf("reopen private handle: %w", callErr)
	}
	return syscall.Handle(reopened), nil
}

// checkPrivateHandle applies the Windows privacy policy to an opened handle so
// the policy and the read always refer to the same object.
func checkPrivateHandle(handle syscall.Handle, path string) error {
	name := filepath.Base(path)
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(handle, &info); err != nil {
		return platErr(CodeUnsafePath, "%s: %v", name, err)
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return platErr(CodeUnsafePath, "%s is a reparse point", name)
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return platErr(CodeUnsafePath, "%s is not the expected object type", name)
	}
	fileType, err := syscall.GetFileType(handle)
	if err != nil {
		return err
	}
	if fileType != syscall.FILE_TYPE_DISK {
		return platErr(CodeUnsafePath, "%s is not a regular disk file", name)
	}
	return verifyPrivateHandleDACL(handle, name)
}

// verifyPrivateHandleDACL reads the owner and DACL of an opened regular-file
// handle with GetSecurityInfo and rejects any policy other than the approved
// protected current-user/SYSTEM DACL. It never rewrites the object.
func verifyPrivateHandleDACL(handle syscall.Handle, name string) error {
	return verifyPrivateHandleDACLFor(handle, name, false)
}

// verifyPrivateHandleDACLFor applies the same exact-policy comparison to a
// directory or regular-file handle, so anchored creation can verify the object
// it just secured without a pathname race.
func verifyPrivateHandleDACLFor(handle syscall.Handle, name string, isDir bool) error {
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	var descriptor uintptr
	status, _, _ := procGetSecurityInfo.Call(
		uintptr(handle),
		seFileObject,
		ownerSecurityInformation|daclSecurityInformation,
		0, 0, 0, 0,
		uintptr(unsafe.Pointer(&descriptor)),
	)
	if status != 0 {
		return platErr(CodeInsecurePermissions, "%s: GetSecurityInfo failed with %d", name, status)
	}
	defer syscall.LocalFree(syscall.Handle(descriptor))
	actual, err := securityDescriptorToString(descriptor)
	if err != nil {
		return platErr(CodeInsecurePermissions, "%s: %v", name, err)
	}
	expected, err := canonicalSDDL("O:" + sid + privateSDDL(sid, isDir))
	if err != nil {
		return err
	}
	if !strings.EqualFold(normalizeAutoInheritControlBits(actual), normalizeAutoInheritControlBits(expected)) {
		return platErr(CodeInsecurePermissions, "%s has an unexpected owner or DACL", name)
	}
	return nil
}

// applyPrivateHandleDACL applies the current-user owner and approved protected
// DACL through an already-open handle. Unlike applyPrivateDACL it cannot be
// redirected by a pathname replacement after the caller verified the object.
func applyPrivateHandleDACL(handle syscall.Handle, isDir bool) error {
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	descriptor, err := securityDescriptor("O:" + sid + privateSDDL(sid, isDir))
	if err != nil {
		return err
	}
	defer syscall.LocalFree(syscall.Handle(descriptor))
	owner, err := securityDescriptorOwner(descriptor)
	if err != nil {
		return err
	}
	dacl, err := securityDescriptorDacl(descriptor)
	if err != nil {
		return err
	}
	status, _, _ := procSetSecurityInfo.Call(
		uintptr(handle),
		seFileObject,
		uintptr(privateApplySecurityInformation()),
		owner,
		0,
		dacl,
		0,
	)
	if status != 0 {
		return fmt.Errorf("set private handle owner and DACL: %w", syscall.Errno(status))
	}
	return nil
}

// verifyPrivateDACL rejects an object whose owner or DACL is outside the
// approved policy. Comparing canonical SDDL keeps the check exact without
// hand-parsing ACEs.
func verifyPrivateDACL(path string, isDir bool) error {
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	actual, err := querySecuritySDDL(path)
	if err != nil {
		return platErr(CodeInsecurePermissions, "%s: %v", filepath.Base(path), err)
	}
	expected, err := canonicalSDDL("O:" + sid + privateSDDL(sid, isDir))
	if err != nil {
		return err
	}
	if !strings.EqualFold(normalizeAutoInheritControlBits(actual), normalizeAutoInheritControlBits(expected)) {
		return platErr(CodeInsecurePermissions, "%s has an unexpected owner or DACL", filepath.Base(path))
	}
	return nil
}

// querySecuritySDDL reads the owner and DACL of an existing object as SDDL.
func querySecuritySDDL(path string) (string, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var descriptor uintptr
	status, _, _ := procGetNamedSecurity.Call(
		uintptr(unsafe.Pointer(p)),
		seFileObject,
		ownerSecurityInformation|daclSecurityInformation,
		0, 0, 0, 0,
		uintptr(unsafe.Pointer(&descriptor)),
	)
	if status != 0 {
		return "", fmt.Errorf("GetNamedSecurityInfoW failed with %d", status)
	}
	defer syscall.LocalFree(syscall.Handle(descriptor))
	return securityDescriptorToString(descriptor)
}

// canonicalSDDL parses an SDDL policy and re-emits it, so two equivalent
// descriptors compare equal.
func canonicalSDDL(sddl string) (string, error) {
	descriptor, err := securityDescriptor(sddl)
	if err != nil {
		return "", err
	}
	defer syscall.LocalFree(syscall.Handle(descriptor))
	return securityDescriptorToString(descriptor)
}

func securityDescriptorToString(descriptor uintptr) (string, error) {
	var out *uint16
	ok, _, callErr := procSDDLToString.Call(
		descriptor,
		sddlRevision1,
		ownerSecurityInformation|daclSecurityInformation,
		uintptr(unsafe.Pointer(&out)),
		0,
	)
	if ok == 0 {
		return "", fmt.Errorf("convert security descriptor to SDDL: %w", callErr)
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(out)))
	return utf16PtrToString(out), nil
}

// utf16PtrToString converts a NUL-terminated UTF-16 pointer to a Go string.
// The stdlib syscall package only offers slice-based conversion.
func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	length := 0
	for ptr := unsafe.Pointer(p); *(*uint16)(ptr) != 0; ptr = unsafe.Add(ptr, unsafe.Sizeof(*p)) {
		length++
	}
	return syscall.UTF16ToString(unsafe.Slice(p, length))
}

// applyPrivateDACL sets the complete approved policy on a newly created object:
// the current-user owner and the protected current-user/SYSTEM DACL, applied
// atomically with SetNamedSecurityInfoW. Setting the owner explicitly is
// required because a creating token's default owner can be a group (for example
// Administrators on an elevated administrator token), which the exact
// owner+DACL check would reject. The protected-DACL flag is part of the mask so
// the object does not inherit parent ACEs.
func applyPrivateDACL(path string, isDir bool) error {
	sid, err := currentUserSID()
	if err != nil {
		return err
	}
	descriptor, err := securityDescriptor("O:" + sid + privateSDDL(sid, isDir))
	if err != nil {
		return err
	}
	defer syscall.LocalFree(syscall.Handle(descriptor))
	owner, err := securityDescriptorOwner(descriptor)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	dacl, err := securityDescriptorDacl(descriptor)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	status, _, _ := procSetNamedSecurity.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		uintptr(privateApplySecurityInformation()),
		owner,
		0,
		dacl,
		0,
	)
	// pathPtr is used directly in the call expression above; KeepAlive keeps its
	// UTF-16 buffer live across the native call even if the compiler could
	// otherwise consider it dead after the argument evaluation.
	runtime.KeepAlive(pathPtr)
	if status != 0 {
		return fmt.Errorf("%s: set private owner and DACL: %w", filepath.Base(path), syscall.Errno(status))
	}
	return nil
}

// securityDescriptorOwner returns the owner SID pointer embedded in a
// self-relative security descriptor. The pointer stays valid for the lifetime
// of the descriptor (the caller frees it with LocalFree).
func securityDescriptorOwner(descriptor uintptr) (uintptr, error) {
	var owner uintptr
	var defaulted int32
	ok, _, callErr := procGetSDDescriptorOwner.Call(
		descriptor,
		uintptr(unsafe.Pointer(&owner)),
		uintptr(unsafe.Pointer(&defaulted)),
	)
	if ok == 0 {
		return 0, fmt.Errorf("get security descriptor owner: %w", callErr)
	}
	if owner == 0 {
		return 0, errors.New("security descriptor has no owner")
	}
	return owner, nil
}

// securityDescriptorDacl returns the DACL pointer embedded in a self-relative
// security descriptor. The pointer stays valid for the lifetime of the
// descriptor (the caller frees it with LocalFree).
func securityDescriptorDacl(descriptor uintptr) (uintptr, error) {
	var present int32
	var dacl uintptr
	var defaulted int32
	ok, _, callErr := procGetSDDescriptorDacl.Call(
		descriptor,
		uintptr(unsafe.Pointer(&present)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&defaulted)),
	)
	if ok == 0 {
		return 0, fmt.Errorf("get security descriptor DACL: %w", callErr)
	}
	if present == 0 || dacl == 0 {
		return 0, errors.New("security descriptor has no DACL")
	}
	return dacl, nil
}

// currentUserSID returns the SID of the user running the Router.
func currentUserSID() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	if u.Uid == "" {
		return "", errors.New("current user SID is unavailable")
	}
	return u.Uid, nil
}

// securityDescriptor converts an SDDL policy to a self-relative security
// descriptor allocated by the OS. The caller frees it with LocalFree.
func securityDescriptor(sddl string) (uintptr, error) {
	sddlPtr, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return 0, err
	}
	var descriptor uintptr
	ok, _, callErr := procConvertStringSDDL.Call(
		uintptr(unsafe.Pointer(sddlPtr)),
		sddlRevision1,
		uintptr(unsafe.Pointer(&descriptor)),
		0,
	)
	if ok == 0 {
		return 0, fmt.Errorf("convert private SDDL: %w", callErr)
	}
	return descriptor, nil
}

// VerifyPrivateExecutable validates a Router-owned executable through the same
// current-user owner and protected-DACL policy as a private file. Windows has
// no Unix execute mode; access is governed by that DACL.
func VerifyPrivateExecutable(path string) error {
	_, err := checkPrivateObject(path, false)
	return err
}
