package modelcatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sluice/internal/platform"
	"strings"
	"time"
)

func (s *Service) loadMetadata() {
	if s.cacheDir == "" {
		return
	}
	if platform.EnsurePrivateDir(s.cacheDir) != nil {
		return
	}
	raw, e := platform.ReadPrivateFile(filepath.Join(s.cacheDir, "metadata.json"), MetadataMaxBytes)
	if e != nil {
		return
	}
	m, e := ParseMetadata(strings.NewReader(string(raw)))
	if e != nil {
		return
	}
	s.metadata = m
	s.metadataStale = true
	if info, e := os.Stat(filepath.Join(s.cacheDir, "metadata.json")); e == nil {
		s.metadataStamp = info.ModTime().UTC().Format(time.RFC3339Nano)
		s.metadataLoadedAt = info.ModTime().UTC()
	}
	hash := sha256.Sum256(raw)
	s.metadataRevision = hex.EncodeToString(hash[:])
	s.rememberPriceSnapshot(m, s.metadataStamp)
}
func (s *Service) saveMetadata(raw []byte) error {
	if s.cacheDir == "" {
		return nil
	}
	if platform.EnsurePrivateDir(s.cacheDir) != nil {
		return ErrUnavailable
	}
	path := filepath.Join(s.cacheDir, "metadata.json")
	if _, e := os.Lstat(path); e == nil {
		if _, e := platform.ReadPrivateFile(path, MetadataMaxBytes); e != nil {
			return ErrUnavailable
		}
	} else if !os.IsNotExist(e) {
		return ErrUnavailable
	}
	f, e := platform.CreatePrivateTemp(s.cacheDir, ".metadata-*")
	if e != nil {
		return ErrUnavailable
	}
	defer os.Remove(f.Name())
	_, e = f.Write(raw)
	if e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return ErrUnavailable
	}
	if s.commitMetadata(f.Name(), path) != nil {
		return ErrUnavailable
	}
	return nil
}
