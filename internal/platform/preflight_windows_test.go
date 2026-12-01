//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestPreflightTrustedInstallerAncestorOwnerPolicy(t *testing.T) {
	installer, _, _, err := windows.LookupSID("", `NT SERVICE\TrustedInstaller`)
	if err != nil {
		t.Fatal("native TrustedInstaller identity unavailable")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	makePolicy := func(owner *windows.SID, extra string) *windows.SECURITY_DESCRIPTOR {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;;FA;;;SY)(A;;FA;;;%s)%s",
			owner.String(), user.User.Sid.String(), extra))
		if err != nil {
			t.Fatal("cannot construct native owner-policy fixture")
		}
		return sd
	}
	for _, finalParent := range []bool{false, true} {
		if err := checkPreflightDirectoryACL(makePolicy(installer, "(A;;FR;;;WD)"), finalParent); err != nil {
			t.Fatal("safe exact TrustedInstaller existing ancestor rejected")
		}
	}
	otherService, err := windows.StringToSid("S-1-5-80-1-2-3-4-5")
	if err != nil {
		t.Fatal("cannot construct other-service fixture")
	}
	if err := checkPreflightDirectoryACL(makePolicy(otherService, ""), false); !errors.Is(err, errUnsafePreflightParent) {
		t.Fatal("different NT SERVICE owner was trusted")
	}
	if err := checkPreflightDirectoryACL(makePolicy(installer, "(A;;0x00000100;;;WD)"), false); !errors.Is(err, errUnsafePreflightParent) {
		t.Fatal("TrustedInstaller owner bypassed dangerous untrusted ACL grant")
	}
	if err := checkPreflightDirectoryACL(makePolicy(user.User.Sid,
		fmt.Sprintf("(A;;0x00000100;;;%s)", installer.String())), false); !errors.Is(err, errUnsafePreflightParent) {
		t.Fatal("TrustedInstaller ACE gained trust outside exact ancestor ownership")
	}
}

func TestPreflightParentACLPolicy(t *testing.T) {
	owner, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, ace string
		allow     bool
	}{
		{"shared-readable", "(A;;FR;;;WD)", true},
		{"delete-child", "(A;;0x00000040;;;WD)", false},
		{"file-write-data", "(A;;0x00000002;;;WD)", false},
		{"file-write-attributes", "(A;;0x00000100;;;WD)", false},
		{"file-write-ea", "(A;;0x00000010;;;WD)", false},
		{"add-subdirectory", "(A;;0x00000004;;;WD)", false},
		{"write-dac", "(A;;0x00040000;;;WD)", false},
		{"write-owner", "(A;;0x00080000;;;WD)", false},
		{"generic-write", "(A;;GW;;;WD)", false},
		{"generic-all", "(A;;GA;;;WD)", false},
		{"inherited-delete-child", "(A;ID;0x00000040;;;WD)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString("O:" + owner.User.Sid.String() +
				"D:P(A;;FA;;;SY)(A;;FA;;;" + owner.User.Sid.String() + ")" + tc.ace)
			if err != nil {
				t.Fatal("invalid fixture descriptor: ", err)
			}
			if err := checkPreflightParentACL(sd); (err == nil) != tc.allow {
				t.Fatalf("ACL accepted = %t, want %t", err == nil, tc.allow)
			}
		})
	}
}

func TestPreflightParentRejectsUnknownACE(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + user.User.Sid.String() + "D:P(A;;FR;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	ace.Header.AceType = 0x12 // unknown/conditional forms are never interpreted as simple grants
	if err := checkPreflightParentACL(sd); err == nil {
		t.Fatal("unknown ACE form was accepted")
	}
}

func TestPreflightAncestorRejectsReparseWriteGrant(t *testing.T) {
	root := t.TempDir()
	ancestor := filepath.Join(root, "synthetic-ancestor")
	if err := EnsurePrivateDir(ancestor); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(ancestor, "private-temp")
	if err := EnsurePrivateDir(parent); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMP", parent)
	t.Setenv("TEMP", parent)
	// Same path before the hostile ACE must be a supported workspace, not an
	// unrelated outer-ancestor rejection that would make this test vacuous.
	safe, cleanup, err := NewPreflightWorkspace()
	if err != nil || filepath.Dir(safe) != parent || cleanup == nil {
		t.Fatalf("safe ancestor did not admit workspace: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + user.User.Sid.String() +
		")(A;OICI;FA;;;SY)(A;;0x00000100;;;WD)")
	if err != nil {
		t.Fatal("invalid synthetic ACL")
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(ancestor, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		t.Fatal("cannot apply synthetic ancestor ACL")
	}
	actual, err := windows.GetNamedSecurityInfo(ancestor, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal("cannot read synthetic ancestor ACL")
	}
	actualACL, _, err := actual.DACL()
	if err != nil || actualACL == nil {
		t.Fatal("synthetic ancestor has no readable DACL")
	}
	world, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for i := uint32(0); i < uint32(actualACL.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(actualACL, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE &&
			(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(world) && uint32(ace.Mask)&0x100 != 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("synthetic native ancestor did not grant Everyone WRITE_ATTRIBUTES")
	}
	if dir, cleanup, err := NewPreflightWorkspace(); !errors.Is(err, errUnsafePreflightParent) || dir != "" || cleanup != nil {
		if cleanup != nil {
			_ = cleanup()
		}
		t.Fatalf("reparse-writable ancestor accepted: %v", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unsafe ancestor gained workspace: count=%d, error=%v", len(entries), err)
	}
}

func TestPreflightWorkspaceDefaultWindowsTEMP(t *testing.T) {
	dir, release, err := NewPreflightWorkspace()
	if err != nil {
		t.Fatal("normal runner TEMP must be usable: ", err)
	}
	if _, err := checkPrivateObject(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("snapshot survived cleanup: %v", err)
	}
}

// The deletion boundary must run before the last ancestor handle closes. An
// owner rename (stronger than an unprivileged attacker) must fail at that
// exact boundary, and the snapshot file must not survive successful cleanup.
func TestPreflightCleanupPinsAncestorThroughDeletion(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	if err := EnsurePrivateDir(parent); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMP", parent)
	t.Setenv("TEMP", parent)
	dir, cleanup, err := NewPreflightWorkspace()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(filepath.Dir(dir)) != filepath.Clean(parent) {
		cleanup()
		t.Fatal("workspace is not directly beneath the intended TEMP parent")
	}
	if err := os.WriteFile(filepath.Join(dir, "router.db"), []byte("synthetic only"), 0o600); err != nil {
		t.Fatal(err)
	}
	original := removePreflightWorkspace
	defer func() { removePreflightWorkspace = original }()
	called := false
	removePreflightWorkspace = func(path string) error {
		called = true
		if path != dir {
			return errors.New("unexpected deletion target")
		}
		if err := os.Rename(parent, parent+"-redirected"); err == nil {
			if err := os.Rename(parent+"-redirected", parent); err != nil {
				return errors.New("cannot restore replaceable ancestor during snapshot deletion")
			}
			return errors.New("ancestor was replaceable during snapshot deletion")
		}
		return original(path)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("workspace deletion was not performed by lease cleanup")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("sensitive workspace survived cleanup: %v", err)
	}
	if err := os.Rename(parent, parent+"-redirected"); err != nil {
		t.Fatal("ancestor remained pinned after cleanup: ", err)
	}
}

func TestPreflightWorkspaceSafeSharedReadableTEMP(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "readable-temp")
	if err := EnsurePrivateDir(parent); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + user.User.Sid.String() +
		")(A;OICI;FA;;;SY)(A;OICI;FR;;;WD)")
	if err != nil {
		t.Fatal("fixture ACL unavailable: ", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(parent, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		t.Fatal("fixture ACL unavailable: ", err)
	}
	t.Setenv("TEMP", parent)
	t.Setenv("TMP", parent)
	dir, release, err := NewPreflightWorkspace()
	if err != nil {
		t.Fatal("safe shared readable parent rejected: ", err)
	}
	if _, err := checkPrivateObject(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("snapshot survived cleanup: %v", err)
	}
}

func TestPreflightWorkspaceRejectsReparseParent(t *testing.T) {
	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal("runner cannot create a Windows directory reparse fixture: ", err)
	}
	for _, parent := range []string{alias, filepath.Join(alias, "nested")} {
		t.Run(filepath.Base(parent), func(t *testing.T) {
			t.Setenv("TMP", parent)
			t.Setenv("TEMP", parent)
			if dir, release, err := NewPreflightWorkspace(); err == nil || dir != "" || release != nil {
				t.Fatalf("reparse ancestor was accepted: %v", err)
			}
		})
	}
}
