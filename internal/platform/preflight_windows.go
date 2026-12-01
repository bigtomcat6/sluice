//go:build windows

package platform

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errUnsafePreflightParent = errors.New("unsafe temporary workspace parent")

// The deletion seam is used to assert that the ancestor handles are still held
// at the native cleanup boundary. Production always calls os.RemoveAll.
var removePreflightWorkspace = os.RemoveAll

// NewPreflightWorkspace pins each directory from the volume root to TEMP.
// The held handles deny delete sharing, preventing a rename or reparse-point
// substitution of any ancestor until the caller releases the lease. The
// workspace itself is created with the final private owner/DACL already set.
func NewPreflightWorkspace() (dir string, release func() error, err error) {
	parent, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", nil, err
	}
	var chain []string
	for path := filepath.Clean(parent); ; path = filepath.Dir(path) {
		chain = append(chain, path)
		if filepath.Dir(path) == path {
			break
		}
	}
	var handles []windows.Handle
	closeHandles := func() error {
		var first error
		for i := len(handles) - 1; i >= 0; i-- {
			if err := windows.CloseHandle(handles[i]); err != nil && first == nil {
				first = err
			}
		}
		handles = nil
		return first
	}
	defer func() {
		if err != nil {
			closeHandles()
		}
	}()
	for i := len(chain) - 1; i >= 0; i-- {
		handle, openErr := openPreflightDirectory(chain[i])
		if openErr != nil {
			return "", nil, openErr
		}
		handles = append(handles, handle)
		// Inspect each opened object before descending to its next pathname
		// component. No unsafe ancestor can redirect subsequent resolution.
		sd, sdErr := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if sdErr != nil || sd == nil {
			return "", nil, errUnsafePreflightParent
		}
		if err := checkPreflightDirectoryACL(sd, i == 0); err != nil {
			return "", nil, err
		}
	}
	for range 16 {
		var nonce [16]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			return "", nil, err
		}
		dir = filepath.Join(parent, "router-preflight-"+hex.EncodeToString(nonce[:]))
		if err = mkdirPrivate(dir); errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		child, childErr := openPreflightDirectory(dir)
		if childErr == nil {
			handles = append(handles, child)
			_, childErr = checkPrivateObject(dir, true)
		}
		if childErr != nil {
			// Only remove the directory we just created while its parent is
			// still pinned; no caller may use an unverified workspace.
			if child != 0 {
				handles = handles[:len(handles)-1]
				if windows.CloseHandle(child) != nil {
					return "", nil, errUnsafePreflightParent
				}
			}
			os.Remove(dir)
			return "", nil, childErr
		}
		cleanup := func() error {
			// The child cannot be deleted with its no-share-delete handle open.
			// Keep the entire ancestor chain pinned until after deletion.
			handles = handles[:len(handles)-1]
			if err := windows.CloseHandle(child); err != nil {
				closeHandles()
				return err
			}
			removeErr := removePreflightWorkspace(dir)
			closeErr := closeHandles()
			if removeErr != nil {
				return removeErr
			}
			return closeErr
		}
		return dir, cleanup, nil
	}
	return "", nil, errUnsafePreflightParent
}

func openPreflightDirectory(path string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	// Metadata-only access did not participate in native delete-sharing
	// accounting; FILE_LIST_DIRECTORY did (Windows Security Lab diagnostic).
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		windows.CloseHandle(h)
		return 0, errUnsafePreflightParent
	}
	return h, nil
}

// checkPreflightParentACL deliberately rejects every unknown ACE form. Deny
// ACEs cannot confer rights; inheritance-only grants do not apply to the
// parent itself and the child is published with a protected DACL.
func checkPreflightParentACL(sd *windows.SECURITY_DESCRIPTOR) error {
	return checkPreflightDirectoryACL(sd, true)
}

func checkPreflightDirectoryACL(sd *windows.SECURITY_DESCRIPTOR, finalParent bool) error {
	if sd == nil || !sd.IsValid() {
		return errUnsafePreflightParent
	}
	defer runtime.KeepAlive(sd)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return errUnsafePreflightParent
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return errUnsafePreflightParent
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return errUnsafePreflightParent
	}
	trusted := func(sid *windows.SID) bool {
		return sid != nil && (sid.Equals(user.User.Sid) || sid.Equals(system) || sid.Equals(admins))
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return errUnsafePreflightParent
	}
	if !trusted(owner) {
		// A Windows volume root may be owned by this exact OS servicing
		// identity. This exception is only for existing path-component
		// ownership: it never trusts service ACE grants or newly created
		// workspace objects, which retain the current-user/SYSTEM policy.
		installer, _, _, lookupErr := windows.LookupSID("", `NT SERVICE\TrustedInstaller`)
		if lookupErr != nil || installer == nil || !owner.Equals(installer) {
			return errUnsafePreflightParent
		}
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return errUnsafePreflightParent
	}
	// A native unprivileged-token probe confirmed that FILE_WRITE_DATA (0x2)
	// or FILE_WRITE_ATTRIBUTES (0x100) can set a mount-point reparse tag on
	// an existing directory. Conservatively reject FILE_WRITE_EA (0x10) too:
	// its isolated mount-point probe was denied, not proof of general safety.
	// Every ancestor rejects reparse and DACL mutation. The final TEMP
	// parent additionally rejects child replacement rights; earlier names
	// are pinned by the held list-access/no-share-delete handles.
	forbidden := uint32(0x2 | 0x10 | 0x100 | windows.WRITE_DAC |
		windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL)
	if finalParent {
		forbidden |= 0x4 | 0x40 | windows.DELETE
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil ||
			ace.Header.AceSize < uint16(unsafe.Sizeof(windows.ACCESS_ALLOWED_ACE{})) {
			return errUnsafePreflightParent
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			return errUnsafePreflightParent
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.IsValid() || sid.Len() > int(ace.Header.AceSize)-int(unsafe.Offsetof(ace.SidStart)) {
			return errUnsafePreflightParent
		}
		if !trusted(sid) && uint32(ace.Mask)&forbidden != 0 {
			return errUnsafePreflightParent
		}
	}
	return nil
}
