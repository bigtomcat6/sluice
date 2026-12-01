//go:build windows

package platform

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// Holding the real CreateDirectory return boundary catches mkdir-then-protect:
// no later permission fixup can hide an insecure publication from this check.
func TestNativePrivateDirectoryPublication(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "测试 parent", "state dir")
	original := createDirectory
	defer func() { createDirectory = original }()
	created := 0
	var provisioned map[string][]byte
	createDirectory = func(path *uint16, attrs *syscall.SecurityAttributes) error {
		if err := original(path, attrs); err != nil {
			return err
		}
		created++
		published := utf16PtrToString(path)
		if _, err := checkPrivateObject(published, true); err != nil {
			t.Fatalf("directory must be private at native publication, before creator resumes: %v", err)
		}
		if filepath.Base(published) == filepath.Base(stateDir) {
			// The creator remains inside the syscall seam while an independent
			// process initializes the just-published state directory.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConcurrentInitializersAcrossProcesses$")
			cmd.Env = append(os.Environ(), "PLATFORM_INIT_HELPER=1", "PLATFORM_INIT_DIR="+stateDir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("competing initializer must finish while creator is held: %v: %s", err, out)
			}
			assertExactlyThreeValidSecrets(t, stateDir)
			provisioned = readSecretFiles(t, stateDir)
		}
		return nil
	}
	if err := EnsureState(stateDir); err != nil {
		t.Fatal(err)
	}
	if created != 2 || provisioned == nil {
		t.Fatalf("native publication boundary not exercised: created=%d, competitor completed=%v", created, provisioned != nil)
	}
	for name, before := range provisioned {
		after, err := ReadSecret(stateDir, name)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("creator changed competitor's %s: %v", name, err)
		}
	}
}

func TestNativePrivateDirectoryPreservesUnsafeExisting(t *testing.T) {
	sid, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	for name, dacl := range map[string]string{
		"unprotected": "D:(A;OICI;FA;;;" + sid + ")(A;OICI;FA;;;SY)",
		"extra ACE":   "D:P(A;OICI;FA;;;" + sid + ")(A;OICI;FA;;;SY)(A;OICI;FR;;;WD)",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "existing")
			descriptor, err := securityDescriptor("O:" + sid + dacl)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.LocalFree(syscall.Handle(descriptor))
			p, err := syscall.UTF16PtrFromString(path)
			if err != nil {
				t.Fatal(err)
			}
			attrs := syscall.SecurityAttributes{Length: uint32(unsafe.Sizeof(syscall.SecurityAttributes{})), SecurityDescriptor: descriptor}
			if err := syscall.CreateDirectory(p, &attrs); err != nil {
				t.Fatal(err)
			}
			if name == "unprotected" {
				created, err := querySecuritySDDL(path)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("CreateDirectory owner/DACL before explicit unprotection: %s", created)
				// Omitting P from creation SDDL does not guarantee an
				// unprotected result. Explicitly clear protection on this
				// negative fixture with the native security-information flag.
				const unprotectedDaclSecurityInformation = 0x20000000
				dacl, err := securityDescriptorDacl(descriptor)
				if err != nil {
					t.Fatal(err)
				}
				status, _, _ := procSetNamedSecurity.Call(
					uintptr(unsafe.Pointer(p)), seFileObject,
					daclSecurityInformation|unprotectedDaclSecurityInformation,
					0, 0, dacl, 0,
				)
				if status != 0 {
					t.Fatalf("clear fixture DACL protection: %v", syscall.Errno(status))
				}
			}
			marker := filepath.Join(path, "keep")
			if err := os.WriteFile(marker, []byte("unchanged"), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := querySecuritySDDL(path)
			if err != nil {
				t.Fatal(err)
			}
			// Assert the realized native policy, not just the input SDDL, so
			// a safe fixture cannot masquerade as a verifier failure.
			_, actualDACL, hasDACL := strings.Cut(before, "D:")
			control, _, hasACE := strings.Cut(actualDACL, "(")
			if !hasDACL || !hasACE {
				t.Fatalf("fixture has no concrete DACL: %s", before)
			}
			if name == "unprotected" && strings.Contains(control, "P") {
				t.Fatalf("fixture must actually be unprotected: %s", before)
			}
			if name == "extra ACE" && !strings.Contains(actualDACL, ";;;WD)") {
				t.Fatalf("fixture must actually grant Everyone: %s", before)
			}
			t.Logf("unsafe fixture owner/DACL before EnsureState: %s", before)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			var failure *Error
			if err := EnsureState(path); !errors.As(err, &failure) || failure.Code != CodeInsecurePermissions {
				t.Fatalf("unsafe existing directory must be rejected: %v", err)
			}
			// Also exercise the native already-exists result, not just Lstat.
			if err := mkdirPrivate(path); !errors.Is(err, os.ErrExist) {
				t.Fatalf("existing directory error = %v, want os.ErrExist", err)
			}
			after, err := querySecuritySDDL(path)
			if err != nil || before != after {
				t.Fatalf("existing owner/DACL changed: %q -> %q (%v)", before, after, err)
			}
			afterInfo, err := os.Stat(path)
			if err != nil || !os.SameFile(info, afterInfo) {
				t.Fatalf("existing directory was replaced: %v", err)
			}
			entries, err := os.ReadDir(path)
			if err != nil || len(entries) != 1 || entries[0].Name() != "keep" {
				t.Fatalf("failed initialization changed contents: %v, %v", entries, err)
			}
			data, err := os.ReadFile(marker)
			if err != nil || string(data) != "unchanged" {
				t.Fatalf("existing content changed: %q, %v", data, err)
			}
		})
	}
}

func TestNativePrivateDirectoryPaths(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	for _, kind := range []string{"unicode spaces", "absolute long", "relative long", "extended long"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(base, kind, "测试 state")
			if kind != "unicode spaces" {
				path = filepath.Join(path, strings.Repeat("a", 100), strings.Repeat("b", 100), strings.Repeat("c", 100))
			}
			if kind == "relative long" {
				var err error
				path, err = filepath.Rel(base, path)
				if err != nil {
					t.Fatal(err)
				}
			}
			if kind == "extended long" {
				if strings.HasPrefix(path, `\\`) {
					path = `\\?\UNC\` + path[2:]
				} else {
					path = `\\?\` + path
				}
			}
			if err := EnsurePrivateDir(path); err != nil {
				t.Fatal(err)
			}
			if err := mkdirPrivate(path); !errors.Is(err, os.ErrExist) {
				t.Fatalf("existing directory error = %v, want os.ErrExist", err)
			}
			if err := EnsurePrivateDir(path); err != nil {
				t.Fatalf("revalidate existing directory: %v", err)
			}
		})
	}
}

func TestNativePrivateDirectoryCreateErrors(t *testing.T) {
	base := t.TempDir()
	for _, path := range []string{filepath.Join(base, "missing", "child"), filepath.Join(base, "invalid\x00name")} {
		if err := mkdirPrivate(path); err == nil || errors.Is(err, os.ErrExist) {
			t.Fatalf("mkdirPrivate(%q) = %v, want an error other than os.ErrExist", path, err)
		}
	}
	path := filepath.Join(base, "file")
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mkdirPrivate(path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing file error = %v, want os.ErrExist", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "keep" {
		t.Fatalf("existing file changed: %q, %v", data, err)
	}
}

// A private directory must reach handle type validation, not fail the native
// open with generic access denied (which credentials maps to permission_denied).
func TestNativePrivateDirectoryReadRejectedAsUnsafeType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "测试 private directory")
	if err := EnsurePrivateDir(path); err != nil {
		t.Fatal(err)
	}
	data, err := ReadPrivateFile(path, 1024)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeUnsafePath {
		t.Fatalf("directory read = %v, want %s from handle type validation, not generic access denied", err, CodeUnsafePath)
	}
	if !strings.Contains(failure.Detail, "not the expected object type") {
		t.Fatalf("directory must be rejected by the handle type check: %v", err)
	}
	if data != nil {
		t.Fatal("directory rejection must return no content")
	}
}

// OpenFileIdentity must resolve the file ID from the handle it opened. A
// pathname Lstat defers that lookup to os.SameFile, which after a replacement
// would describe the replacement instead of the snapshot taken before it.
func TestOpenFileIdentityResolvesBeforeReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := OpenFileIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	// Keep the snapshot's object alive under another name so the replacement
	// cannot reuse its file ID.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before.Info(), after) {
		t.Fatal("identity was resolved after the pathname replacement")
	}
}

func TestOpenFileIdentityLongRelativePath(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	segment := strings.Repeat("a", 100)
	dir := filepath.Join(segment, segment, segment)
	if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "accounts.json")
	f, err := os.Create(filepath.Join(base, path))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenFileIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	if !os.SameFile(got.Info(), want) {
		t.Fatal("long relative path snapshot does not match the open file")
	}
}
