package pkgbuild

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Entry is one archive member. Name is relative to the archive's single
// top-level directory.
type Entry struct {
	Name string
	Mode os.FileMode
	Data []byte
}

// ArchiveMember describes an entry read back from an archive.
type ArchiveMember struct {
	Name       string
	Mode       os.FileMode
	Size       int64
	Symlink    bool
	LinkTarget string
}

// WriteTarGz writes one deterministic gzip-compressed tar archive containing a
// single top-level directory named prefix. Entries are sorted by name and all
// volatile header fields are fixed, so identical input yields identical bytes.
func WriteTarGz(w io.Writer, prefix string, entries []Entry, modTime time.Time) error {
	if err := validateEntries(prefix, entries); err != nil {
		return err
	}
	gz, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}
	// A fixed gzip header keeps the container deterministic.
	gz.ModTime = modTime
	gz.OS = 255
	tw := tar.NewWriter(gz)
	ordered := sortedEntries(entries)
	for _, entry := range ordered {
		header := &tar.Header{
			Name:     path.Join(prefix, entry.Name),
			Mode:     int64(entry.Mode.Perm()),
			Size:     int64(len(entry.Data)),
			ModTime:  modTime,
			Typeflag: tar.TypeReg,
			Format:   tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if _, err := tw.Write(entry.Data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// WriteZip writes one deterministic zip archive containing a single top-level
// directory named prefix.
func WriteZip(w io.Writer, prefix string, entries []Entry, modTime time.Time) error {
	if err := validateEntries(prefix, entries); err != nil {
		return err
	}
	zw := zip.NewWriter(w)
	for _, entry := range sortedEntries(entries) {
		header := &zip.FileHeader{
			Name:     path.Join(prefix, entry.Name),
			Method:   zip.Deflate,
			Modified: modTime,
		}
		header.SetMode(entry.Mode)
		fw, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		if _, err := fw.Write(entry.Data); err != nil {
			return err
		}
	}
	return zw.Close()
}

func validateEntries(prefix string, entries []Entry) error {
	if err := safePrefix(prefix); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if err := safeRelativeName(entry.Name); err != nil {
			return fmt.Errorf("archive member %q: %w", entry.Name, err)
		}
		if seen[entry.Name] {
			return fmt.Errorf("duplicate archive member %q", entry.Name)
		}
		seen[entry.Name] = true
		if !entry.Mode.IsRegular() {
			return fmt.Errorf("archive member %q must be a regular file", entry.Name)
		}
	}
	return nil
}

func sortedEntries(entries []Entry) []Entry {
	ordered := append([]Entry(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	return ordered
}

func safePrefix(prefix string) error {
	if err := safeRelativeName(prefix); err != nil {
		return fmt.Errorf("archive prefix %q: %w", prefix, err)
	}
	if strings.Contains(prefix, "/") {
		return fmt.Errorf("archive prefix %q must be a single directory", prefix)
	}
	return nil
}

// ListArchive reads and validates the member list of a package archive. It
// rejects traversal names, absolute names, symlinks/hardlinks and duplicate
// entries before any caller can act on them.
func ListArchive(archivePath string) ([]ArchiveMember, error) {
	format, err := detectFormat(archivePath)
	if err != nil {
		return nil, err
	}
	if format == "zip" {
		return listZip(archivePath)
	}
	return listTarGz(archivePath)
}

// ExtractArchive extracts a package archive into destDir, refusing symlinks,
// hardlinks, traversal and absolute members. Format is detected from the bytes.
func ExtractArchive(archivePath, destDir string) error {
	format, err := detectFormat(archivePath)
	if err != nil {
		return err
	}
	if format == "zip" {
		return extractZip(archivePath, destDir)
	}
	return extractTarGz(archivePath, destDir)
}

func detectFormat(archivePath string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 4)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", err
	}
	head = head[:n]
	switch {
	case len(head) >= 4 && bytes.Equal(head[:4], []byte("PK\x03\x04")):
		return "zip", nil
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		return "tar.gz", nil
	default:
		return "", fmt.Errorf("%s is not a supported zip or gzip archive", archivePath)
	}
}

func listZip(archivePath string) ([]ArchiveMember, error) {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	seen := map[string]bool{}
	members := make([]ArchiveMember, 0, len(reader.File))
	for _, file := range reader.File {
		member := ArchiveMember{
			Name:    file.Name,
			Mode:    file.Mode(),
			Size:    int64(file.UncompressedSize64),
			Symlink: file.Mode()&os.ModeSymlink != 0,
		}
		if err := validateMember(&member, seen); err != nil {
			return nil, err
		}
		members = append(members, member)
	}
	return members, nil
}

func listTarGz(archivePath string) ([]ArchiveMember, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	var members []ArchiveMember
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		member := ArchiveMember{
			Name:       header.Name,
			Mode:       os.FileMode(header.Mode),
			Size:       header.Size,
			Symlink:    header.Typeflag == tar.TypeSymlink,
			LinkTarget: header.Linkname,
		}
		if header.Typeflag == tar.TypeLink {
			return nil, fmt.Errorf("hard link member %q is not allowed", header.Name)
		}
		if err := validateMember(&member, seen); err != nil {
			return nil, err
		}
		members = append(members, member)
	}
	return members, nil
}

func validateMember(member *ArchiveMember, seen map[string]bool) error {
	if err := safeRelativeName(member.Name); err != nil {
		return fmt.Errorf("archive member %q: %w", member.Name, err)
	}
	if seen[member.Name] {
		return fmt.Errorf("duplicate archive member %q", member.Name)
	}
	seen[member.Name] = true
	if member.Symlink {
		return fmt.Errorf("symlink member %q is not allowed", member.Name)
	}
	return nil
}

func extractZip(archivePath, destDir string) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	seen := map[string]bool{}
	for _, file := range reader.File {
		member := ArchiveMember{Name: file.Name, Mode: file.Mode(), Symlink: file.Mode()&os.ModeSymlink != 0}
		if err := validateMember(&member, seen); err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if _, err := resolveInside(destDir, file.Name); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(destDir, filepath.FromSlash(file.Name)), 0o755); err != nil {
				return err
			}
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return err
		}
		if err := writeMember(destDir, file.Name, file.Mode(), data); err != nil {
			return err
		}
	}
	return nil
}

func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		member := ArchiveMember{
			Name:    header.Name,
			Mode:    os.FileMode(header.Mode),
			Symlink: header.Typeflag == tar.TypeSymlink,
		}
		if header.Typeflag == tar.TypeLink {
			return fmt.Errorf("hard link member %q is not allowed", header.Name)
		}
		if err := validateMember(&member, seen); err != nil {
			return err
		}
		if header.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(filepath.Join(destDir, filepath.FromSlash(header.Name)), 0o755); err != nil {
				return err
			}
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if err := writeMember(destDir, header.Name, os.FileMode(header.Mode), data); err != nil {
			return err
		}
	}
	return nil
}

func writeMember(destDir, name string, mode os.FileMode, data []byte) error {
	resolved, err := resolveInside(destDir, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return err
	}
	perm := mode.Perm()
	if perm == 0 {
		perm = 0o644
	}
	return os.WriteFile(resolved, data, perm)
}
