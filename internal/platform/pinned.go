package platform

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// PinnedDir is one existing directory opened as an os.Root. Every operation
// below it is confined to that directory: a descendant replaced by a symlink
// can never redirect a read, write, rename or removal outside the pin.
//
// Migration uses this for its correction pass. The pre-rename chain check
// rejects symlinks for a clear early failure; the pin then keeps the later
// rewrite from following a path that changed after that check.
type PinnedDir struct {
	root *os.Root
}

// PinDir opens an existing directory without accepting a symlink at its final
// component. Ancestors above the pin are the caller's own trusted boundary.
func PinDir(path string) (*PinnedDir, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, platErr(CodeUnsafePath, "pinned directory must be absolute")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(path))
	}
	if !info.IsDir() {
		return nil, platErr(CodeUnsafePath, "%s is not a directory", filepath.Base(path))
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return checkedPin(root, info)
}

func (p *PinnedDir) Close() error {
	if p == nil || p.root == nil {
		return nil
	}
	return p.root.Close()
}

// cleanDescendant rejects absolute paths, "." and parent traversal so every
// relative name stays below the pin.
func cleanDescendant(rel string, allowSelf bool) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", platErr(CodeUnsafePath, "pinned path must be relative")
	}
	clean := filepath.Clean(rel)
	if clean == "." {
		if allowSelf {
			return clean, nil
		}
		return "", platErr(CodeUnsafePath, "pinned path must name a descendant")
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", platErr(CodeUnsafePath, "pinned path escapes its directory")
	}
	return clean, nil
}

// checkComponents rejects a symlink or non-directory at every component above
// the final one. It returns the cleaned relative name for the final Lstat.
func (p *PinnedDir) checkComponents(rel string, allowSelf bool) (string, error) {
	clean, err := cleanDescendant(rel, allowSelf)
	if err != nil {
		return "", err
	}
	if clean == "." {
		return clean, nil
	}
	parts := strings.Split(clean, string(filepath.Separator))
	for index := 1; index < len(parts); index++ {
		current := filepath.Join(parts[:index]...)
		info, err := p.root.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(current))
		}
		if !info.IsDir() {
			return "", platErr(CodeUnsafePath, "%s is not a directory", filepath.Base(current))
		}
	}
	return clean, nil
}

// verifyDescendant rejects a symlink at any component below the pin and checks
// the final object's type.
func (p *PinnedDir) verifyDescendant(rel string, wantDir, allowSelf bool) (os.FileInfo, error) {
	clean, err := p.checkComponents(rel, allowSelf)
	if err != nil {
		return nil, err
	}
	info, err := p.root.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(clean))
	}
	if info.IsDir() != wantDir {
		return nil, platErr(CodeUnsafePath, "%s is not the expected object type", filepath.Base(clean))
	}
	if !wantDir && !info.Mode().IsRegular() {
		return nil, platErr(CodeUnsafePath, "%s is not a regular file", filepath.Base(clean))
	}
	return info, nil
}

// OpenDir opens one descendant directory as its own pin after rejecting a
// symlink at any component. A later replacement with a symlink cannot escape
// the returned root.
func (p *PinnedDir) OpenDir(rel string) (*PinnedDir, error) {
	clean, err := cleanDescendant(rel, false)
	if err != nil {
		return nil, err
	}
	want, err := p.verifyDescendant(clean, true, false)
	if err != nil {
		return nil, err
	}
	child, err := p.root.OpenRoot(clean)
	if err != nil {
		return nil, err
	}
	pin, err := checkedPin(child, want)
	if err != nil {
		return nil, err
	}
	current, err := p.verifyDescendant(clean, true, false)
	if err != nil || !os.SameFile(want, current) {
		_ = pin.Close()
		return nil, platErr(CodeUnsafePath, "%s changed while opening", filepath.Base(rel))
	}
	return pin, nil
}

func checkedPin(root *os.Root, want os.FileInfo) (*PinnedDir, error) {
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(want, actual) {
		_ = root.Close()
		return nil, platErr(CodeUnsafePath, "directory changed while opening")
	}
	return &PinnedDir{root: root}, nil
}

// SameDir compares open directory identities, not their pathnames.
func (p *PinnedDir) SameDir(other *PinnedDir) bool {
	if p == nil || other == nil {
		return p == other
	}
	a, errA := p.root.Stat(".")
	b, errB := other.root.Stat(".")
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// Sync commits changes to the directory namespace before its owner performs
// an external effect that requires the record to survive interruption.
func (p *PinnedDir) Sync() error {
	f, err := p.root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// RenamePinnedDirNoReplace moves the verified source name without resolving
// either parent again. The source must still name the preflight object.
func RenamePinnedDirNoReplace(from *PinnedDir, old string, to *PinnedDir, new string, want *PinnedDir) error {
	if old == "." || new == "." || old == ".." || new == ".." ||
		filepath.Base(old) != old || filepath.Base(new) != new {
		return platErr(CodeUnsafePath, "rename requires sibling entry names")
	}
	current, err := from.OpenDir(old)
	if err != nil {
		return err
	}
	defer current.Close()
	if !current.SameDir(want) {
		return platErr(CodeUnsafePath, "rename source directory changed after preflight")
	}
	oldParent, err := from.root.Open(".")
	if err != nil {
		return err
	}
	defer oldParent.Close()
	newParent, err := to.root.Open(".")
	if err != nil {
		return err
	}
	defer newParent.Close()
	if err := renameDirNoReplaceAt(int(oldParent.Fd()), old, int(newParent.Fd()), new); err != nil {
		return err
	}
	moved, err := to.OpenDir(new)
	if err != nil {
		return err
	}
	defer moved.Close()
	if !moved.SameDir(want) {
		return platErr(CodeUnsafePath, "renamed directory does not match preflight")
	}
	return nil
}

// ReadDir lists one descendant directory. Symlink entries are reported to the
// caller through Lstat and are never followed here.
func (p *PinnedDir) ReadDir(rel string) ([]os.DirEntry, error) {
	clean, err := cleanDescendant(rel, true)
	if err != nil {
		return nil, err
	}
	if _, err := p.verifyDescendant(clean, true, true); err != nil {
		return nil, err
	}
	f, err := p.root.Open(clean)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// Lstat reports one descendant without following a final symlink and without
// traversing any symlinked component below the pin.
func (p *PinnedDir) Lstat(rel string) (os.FileInfo, error) {
	clean, err := cleanDescendant(rel, false)
	if err != nil {
		return nil, err
	}
	return p.verifyDescendant(clean, true, false)
}

// LstatAny is Lstat without requiring a final object type. A symlink at the
// final component is still rejected rather than followed.
func (p *PinnedDir) LstatAny(rel string) (os.FileInfo, error) {
	clean, err := p.checkComponents(rel, false)
	if err != nil {
		return nil, err
	}
	info, err := p.root.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, platErr(CodeUnsafePath, "%s is a symlink", filepath.Base(clean))
	}
	return info, nil
}

// ReadFile reads at most maxBytes from one private descendant file. The private
// policy is applied to the opened descriptor, not re-read from the pathname.
func (p *PinnedDir) ReadFile(rel string, maxBytes int64) ([]byte, error) {
	clean, err := cleanDescendant(rel, false)
	if err != nil {
		return nil, err
	}
	if _, err := p.verifyDescendant(clean, false, false); err != nil {
		return nil, err
	}
	f, err := p.root.OpenFile(clean, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := verifyPrivateHandle(f, filepath.Base(clean)); err != nil {
		return nil, err
	}
	return readBounded(f, maxBytes)
}

func (p *PinnedDir) ReadSecret(name string) ([]byte, error) {
	if !isSecretName(name) {
		return nil, platErr(CodeUnsafePath, "unknown migration secret")
	}
	value, err := p.ReadFile(name, secretMaxBytes(name))
	if err != nil {
		return nil, err
	}
	if err := validateSecretValue(name, value); err != nil {
		return nil, err
	}
	return value, nil
}

// VerifyFile re-validates one descendant private regular file without reading
// its contents. It is the pinned counterpart of VerifyPrivateFile.
func (p *PinnedDir) VerifyFile(rel string) error {
	clean, err := cleanDescendant(rel, false)
	if err != nil {
		return err
	}
	if _, err := p.verifyDescendant(clean, false, false); err != nil {
		return err
	}
	f, err := p.root.OpenFile(clean, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyPrivateHandle(f, filepath.Base(clean))
}

// ReplaceFile atomically replaces a private descendant file with data. The
// temporary file is created, made private and synced inside the pinned
// directory; the final rename is a confined os.Root rename.
func (p *PinnedDir) ReplaceFile(rel string, data []byte) error {
	clean, err := cleanDescendant(rel, false)
	if err != nil {
		return err
	}
	if existing, err := p.verifyDescendant(clean, false, false); err == nil {
		if !existing.Mode().IsRegular() {
			return platErr(CodeUnsafePath, "%s is not a regular file", filepath.Base(clean))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temp, err := pinnedTempName()
	if err != nil {
		return err
	}
	f, err := p.root.OpenFile(temp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		_ = p.root.Remove(temp)
	}()
	if err := privatizePinnedHandle(f, false); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := verifyPrivateHandle(f, temp); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		closed = true
		return err
	}
	closed = true
	if err := p.root.Rename(temp, clean); err != nil {
		return err
	}
	if _, err := p.verifyDescendant(clean, false, false); err != nil {
		return err
	}
	return nil
}

// Rename moves one descendant to a free sibling name without following a
// symlink at either component. The destination must not exist.
func (p *PinnedDir) Rename(oldRel, newRel string) error {
	oldClean, err := cleanDescendant(oldRel, false)
	if err != nil {
		return err
	}
	newClean, err := cleanDescendant(newRel, false)
	if err != nil {
		return err
	}
	if _, err := p.verifyDescendant(oldClean, false, false); err != nil {
		return err
	}
	if _, err := p.root.Lstat(newClean); err == nil {
		return platErr(CodeFileExists, "%s already exists", filepath.Base(newClean))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return p.root.Rename(oldClean, newClean)
}

// Remove removes one non-directory descendant without following a symlink.
func (p *PinnedDir) Remove(rel string) error {
	clean, err := cleanDescendant(rel, false)
	if err != nil {
		return err
	}
	if _, err := p.verifyDescendant(clean, false, false); err != nil {
		return err
	}
	return p.root.Remove(clean)
}

func pinnedTempName() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", platErr(CodeUnsafePath, "temporary name entropy unavailable")
	}
	return ".migration-" + hex.EncodeToString(raw[:]), nil
}
