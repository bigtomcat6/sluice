package reasoningcarry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"sluice/internal/platform"
)

// Stable error codes. Detail never contains record fields, ciphertext or tool
// ids.
const (
	CodeUnsafeState = "reasoning_carry_unsafe_state"
	CodeUnavailable = "reasoning_carry_unavailable"
	CodeMissing     = "reasoning_carry_missing"
	CodeCorrupt     = "reasoning_carry_corrupt"
	CodeInvalid     = "reasoning_carry_invalid"
)

// Error is a record-store failure carrying a stable category.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func carryErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

var recordName = regexp.MustCompile(`^(turn-)?[0-9a-f]{64}\.json$`)

// Store holds immutable per-ID records and shared turn phase snapshots.
type Store struct {
	dir string
	now func() time.Time
	mu  sync.Mutex
}

type storedRecord struct {
	Data     json.RawMessage `json:"data"`
	Checksum string          `json:"checksum"`
}

type phaseSnapshot struct {
	Round  string        `json:"round"`
	Phases map[int]Phase `json:"phases"`
}

func recordChecksum(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// Open verifies the private state directory, creates or verifies the private
// carry directory, and proves it is writable before any request can rely on it.
// It never creates the state directory itself.
func Open(stateDir string) (*Store, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, carryErr(CodeUnsafeState, "empty state directory")
	}
	if err := platform.VerifyPrivateDir(stateDir); err != nil {
		return nil, carryErr(CodeUnsafeState, "state directory is not private")
	}
	dir := filepath.Join(stateDir, DirName)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return nil, carryErr(CodeUnsafeState, "record directory is not private")
	}
	store := &Store{dir: dir, now: func() time.Time { return time.Now().UTC() }}
	if err := store.CheckWritable(); err != nil {
		return nil, err
	}
	return store, nil
}

// Dir returns the private record directory. It is used only by maintenance and
// tests, never for logging record contents.
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// CheckWritable proves the record directory still accepts a private atomic
// write. A request that may produce sealed reasoning calls this before send.
func (s *Store) CheckWritable() error {
	if s == nil || platform.VerifyPrivateDir(s.dir) != nil {
		return carryErr(CodeUnavailable, "record store is not configured")
	}
	f, err := platform.CreatePrivateTemp(s.dir, ".probe-*")
	if err != nil {
		return carryErr(CodeUnavailable, "record directory is not writable")
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write([]byte{0}); err != nil {
		_ = f.Close()
		return carryErr(CodeUnavailable, "record directory is not writable")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return carryErr(CodeUnavailable, "record directory is not writable")
	}
	if err := f.Close(); err != nil {
		return carryErr(CodeUnavailable, "record directory is not writable")
	}
	if err := platform.VerifyPrivateFile(name); err != nil {
		return carryErr(CodeUnavailable, "record directory is not private")
	}
	return nil
}

func (s *Store) path(replacement string) (string, error) {
	if !ValidID(replacement) {
		return "", carryErr(CodeInvalid, "replacement id is not Router-owned")
	}
	sum := sha256.Sum256([]byte(replacement))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:])+".json"), nil
}

func (s *Store) phasePath(round string) (string, error) {
	path, err := s.path(round)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.dir, "turn-"+filepath.Base(path)), nil
}

// Save persists one record before the replacement id may be exposed to a
// client. The write is atomic: a private temp is verified and renamed over the
// final name.
func (s *Store) Save(record Record) error {
	if s == nil || platform.VerifyPrivateDir(s.dir) != nil {
		return carryErr(CodeUnavailable, "record store is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateRecord(record); err != nil {
		return err
	}
	path, err := s.path(record.Replacement)
	if err != nil {
		return err
	}
	return s.publish(path, record, false)
}

// SavePhases replaces the one authoritative phase snapshot for a turn. The
// caller does not publish a new ID or a successful terminal until it returns.
func (s *Store) SavePhases(round string, phases map[int]Phase) error {
	if s == nil || platform.VerifyPrivateDir(s.dir) != nil {
		return carryErr(CodeUnavailable, "record store is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.phasePath(round)
	if err != nil {
		return err
	}
	return s.publish(path, phaseSnapshot{Round: round, Phases: phases}, true)
}

func (s *Store) publish(path string, value any, preservePrior bool) error {
	data, err := json.Marshal(value)
	if err != nil {
		return carryErr(CodeInvalid, "record cannot be encoded")
	}
	raw, err := json.Marshal(storedRecord{Data: data, Checksum: recordChecksum(data)})
	if err != nil {
		return carryErr(CodeInvalid, "record cannot be encoded")
	}
	if len(raw) > MaxRecordBytes {
		return carryErr(CodeInvalid, "record exceeds the fixed limit")
	}
	f, err := platform.CreatePrivateTemp(s.dir, ".record-*")
	if err != nil {
		return carryErr(CodeUnavailable, "record cannot be staged")
	}
	staged := f.Name()
	defer os.Remove(staged)
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return carryErr(CodeUnavailable, "record cannot be written")
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return carryErr(CodeUnavailable, "record cannot be written")
	}
	if err := f.Close(); err != nil {
		return carryErr(CodeUnavailable, "record cannot be written")
	}
	if err := platform.VerifyPrivateFile(staged); err != nil {
		return carryErr(CodeUnavailable, "record staging file is not private")
	}
	var dir *os.File
	var prior string
	if runtime.GOOS != "windows" {
		dir, err = os.Open(s.dir)
		if err != nil {
			return carryErr(CodeUnavailable, "record directory cannot be synced")
		}
		defer dir.Close()
		if preservePrior {
			// Keep the old private inode until the replacement is durable.
			// This lets a failed directory sync restore the last snapshot.
			backup := staged + ".prior"
			if err := os.Link(path, backup); err == nil {
				prior = backup
				defer func() {
					if prior != "" {
						_ = os.Remove(prior)
					}
				}()
			} else if !errors.Is(err, os.ErrNotExist) {
				return carryErr(CodeUnavailable, "record cannot be staged")
			}
		}
	}
	if err := os.Rename(staged, path); err != nil {
		return carryErr(CodeUnavailable, "record cannot be published")
	}
	if dir != nil && dir.Sync() != nil {
		if prior != "" {
			if err := os.Rename(prior, path); err != nil {
				prior = "" // Preserve the old inode if the filesystem cannot roll back.
				return carryErr(CodeUnavailable, "record cannot be rolled back")
			}
			_ = dir.Sync()
		}
		return carryErr(CodeUnavailable, "record directory cannot be synced")
	}
	return nil
}

func (s *Store) Load(replacement string) (Record, error) {
	return s.Reader().Load(replacement)
}

// Reader pins one phase snapshot per round for a single restore request, so
// a late stream update cannot split a set of sibling IDs across two versions.
type Reader struct {
	store  *Store
	phases map[string]map[int]Phase
}

func (s *Store) Reader() *Reader { return &Reader{store: s} }

func (r *Reader) Load(replacement string) (Record, error) {
	s := r.store
	if s == nil || platform.VerifyPrivateDir(s.dir) != nil {
		return Record{}, carryErr(CodeUnavailable, "record store is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := s.path(replacement)
	if err != nil {
		return Record{}, err
	}
	var record Record
	if err := s.read(path, &record); err != nil {
		return Record{}, err
	}
	if record.Replacement != replacement {
		return Record{}, carryErr(CodeCorrupt, "record does not match its id")
	}
	if err := validateRecord(record); err != nil {
		return Record{}, err
	}
	if record.Version == 2 && record.HasText {
		phases := r.phases[record.Round]
		if phases == nil {
			phasePath, err := s.phasePath(record.Round)
			if err != nil {
				return Record{}, err
			}
			var snapshot phaseSnapshot
			if err := s.read(phasePath, &snapshot); err != nil {
				return Record{}, err
			}
			if snapshot.Round != record.Round || snapshot.Phases == nil {
				return Record{}, carryErr(CodeCorrupt, "snapshot does not match its round")
			}
			phases = snapshot.Phases
			if r.phases == nil {
				r.phases = make(map[string]map[int]Phase)
			}
			r.phases[record.Round] = phases
		}
		phase, ok := phases[record.BeforeCall]
		if !ok || phase.Null && !phase.Set {
			return Record{}, carryErr(CodeCorrupt, "record phase is missing or inconsistent")
		}
		record.Phase, record.HasPhase, record.PhaseNull = phase.Value, phase.Set, phase.Null
	}
	return record, nil
}

// read is called under the store lock and refreshes only its own files.
func (s *Store) read(path string, value any) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return carryErr(CodeMissing, "record is missing")
	}
	if err != nil || !info.Mode().IsRegular() {
		return carryErr(CodeUnavailable, "record cannot be read")
	}
	now := s.now()
	if !info.ModTime().After(now.Add(-Retention)) {
		return carryErr(CodeMissing, "record has expired")
	}
	raw, err := platform.ReadPrivateFile(path, MaxRecordBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return carryErr(CodeMissing, "record is missing")
		}
		var platErr *platform.Error
		if errors.As(err, &platErr) && platErr.Code == platform.CodeFileTooLarge {
			return carryErr(CodeCorrupt, "record exceeds the fixed limit")
		}
		return carryErr(CodeUnavailable, "record cannot be read")
	}
	var stored storedRecord
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Checksum != recordChecksum(stored.Data) {
		return carryErr(CodeCorrupt, "record checksum does not match")
	}
	if err := json.Unmarshal(stored.Data, value); err != nil {
		return carryErr(CodeCorrupt, "record is not valid")
	}
	// Marking the read is best effort: a failed touch only shortens the
	// record's retention, never its restore eligibility.
	_ = os.Chtimes(path, now, now)
	return nil
}

// Prune removes records not read for Retention. It only considers its own
// record filenames and leaves everything else alone.
func (s *Store) Prune(now time.Time) (int, error) {
	if s == nil || s.dir == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if platform.VerifyPrivateDir(s.dir) != nil {
		return 0, carryErr(CodeUnavailable, "record directory is not private")
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, carryErr(CodeUnavailable, "record directory cannot be listed")
	}
	cutoff := now.Add(-Retention)
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() || !recordName.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, entry.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

func validateRecord(record Record) error {
	if record.Version != 1 && record.Version != 2 {
		return carryErr(CodeInvalid, "record version is not supported")
	}
	if !ValidID(record.Replacement) {
		return carryErr(CodeInvalid, "replacement id is not Router-owned")
	}
	if record.Original == "" || len(record.Original) > 1024 {
		return carryErr(CodeInvalid, "record original call id is invalid")
	}
	if record.Chain == "" || record.Model == "" || record.Endpoint == "" || record.Round == "" {
		return carryErr(CodeInvalid, "record chain is missing")
	}
	if record.Version == 2 && (!ValidID(record.Round) || record.HasPhase || record.Phase != "" || record.PhaseNull) {
		return carryErr(CodeInvalid, "record turn snapshot reference is invalid")
	}
	if record.BeforeCall < 0 || record.BeforeCall > 255 {
		return carryErr(CodeInvalid, "record call position is invalid")
	}
	if len(record.Items) > MaxItems {
		return carryErr(CodeInvalid, "record reasoning item count is invalid")
	}
	if record.Issuer.ProviderID == "" || record.Issuer.Protocol == "" || record.Issuer.CanonicalURL == "" || record.Issuer.WireModel == "" {
		return carryErr(CodeInvalid, "record issuer is incomplete")
	}
	for _, item := range record.Items {
		if item.Ciphertext == "" {
			return carryErr(CodeInvalid, "record reasoning item has no ciphertext")
		}
	}
	if record.PhaseNull && !record.HasPhase {
		return carryErr(CodeInvalid, "record reasoning phase is inconsistent")
	}
	return nil
}
