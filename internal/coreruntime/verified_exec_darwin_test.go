//go:build darwin

package coreruntime

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// procargsVector assembles a synthetic kernel vector with the exact shape the
// parser requires: argc, exec path, argv, env, then the kernel-owned region.
func procargsVector(argv, env []string, tokens ...string) []byte {
	buf := make([]byte, 4)
	binary.LittleEndian.PutUint32(buf, uint32(len(argv)))
	buf = append(buf, "/usr/bin/held"...)
	buf = append(buf, 0)
	for i := 0; i < 3; i++ {
		buf = append(buf, 0)
	}
	for _, value := range argv {
		buf = append(buf, value...)
		buf = append(buf, 0)
	}
	for _, value := range env {
		buf = append(buf, value...)
		buf = append(buf, 0)
	}
	for _, token := range tokens {
		buf = append(buf, token...)
		buf = append(buf, 0)
	}
	return buf
}

func TestParseProcessExecutableIdentityAcceptsCompleteProof(t *testing.T) {
	argv := []string{"/private/held", "--flag"}
	env := []string{"PATH=/usr/bin:/bin", ""}
	buf := procargsVector(argv, env,
		"ptr_munge=", "main_stack=", "executable_file=0x1a0100000e,0x14006f87", "th_port=")
	got, err := parseProcessExecutableIdentity(buf, argv, env)
	if err != nil {
		t.Fatalf("valid proof rejected: %v", err)
	}
	if got.FSID != 0x1a0100000e || got.FileID != 0x14006f87 {
		t.Fatalf("identity = %#x,%#x", got.FSID, got.FileID)
	}
}

func TestParseProcessExecutableIdentityRejectsUnprovedShapes(t *testing.T) {
	argv := []string{"/private/held", "--flag"}
	env := []string{"PATH=/usr/bin:/bin"}
	valid := procargsVector(argv, env, "executable_file=0x1,0x2")
	cases := map[string]struct {
		buf  []byte
		argv []string
		env  []string
	}{
		"missing token":        {procargsVector(argv, env, "ptr_munge=", "main_stack="), argv, env},
		"duplicate token":      {procargsVector(argv, env, "executable_file=0x1,0x2", "executable_file=0x1,0x2"), argv, env},
		"malformed value":      {procargsVector(argv, env, "executable_file=0x1"), argv, env},
		"overflowing value":    {procargsVector(argv, env, "executable_file=0x10000000000000000,0x2"), argv, env},
		"truncated vector":     {valid[:len(valid)-3], argv, env},
		"truncated header":     {valid[:3], argv, env},
		"missing exec path":    {append([]byte{2, 0, 0, 0, 0}, valid[5:]...), argv, env},
		"argc mismatch":        {procargsVector([]string{"/x"}, env, "executable_file=0x1,0x2"), argv, env},
		"argv mismatch":        {procargsVector([]string{"/other", "--flag"}, env, "executable_file=0x1,0x2"), argv, env},
		"env mismatch":         {procargsVector(argv, []string{"PATH=/nope"}, "executable_file=0x1,0x2"), argv, env},
		"environment forgery":  {procargsVector(argv, []string{"executable_file=0xdead,0xbeef"}), argv, []string{"executable_file=0xdead,0xbeef"}},
		"empty expected argv0": {valid, []string{""}, env},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseProcessExecutableIdentity(tc.buf, tc.argv, tc.env); err == nil {
				t.Fatalf("%s accepted", name)
			}
		})
	}
}

// TestParseProcessExecutableIdentityRejectsForgedTrailingEnv proves text after
// the exact env bounds is never accepted as environment: only the kernel token
// counts, and an env entry shaped like the token stays in the env region.
func TestParseProcessExecutableIdentityRejectsForgedTrailingEnv(t *testing.T) {
	argv := []string{"/private/held"}
	env := []string{"A=1", "executable_file=0xdead,0xbeef"}
	buf := procargsVector(argv, env)
	if _, err := parseProcessExecutableIdentity(buf, argv, env); err == nil {
		t.Fatal("environment-shaped text was accepted as kernel proof")
	}
}

func TestFdExecutableIdentityMatchesStat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, []byte("held\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := fdExecutableIdentity(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatal(err)
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
		t.Fatal(err)
	}
	want := ExecutableIdentity{
		FSID:   uint64(uint32(fs.Fsid.Val[1]))<<32 | uint64(uint32(fs.Fsid.Val[0])),
		FileID: st.Ino,
	}
	if got != want {
		t.Fatalf("identity = %#x,%#x want %#x,%#x", got.FSID, got.FileID, want.FSID, want.FileID)
	}
}
