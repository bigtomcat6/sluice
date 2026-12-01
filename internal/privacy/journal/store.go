package journal

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"sluice/internal/jsonstrict"
)

// diskLine is one JSONL line. A day file holds only two kinds: a finished
// request summary and a durable gap statement. A gap line is how a previous
// drop, write failure, eviction or unclean run stays visible for as long as
// the day is retained, so a later successful write cannot erase a gap.
type diskLine struct {
	Version int     `json:"v"`
	Kind    string  `json:"kind"`
	Record  *Record `json:"record,omitempty"`
	// Agg is the record's bounded hit aggregation. It lives next to the record
	// so summary distributions stay exact when the visible values were cut at
	// 256, while the record wire keeps its approved field set.
	Agg    *recordAgg `json:"agg,omitempty"`
	At     *time.Time `json:"at,omitempty"`
	Reason string     `json:"reason,omitempty"`
	Count  uint64     `json:"count,omitempty"`
}

const (
	lineKindRecord = "record"
	lineKindGap    = "gap"

	gapDropped     = "dropped"
	gapUnclean     = "unclean"
	gapEvicted     = "evicted"
	gapWriteFailed = "write_failed"
	gapCorrupt     = "corrupt"
	gapClock       = "clock"
)

// maxLineBytes bounds one parsed summary line. A record carries at most 256
// detail entries and no body, so this is generous while still refusing a
// corrupt or hostile line instead of allocating it.
const maxLineBytes = 256 << 10

// maxGapLineBytes reserves room for the single gap statement a trimmed day file
// prepends, so a rewrite never lands above the byte budget.
const maxGapLineBytes = 512

// fileSystem is the narrow file seam. Production uses the OS primitives; tests
// replace write/sync to inject a deterministic ENOSPC or a blocking write.
// It is deliberately not a general filesystem abstraction.
type fileSystem struct {
	openRoot   func(string) (*os.Root, error)
	openAppend func(*os.Root, string) (*os.File, error)
	openExists func(*os.Root, string) (*os.File, error)
	write      func(*os.File, []byte) (int, error)
	read       func(*os.File, []byte) (int, error)
	syncFile   func(*os.File) error
	closeFile  func(*os.File) error
	chmod      func(*os.File, os.FileMode) error
	rename     func(*os.Root, string, string) error
	remove     func(*os.Root, string) error
	readDir    func(*os.Root) ([]os.DirEntry, error)
	syncDir    func(*os.Root) error
}

func defaultFileSystem() *fileSystem {
	return &fileSystem{
		openRoot: func(dir string) (*os.Root, error) { return os.OpenRoot(dir) },
		openAppend: func(root *os.Root, name string) (*os.File, error) {
			return root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		},
		openExists: func(root *os.Root, name string) (*os.File, error) {
			return root.OpenFile(name, os.O_WRONLY, 0)
		},
		write:     func(f *os.File, data []byte) (int, error) { return f.Write(data) },
		read:      func(f *os.File, data []byte) (int, error) { return f.Read(data) },
		syncFile:  func(f *os.File) error { return f.Sync() },
		closeFile: func(f *os.File) error { return f.Close() },
		chmod:     func(f *os.File, mode os.FileMode) error { return f.Chmod(mode) },
		rename:    func(root *os.Root, oldName, newName string) error { return root.Rename(oldName, newName) },
		remove:    func(root *os.Root, name string) error { return root.Remove(name) },
		readDir:   readRootDir,
		syncDir:   syncRootDirectory,
	}
}

func mergeFileSystem(in *fileSystem) *fileSystem {
	out := defaultFileSystem()
	if in == nil {
		return out
	}
	if in.openRoot != nil {
		out.openRoot = in.openRoot
	}
	if in.openAppend != nil {
		out.openAppend = in.openAppend
	}
	if in.openExists != nil {
		out.openExists = in.openExists
	}
	if in.write != nil {
		out.write = in.write
	}
	if in.read != nil {
		out.read = in.read
	}
	if in.syncFile != nil {
		out.syncFile = in.syncFile
	}
	if in.closeFile != nil {
		out.closeFile = in.closeFile
	}
	if in.chmod != nil {
		out.chmod = in.chmod
	}
	if in.rename != nil {
		out.rename = in.rename
	}
	if in.remove != nil {
		out.remove = in.remove
	}
	if in.readDir != nil {
		out.readDir = in.readDir
	}
	if in.syncDir != nil {
		out.syncDir = in.syncDir
	}
	return out
}

func readRootDir(root *os.Root) ([]os.DirEntry, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, readErr := dir.ReadDir(-1)
	closeErr := dir.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return entries, nil
}

func syncRootDirectory(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func dayFileName(day time.Time) string {
	return dayFilePrefix + day.UTC().Format("2006-01-02") + dayFileSuffix
}

func parseDayFileName(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, dayFilePrefix) || !strings.HasSuffix(name, dayFileSuffix) {
		return time.Time{}, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(name, dayFilePrefix), dayFileSuffix)
	day, err := time.ParseInLocation("2006-01-02", body, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}

// writeAll drives one complete write through the seam so a short write cannot
// silently truncate a line.
func writeAll(fs *fileSystem, f *os.File, data []byte) error {
	remaining := data
	for len(remaining) > 0 {
		n, err := fs.write(f, remaining)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(remaining) {
			return io.ErrShortWrite
		}
		remaining = remaining[n:]
	}
	return nil
}

// appendLine appends one complete line and syncs it. The day file is created on
// demand with the exact private file mode. A failed create/write/sync leaves no
// claim that the line is durable.
func appendLine(root *os.Root, fs *fileSystem, name string, line diskLine) (int64, error) {
	raw, err := json.Marshal(line)
	if err != nil {
		return 0, ErrInvalid
	}
	// Refuse an unreadable line before opening or writing a day file. The
	// producer normally admits bounded rows; this also defends other callers.
	if len(raw)+1 > maxLineBytes {
		return 0, ErrTooLarge
	}
	raw = append(raw, '\n')
	f, err := fs.openAppend(root, name)
	if err != nil {
		return 0, err
	}
	created := false
	if info, statErr := root.Lstat(name); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			_ = fs.closeFile(f)
			return 0, ErrUnavailable
		}
		if info.Size() == 0 {
			created = true
		}
	}
	if created {
		if err := fs.chmod(f, 0o600); err != nil {
			_ = fs.closeFile(f)
			return 0, err
		}
	}
	if err := writeAll(fs, f, raw); err != nil {
		_ = fs.closeFile(f)
		return 0, err
	}
	if err := fs.syncFile(f); err != nil {
		_ = fs.closeFile(f)
		return 0, err
	}
	if err := fs.closeFile(f); err != nil {
		return 0, err
	}
	return int64(len(raw)), nil
}

// markerLine is the private run marker. Its existence at Open means the
// previous process did not reach a durable clean close.
type markerLine struct {
	Version   int       `json:"version"`
	StartedAt time.Time `json:"started_at"`
}

func writeRunMarker(root *os.Root, fs *fileSystem, now time.Time) error {
	raw, err := json.Marshal(markerLine{Version: diskLineVersion, StartedAt: now.UTC()})
	if err != nil {
		return ErrInvalid
	}
	f, err := root.OpenFile(runMarkerName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := fs.chmod(f, 0o600); err != nil {
		_ = fs.closeFile(f)
		return err
	}
	if err := writeAll(fs, f, raw); err != nil {
		_ = fs.closeFile(f)
		return err
	}
	if err := fs.syncFile(f); err != nil {
		_ = fs.closeFile(f)
		return err
	}
	return fs.closeFile(f)
}

func removeRunMarker(root *os.Root, fs *fileSystem) error {
	if err := fs.remove(root, runMarkerName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fs.syncDir(root)
}

func runMarkerExists(root *os.Root) (bool, error) {
	info, err := root.Lstat(runMarkerName)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0, nil
}

// clearMarkerName is the private marker left by a successful clear. It is the
// only durable statement that history before that instant was deliberately
// deleted, so an empty list after a clear is not reported as unavailable.
const clearMarkerName = "cleared.json"

// readClearedMarker reads the clear boundary. A missing marker is not an error;
// an unreadable marker makes the window unavailable rather than inventing a
// zero-history state.
func (j *Journal) readClearedMarker() (time.Time, bool) {
	raw, ok := j.readSmallPrivate(clearMarkerName)
	if !ok {
		return time.Time{}, false
	}
	var marker struct {
		Version int       `json:"version"`
		At      time.Time `json:"at"`
	}
	if err := json.Unmarshal(raw, &marker); err != nil || marker.Version != diskLineVersion || marker.At.IsZero() {
		return time.Time{}, false
	}
	return marker.At.UTC(), true
}

// writeClearedMarker publishes the clear boundary privately and durably. A
// failure leaves no claim that the clear completed.
func (j *Journal) writeClearedMarker(at time.Time) error {
	return j.withRoot(func(root *os.Root) error { return j.writeClearedMarkerAt(root, at) })
}

// writeClearedMarkerAt writes the marker through an already-held root, for a
// caller that owns the exclusive disk lock.
func (j *Journal) writeClearedMarkerAt(root *os.Root, at time.Time) error {
	raw, err := json.Marshal(struct {
		Version int       `json:"version"`
		At      time.Time `json:"at"`
	}{Version: diskLineVersion, At: at.UTC()})
	if err != nil {
		return ErrInvalid
	}
	return j.writeSmallPrivateAt(root, clearMarkerName, raw)
}

// evictionMarkerName is the single private statement that a retained day file
// was removed by the retention policy. It is separate from the day files so the
// fact survives the rotation it describes.
const evictionMarkerName = "evicted.json"

// readEvictionMarker reads the newest evicted day. A missing marker means no
// eviction has been observed in this directory.
func (j *Journal) readEvictionMarker() (time.Time, uint64, bool) {
	raw, ok := j.readSmallPrivate(evictionMarkerName)
	if !ok {
		return time.Time{}, 0, false
	}
	var marker struct {
		Version int       `json:"version"`
		Through time.Time `json:"through"`
		Count   uint64    `json:"count"`
	}
	if err := json.Unmarshal(raw, &marker); err != nil || marker.Version != diskLineVersion || marker.Through.IsZero() {
		return time.Time{}, 0, false
	}
	return marker.Through.UTC(), marker.Count, true
}

// writeEvictionMarker publishes the eviction boundary privately and durably.
func (j *Journal) writeEvictionMarker(through time.Time, count uint64) error {
	raw, err := json.Marshal(struct {
		Version int       `json:"version"`
		Through time.Time `json:"through"`
		Count   uint64    `json:"count"`
	}{Version: diskLineVersion, Through: through.UTC(), Count: count})
	if err != nil {
		return ErrInvalid
	}
	return j.writeSmallPrivate(evictionMarkerName, raw)
}

func (j *Journal) removeEvictionMarker() error {
	err := j.withRoot(func(root *os.Root) error { return j.fs.remove(root, evictionMarkerName) })
	if err != nil && !errors.Is(err, ErrUnavailable) {
		if !isNotExist(err) {
			return err
		}
	}
	return nil
}

// readSmallPrivate reads one small private marker without following a symlink.
func (j *Journal) readSmallPrivate(name string) ([]byte, bool) {
	var out []byte
	err := j.withRoot(func(root *os.Root) error {
		info, statErr := root.Lstat(name)
		if errors.Is(statErr, os.ErrNotExist) {
			return errMarkerAbsent
		}
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 1024 {
			return ErrUnavailable
		}
		f, openErr := root.Open(name)
		if openErr != nil {
			return ErrUnavailable
		}
		defer func() { _ = j.fs.closeFile(f) }()
		raw := make([]byte, 1024)
		n, readErr := j.fs.read(f, raw)
		if readErr != nil && !errors.Is(readErr, io.EOF) || n <= 0 {
			return ErrUnavailable
		}
		out = append([]byte(nil), raw[:n]...)
		return nil
	})
	if err != nil {
		return nil, false
	}
	return out, true
}

// writeSmallPrivate replaces one small private marker atomically through the
// same create-then-rename sequence the settings repository uses.
func (j *Journal) writeSmallPrivate(name string, raw []byte) error {
	return j.withRoot(func(root *os.Root) error { return j.writeSmallPrivateAt(root, name, raw) })
}

// writeSmallPrivateAt is writeSmallPrivate for a caller that already holds the
// exclusive disk lock and the pinned root.
func (j *Journal) writeSmallPrivateAt(root *os.Root, name string, raw []byte) error {
	stage := "." + name + ".staged"
	_ = j.fs.remove(root, stage)
	f, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = j.fs.closeFile(f)
			_ = j.fs.remove(root, stage)
		}
	}()
	if err := j.fs.chmod(f, 0o600); err != nil {
		return err
	}
	if err := writeAll(j.fs, f, raw); err != nil {
		return err
	}
	if err := j.fs.syncFile(f); err != nil {
		return err
	}
	if err := j.fs.closeFile(f); err != nil {
		return err
	}
	cleanup = false
	if err := j.fs.rename(root, stage, name); err != nil {
		_ = j.fs.remove(root, stage)
		return err
	}
	return j.fs.syncDir(root)
}

func isNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}

// errMarkerAbsent is an internal sentinel: a missing optional marker is not an
// operational failure.
var errMarkerAbsent = errors.New("journal: marker absent")

// clearedAtTime returns the durable clear boundary under the state lock.
func (j *Journal) clearedAtTime() time.Time {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.clearedAt
}

// dayFiles scans the private root and returns the retained day files, newest
// first, with their sizes. An unexpected object with a day name is not
// trusted: it makes the disk unavailable instead of being read as data.
func dayFiles(root *os.Root, fs *fileSystem) ([]dayFile, error) {
	entries, err := fs.readDir(root)
	if err != nil {
		return nil, err
	}
	files := make([]dayFile, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		day, ok := parseDayFileName(name)
		if !ok {
			continue
		}
		info, statErr := root.Lstat(name)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, ErrUnavailable
		}
		files = append(files, dayFile{name: name, day: day, size: info.Size()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].day.After(files[j].day) })
	return files, nil
}

type dayFile struct {
	name string
	day  time.Time
	size int64
}

// scanDay streams one day file line by line. A trailing unterminated fragment
// is a concurrent append, not corruption: it is ignored. A terminated line that
// is not a strict, valid summary is reported as corrupt so coverage can say the
// range cannot be proven complete.
func scanDay(root *os.Root, fs *fileSystem, name string, visit func(diskLine) error) (bool, error) {
	f, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer fs.closeFile(f)
	reader := &lineReader{fs: fs, file: f}
	corrupt := false
	for {
		raw, complete, readErr := reader.next(maxLineBytes + 1)
		if readErr != nil {
			return corrupt, readErr
		}
		if len(raw) == 0 && !complete {
			return corrupt, nil
		}
		if !complete {
			// A concurrent append may be mid-line; it is not durable evidence
			// either way and is ignored rather than called corrupt.
			return corrupt, nil
		}
		line, ok := parseLine(raw)
		if !ok {
			corrupt = true
			continue
		}
		if err := visit(line); err != nil {
			return corrupt, err
		}
	}
}

// lineReader reads newline-delimited records from one private day file without
// loading the file. It reuses a single buffer and only grows up to the line
// budget, so a huge or corrupt line is refused by size.
type lineReader struct {
	fs   *fileSystem
	file *os.File
	buf  []byte
	eof  bool
}

func (r *lineReader) next(limit int) ([]byte, bool, error) {
	for {
		if at := indexByte(r.buf, '\n'); at >= 0 {
			line := r.buf[:at]
			r.buf = r.buf[at+1:]
			return line, true, nil
		}
		if r.eof {
			rest := r.buf
			r.buf = nil
			return rest, false, nil
		}
		if len(r.buf) > limit {
			// Drop the oversized fragment up to the next newline so the file
			// can still be scanned; the caller sees the same corrupt verdict.
			if err := r.discardLine(); err != nil {
				return nil, false, err
			}
			return nil, true, nil
		}
		chunk := make([]byte, 32<<10)
		n, err := r.fs.read(r.file, chunk)
		if n > 0 {
			r.buf = append(r.buf, chunk[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.eof = true
				continue
			}
			return nil, false, err
		}
		if n == 0 {
			r.eof = true
		}
	}
}

func (r *lineReader) discardLine() error {
	for {
		if at := indexByte(r.buf, '\n'); at >= 0 {
			r.buf = r.buf[at+1:]
			return nil
		}
		r.buf = r.buf[:0]
		chunk := make([]byte, 32<<10)
		n, err := r.fs.read(r.file, chunk)
		if n > 0 {
			r.buf = append(r.buf, chunk[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.eof = true
				return nil
			}
			return err
		}
		if n == 0 {
			r.eof = true
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i := 0; i < len(b); i++ {
		if b[i] == c {
			return i
		}
	}
	return -1
}

// parseLine strictly validates one durable line: bounded size, UTF-8, the
// duplicate/depth scanner, the exact field set and only safe values.
func parseLine(raw []byte) (diskLine, bool) {
	if len(raw) == 0 || len(raw) > maxLineBytes {
		return diskLine{}, false
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return diskLine{}, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return diskLine{}, false
	}
	versionRaw, ok := obj["v"]
	if !ok {
		return diskLine{}, false
	}
	var version int
	if err := json.Unmarshal(versionRaw, &version); err != nil || version != diskLineVersion {
		return diskLine{}, false
	}
	kindRaw, ok := obj["kind"]
	if !ok {
		return diskLine{}, false
	}
	var kind string
	if err := json.Unmarshal(kindRaw, &kind); err != nil {
		return diskLine{}, false
	}
	switch kind {
	case lineKindRecord:
		// v, kind, record and the optional bounded aggregation; nothing else.
		if len(obj) < 3 || len(obj) > 4 {
			return diskLine{}, false
		}
		for key := range obj {
			switch key {
			case "v", "kind", "record", "agg":
			default:
				return diskLine{}, false
			}
		}
		recordRaw, ok := obj["record"]
		if !ok {
			return diskLine{}, false
		}
		var record Record
		if err := json.Unmarshal(recordRaw, &record); err != nil {
			return diskLine{}, false
		}
		if !validStoredRecord(record) {
			return diskLine{}, false
		}
		if aggRaw, ok := obj["agg"]; ok {
			var agg recordAgg
			if err := json.Unmarshal(aggRaw, &agg); err != nil || !validStoredAgg(agg) {
				return diskLine{}, false
			}
			record.agg = agg
		}
		if record.agg.empty() && len(record.Values) > 0 {
			// A line written before the bounded aggregation existed can only be
			// reconstructed from its retained rows; it never claims more than
			// it can prove.
			record.agg = aggregateHits(record.Values)
		}
		return diskLine{Version: version, Kind: kind, Record: &record}, true
	case lineKindGap:
		if len(obj) < 3 || len(obj) > 5 {
			return diskLine{}, false
		}
		for key := range obj {
			switch key {
			case "v", "kind", "at", "reason", "count":
			default:
				return diskLine{}, false
			}
		}
		atRaw, ok := obj["at"]
		if !ok {
			return diskLine{}, false
		}
		var at time.Time
		if err := json.Unmarshal(atRaw, &at); err != nil || at.IsZero() {
			return diskLine{}, false
		}
		at = at.UTC()
		reasonRaw, ok := obj["reason"]
		if !ok {
			return diskLine{}, false
		}
		var reason string
		if err := json.Unmarshal(reasonRaw, &reason); err != nil || !gapReasonOK(reason) {
			return diskLine{}, false
		}
		line := diskLine{Version: version, Kind: kind, At: &at, Reason: reason}
		if countRaw, ok := obj["count"]; ok {
			if err := json.Unmarshal(countRaw, &line.Count); err != nil {
				return diskLine{}, false
			}
		}
		return line, true
	default:
		return diskLine{}, false
	}
}

func gapReasonOK(reason string) bool {
	switch reason {
	case gapDropped, gapUnclean, gapEvicted, gapWriteFailed, gapCorrupt, gapClock:
		return true
	default:
		return false
	}
}

// validStoredRecord revalidates a durable record: the ID/filter grammar, the
// fixed action/by sets and the value bounds. A line that fails is treated as
// corrupt, never as a record with arbitrary content.
func validStoredRecord(record Record) bool {
	if record.ID == "" || len(record.ID) > maxRecordIDBytes || !safeToken(record.ID) {
		return false
	}
	if record.Time.IsZero() {
		return false
	}
	if len(record.Link) > maxFilterBytes || len(record.Provider) > maxFilterBytes ||
		len(record.Model) > maxFilterBytes || len(record.PolicyRevision) > maxFilterBytes ||
		len(record.Session) > maxSessionBytes || len(record.ErrorCode) > maxErrorCode {
		return false
	}
	if len(record.Values) > maxRecordValues || record.ExtraValues < 0 {
		return false
	}
	for _, hit := range record.Values {
		if !safeToken(hit.ID) || len(hit.ID) > maxRecordIDBytes {
			return false
		}
		if actionNameOK(hit.Action) {
			continue
		}
		return false
	}
	return true
}

// validStoredAgg revalidates a persisted aggregation: bounded rows, safe
// strings, known actions and a plausible occurrence count.
func validStoredAgg(agg recordAgg) bool {
	if len(agg.Entries) > maxDistributionEntries {
		return false
	}
	for _, entry := range agg.Entries {
		if len(entry.Kind) > maxFilterBytes || len(entry.By) > maxFilterBytes {
			return false
		}
		if !actionNameOK(entry.Action) || entry.Count == 0 {
			return false
		}
	}
	return true
}

func actionNameOK(action string) bool {
	switch action {
	case actionMask, actionWarn, actionBlock:
		return true
	default:
		return false
	}
}

// removeDay deletes one day file through the pinned root. A missing file is not
// an error: another lifecycle step may already have removed it.
func removeDay(root *os.Root, fs *fileSystem, name string) error {
	if !strings.HasPrefix(name, dayFilePrefix) {
		return ErrInvalid
	}
	err := fs.remove(root, name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// retainedDays prunes day files outside the retention window and above the
// byte budget. It returns the files to evict whole, newest last, plus the single
// day file that still exceeds the budget on its own and must be trimmed rather
// than dropped: the byte promise is a hard cap, so the newest day cannot be
// exempt from it.
func retainedDays(files []dayFile, today time.Time, retainDays int, maxBytes int64) (evict []dayFile, trim *dayFile) {
	boundary := startOfDayUTC(today).AddDate(0, 0, -(retainDays - 1))
	remaining := make([]dayFile, 0, len(files))
	for _, file := range files {
		if file.day.Before(boundary) {
			evict = append(evict, file)
			continue
		}
		remaining = append(remaining, file)
	}
	// The retention promise is both a day count and a byte budget: keep at
	// most retainDays newest UTC days even if the clock did not advance, so a
	// long backfill cannot grow the history past the approved count.
	for len(remaining) > retainDays {
		victim := remaining[len(remaining)-1]
		remaining = remaining[:len(remaining)-1]
		evict = append(evict, victim)
	}
	var total int64
	for _, file := range remaining {
		total += file.size
	}
	for total > maxBytes && len(remaining) > 1 {
		victim := remaining[len(remaining)-1]
		remaining = remaining[:len(remaining)-1]
		total -= victim.size
		evict = append(evict, victim)
	}
	sort.Slice(evict, func(i, j int) bool { return evict[i].day.After(evict[j].day) })
	if len(remaining) == 1 && remaining[0].size > maxBytes {
		victim := remaining[0]
		return evict, &victim
	}
	return evict, nil
}

// trimPlan is the bounded rewrite of one day file that is still over the byte
// budget after every older day was evicted. It keeps the newest complete lines
// that fit and states the exact number of discarded observations durably.
type trimPlan struct {
	file    dayFile
	content []byte
	dropped uint64
}

// planTrim builds a trimPlan for one oversized day file. It reads the file
// sequentially and keeps only the newest suffix that fits, so the memory used is
// bounded by the budget plus one line rather than by the file size.
//
// The rewrite targets a slice of the budget (a fixed headroom) rather than the
// exact cap, so a day that keeps receiving records is trimmed once per headroom
// of new history instead of rewriting the whole file on every append.
func planTrim(root *os.Root, fs *fileSystem, file dayFile, maxBytes int64) (trimPlan, bool, error) {
	target := maxBytes - maxBytes/8
	if target <= 0 {
		target = maxBytes
	}
	limit := target - maxGapLineBytes
	if limit < 0 {
		limit = 0
	}
	f, err := root.Open(file.name)
	if err != nil {
		return trimPlan{}, false, err
	}
	defer func() { _ = fs.closeFile(f) }()
	type keptLine struct {
		raw   []byte
		kind  string
		count uint64
		at    time.Time
	}
	reader := &lineReader{fs: fs, file: f}
	var kept []keptLine
	var buffered int64
	var dropped uint64
	// droppedAt is the newest observation that is about to be discarded, so the
	// loss statement is placed inside the timestamp range it describes rather
	// than at the day boundary (a window can start later in the day).
	droppedAt := file.day.UTC()
	noteDropped := func(at time.Time) {
		if !at.IsZero() && at.After(droppedAt) {
			droppedAt = at.UTC()
		}
	}
	for {
		raw, complete, readErr := reader.next(maxLineBytes + 1)
		if readErr != nil {
			return trimPlan{}, false, readErr
		}
		if !complete {
			if len(raw) > 0 {
				// A trailing fragment cannot be re-read as a complete line and
				// is discarded by the rewrite, so it is stated as a loss.
				dropped++
			}
			break
		}
		line, ok := parseLine(raw)
		if !ok {
			// An unreadable line is a lost observation and is stated as such.
			dropped++
			continue
		}
		at := file.day
		if line.Kind == lineKindGap && line.At != nil {
			at = *line.At
		} else if line.Record != nil {
			at = line.Record.Time
		}
		kept = append(kept, keptLine{raw: append([]byte(nil), raw...), kind: line.Kind, count: line.Count, at: at})
		buffered += int64(len(raw)) + 1
		for buffered > limit && len(kept) > 0 {
			victim := kept[0]
			if victim.kind == lineKindGap {
				// A discarded gap statement's count is the loss it stated, so
				// folding it into the new statement keeps the total exact.
				dropped += victim.count
			} else {
				dropped++
			}
			noteDropped(victim.at)
			buffered -= int64(len(victim.raw)) + 1
			kept = kept[1:]
		}
	}
	if dropped == 0 {
		return trimPlan{}, false, nil
	}
	utc := droppedAt.UTC()
	gap := diskLine{Version: diskLineVersion, Kind: lineKindGap, At: &utc, Reason: gapEvicted, Count: dropped}
	head, marshalErr := json.Marshal(gap)
	if marshalErr != nil {
		return trimPlan{}, false, ErrInvalid
	}
	content := make([]byte, 0, len(head)+1+int(buffered))
	content = append(content, head...)
	content = append(content, '\n')
	for _, line := range kept {
		content = append(content, line.raw...)
		content = append(content, '\n')
	}
	return trimPlan{file: file, content: content, dropped: dropped}, true, nil
}

// rewriteDay replaces one day file atomically with trimmed content.
func rewriteDay(root *os.Root, fs *fileSystem, name string, content []byte) error {
	stage := "." + name + ".trim"
	_ = fs.remove(root, stage)
	f, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = fs.closeFile(f)
			_ = fs.remove(root, stage)
		}
	}()
	if err := fs.chmod(f, 0o600); err != nil {
		return err
	}
	if err := writeAll(fs, f, content); err != nil {
		return err
	}
	if err := fs.syncFile(f); err != nil {
		return err
	}
	if err := fs.closeFile(f); err != nil {
		return err
	}
	cleanup = false
	if err := fs.rename(root, stage, name); err != nil {
		_ = fs.remove(root, stage)
		return err
	}
	return fs.syncDir(root)
}
