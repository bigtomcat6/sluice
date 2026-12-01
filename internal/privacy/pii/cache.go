package pii

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"sluice/internal/platform"
	"sluice/internal/privacy"
)

// Detection cache bounds from the approved capacity design: at most 200,000
// texts and 64 MiB of charged entries per cache, evicted least-recently-used
// first. Each detector's cache is independent, so both the Go and optional ORT
// Guard engines get the same full bound. The charge is what the entry really
// retains, not the original text: a key digest, the spans and their labels.
const (
	cacheMaxEntries = 200_000
	cacheMaxBytes   = 64 << 20

	// cacheSaveInterval is the minimum spacing between ordinary snapshot
	// writes. A batch that lands during the interval leaves the cache dirty;
	// the disk owner's trailing-edge timer writes it without waiting for
	// another batch. Close's flush bypasses this interval.
	cacheSaveInterval = 30 * time.Second

	// cacheDomain is the independent HMAC domain of the detection cache. The
	// derivation key handed in by the caller is never used directly: the cache
	// derives its own key, and every entry is an HMAC of that key over the text.
	cacheDomain = "modelrouter/privacy-cache/v1"
	// cacheTagDomain names the file identity written beside the entries so a
	// file from another key, model or detector format is never read as this
	// one's.
	cacheTagDomain = "modelrouter/privacy-cache/v1/file"
	// cacheEntryDomain separates one text's key from the file identity.
	cacheEntryDomain = "modelrouter/privacy-cache/v1/text"

	cacheMagic = "pcache01"
	// cacheEntryOverhead charges the map/list/key bookkeeping of one entry.
	cacheEntryOverhead = 64
	// cacheSpanCharge charges one span's two offsets and its label.
	cacheSpanCharge = 16
	// cacheFileSlack is the fixed room beside the charged entry bytes for the
	// magic, file identity and entry headers of a written cache file.
	cacheFileSlack = 64 << 10
	// cacheMinKeyBytes refuses a caller key too short to be a derived key.
	cacheMinKeyBytes = 16

	cacheDirectoryName = "detection"
	cacheFileName      = "positions.bin"
	cacheTempPattern   = ".positions-*"
)

// errCacheKey reports that the caller's derived key is unusable for the cache.
// It never carries the key or its length.
var errCacheKey = fmt.Errorf("privacy cache key unavailable")

// cacheKey is one derived session identity: the HMAC key entries are built from
// and the path-free tag that identifies this key/model/format on disk.
type cacheKey struct {
	session []byte
	tag     [32]byte
}

// deriveCacheKey turns the caller's derived detection key into the cache's own
// key. The artifact and detector identities are part of the derivation, so a
// model, helper or format change misses every earlier entry even across a
// restart.
func deriveCacheKey(base []byte, identity privacy.ModelIdentity) (cacheKey, error) {
	if len(base) < cacheMinKeyBytes {
		return cacheKey{}, errCacheKey
	}
	mac := hmac.New(sha256.New, base)
	writeField := func(value string) {
		var length [4]byte
		binary.LittleEndian.PutUint32(length[:], uint32(len(value)))
		_, _ = mac.Write(length[:])
		_, _ = mac.Write([]byte(value))
	}
	writeField(cacheDomain)
	writeField(identity.ModelSHA256)
	writeField(identity.HelperArchiveSHA256)
	writeField(identity.Target)
	writeField(identity.DetectorVersion)
	// An empty engine is the legacy in-process identity and keeps every
	// previously derived cache key byte-for-byte unchanged. The optional engine
	// appends one field only for its own derived identity.
	if identity.Engine != "" {
		writeField(identity.Engine)
	}
	session := mac.Sum(nil)

	tagMAC := hmac.New(sha256.New, session)
	_, _ = tagMAC.Write([]byte(cacheTagDomain))
	var tag [32]byte
	copy(tag[:], tagMAC.Sum(nil))
	return cacheKey{session: session, tag: tag}, nil
}

// textKey is one text's cache key under this session.
func (k cacheKey) textKey(text string) [32]byte {
	mac := hmac.New(sha256.New, k.session)
	_, _ = mac.Write([]byte(cacheEntryDomain))
	_, _ = mac.Write([]byte(text))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

// cacheEntry is one cached detection result. Generation fences it: an entry
// recorded before a cache reset is never served afterwards, even if a late
// writeback re-published the file.
type cacheEntry struct {
	key        [32]byte
	generation uint64
	spans      []privacy.Found
	cost       int64
}

func cacheEntryCost(spans []privacy.Found) int64 {
	cost := int64(cacheEntryOverhead + 32)
	for _, span := range spans {
		cost += cacheSpanCharge + int64(len(span.Label))
	}
	return cost
}

// detectionCache is the bounded, persisted detection result cache. All entries
// are position/label pairs; no text, no original value and no provider data is
// ever retained.
type detectionCache struct {
	directory string
	path      string
	write     func(*os.File, []byte) (int, error)
	// remove is os.Remove in production; tests inject a failure seam to prove
	// the pending fence intent and the flush error surface deterministically.
	remove func(string) error
	read   func(string, int64) ([]byte, error)

	mu         sync.Mutex
	entries    map[[32]byte]*lruNode
	lru        *lruList
	bytes      int64
	generation uint64
	tag        [32]byte
	loaded     bool
	// version counts memory mutations that need persistence. savedVersion is
	// the version most recently published to disk. They are compared instead of
	// a dirty bool so a put that lands while a snapshot is being encoded cannot
	// be lost when that snapshot finishes.
	version      uint64
	savedVersion uint64
	// lastSave is when the most recent ordinary snapshot attempt started. The
	// disk owner keeps at least saveInterval between those attempts. now and
	// saveInterval are seams for tests; production uses the monotonic wall clock.
	lastSave     time.Time
	saveInterval time.Duration
	now          func() time.Time
	// Cumulative lookup and capacity-eviction counters. They are process-local
	// and survive ResetCache/fence because they describe observations, not the
	// entries a reset removed. Oversized entries refused before insertion are
	// not victims and are not counted as evictions.
	hits      uint64
	misses    uint64
	evictions uint64
	// A single cold reader publishes the complete scope before any waiter
	// reports a hit, corruption or miss. Fences need not wait for its I/O.
	loadDone        chan struct{}
	loadInvalidated bool
	// staleFile reports that the file on disk may still hold entries of a
	// fenced generation. It is set by fence() and remains set until the disk
	// owner has removed or replaced that file, so nothing can load a fenced
	// result back into a newer generation — not even after a failed reset.
	staleFile bool
	// damaged reports that the file belonging to this exact tag/generation was
	// present but its own persistence format was corrupt. Every cache-only
	// lookup in this same scope must fail closed until a new snapshot replaces
	// the file; a miss would silently rescan around untrusted data.
	damaged bool
	// pendingInvalidate reports that the disk owner still owes the removal of a
	// fenced file. Close settles it before the owner exits.
	pendingInvalidate bool
	// progress retains unfinished long-text piece prefixes. It is memory-only,
	// bounded and expiring, and shares this cache's key and generation scope, so
	// a reset, removal or detector identity change clears it with the
	// whole-text entries.
	progress *guardProgressStore
	// progressWake asks the disk owner to re-arm its expiry timer after a
	// prefix was stored or cleared. The timer lives on that owner, so expiry
	// needs no extra goroutine and cannot run after the cache stopped.
	progressWake chan struct{}

	commands chan cacheCommand
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

type cacheCommandKind uint8

const (
	cacheCommandSave cacheCommandKind = iota
	cacheCommandFlush
	cacheCommandReset
	// cacheCommandInvalidate removes the on-disk copy without touching memory.
	// It is the fence's disk half: once a generation is fenced the file may
	// never be reloaded, not even by a later process.
	cacheCommandInvalidate
)

type cacheCommand struct {
	kind cacheCommandKind
	ctx  context.Context
	done chan error
}

type lruList struct {
	head, tail *lruNode
}

type lruNode struct {
	entry      cacheEntry
	prev, next *lruNode
}

func newLRUList() *lruList { return &lruList{} }

func (l *lruList) pushFront(node *lruNode) {
	node.prev = nil
	node.next = l.head
	if l.head != nil {
		l.head.prev = node
	}
	l.head = node
	if l.tail == nil {
		l.tail = node
	}
}

func (l *lruList) remove(node *lruNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		l.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		l.tail = node.prev
	}
	node.prev, node.next = nil, nil
}

func (l *lruList) moveToFront(node *lruNode) {
	l.remove(node)
	l.pushFront(node)
}

func newDetectionCache(dir string, write func(*os.File, []byte) (int, error)) *detectionCache {
	path := ""
	if dir != "" {
		path = filepath.Join(dir, cacheFileName)
	}
	c := &detectionCache{
		directory:    dir,
		path:         path,
		write:        write,
		remove:       os.Remove,
		read:         platform.ReadPrivateFile,
		entries:      make(map[[32]byte]*lruNode),
		lru:          newLRUList(),
		progress:     newGuardProgressStore(),
		progressWake: make(chan struct{}, 1),
		commands:     make(chan cacheCommand, 1),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
		now:          time.Now,
		saveInterval: cacheSaveInterval,
	}
	return c
}

// loop is the cache's single disk owner. Every write and every clear runs on
// this goroutine, so a reset is ordered after any write that already started and
// no two writes race for the file. A fenced file is invalidated before any
// command runs, so a save can never publish it again.
//
// The same owner also arms the single expiry timer for retained prefixes and the
// single trailing-edge save timer. Both are stopped on exit, so neither needs a
// goroutine of its own nor can fire after the cache stopped. A wake is only a
// request to re-arm: the entries themselves are read under the cache lock, so a
// dropped or stale wake cannot resurrect an entry that was already cleared.
func (c *detectionCache) loop() {
	defer close(c.done)
	var expiry *time.Timer
	var expiryC <-chan time.Time
	stopExpiry := func() {
		if expiry != nil {
			expiry.Stop()
			expiry, expiryC = nil, nil
		}
	}
	defer stopExpiry()
	armExpiry := func() {
		delay, ok := c.progressExpiryDelay()
		stopExpiry()
		if !ok {
			return
		}
		expiry = time.NewTimer(delay)
		expiryC = expiry.C
	}
	// The save timer is the trailing edge of a coalesced write. It is armed
	// only when dirty memory is younger than the minimum spacing; a later
	// signal re-arms it to the same deadline, so bursts never shift the write
	// further out.
	var save *time.Timer
	var saveC <-chan time.Time
	stopSave := func() {
		if save != nil {
			save.Stop()
			save, saveC = nil, nil
		}
	}
	defer stopSave()
	armSave := func(now time.Time) {
		delay, pending := c.nextSaveDelay(now)
		stopSave()
		if !pending {
			return
		}
		save = time.NewTimer(delay)
		saveC = save.C
	}
	armExpiry()
	armSave(c.now())
	for {
		select {
		case <-c.stop:
			c.invalidateStale()
			return
		case <-saveC:
			save, saveC = nil, nil
			c.serviceSave(c.now())
			armSave(c.now())
		case <-expiryC:
			expiry, expiryC = nil, nil
			c.purgeGuardProgress()
			armExpiry()
		case command := <-c.commands:
			staleErr := c.invalidateStale()
			switch command.kind {
			case cacheCommandSave:
				c.serviceSave(c.now())
			case cacheCommandFlush:
				// Close's final flush bypasses the ordinary interval and is
				// immediate: dirty data must reach disk before the owner stops.
				// A removal the owner could not finish is an error too: an
				// unloaded cache has nothing to write, but must not report a
				// clean shutdown while a fenced file may still be reloadable.
				err := staleErr
				if err == nil {
					err = c.writeSnapshot(c.currentGeneration())
				}
				// A fence can land while the flush is writing; the write then
				// refuses to publish, and the remaining invalidation must keep
				// Close from reporting a clean shutdown.
				if err == nil && c.invalidationPending() {
					err = codeError(CodeInstallFailed)
				}
				c.markSaveAttempt(c.now())
				if command.done != nil {
					command.done <- err
				}
			case cacheCommandReset:
				err := c.clear(command.ctx)
				if command.done != nil {
					command.done <- err
				}
			case cacheCommandInvalidate:
				// The removal above already happened; report its result.
				if command.done != nil {
					command.done <- staleErr
				}
			}
			// Every command can be the last wake a dropped ordinary save gets.
			// Re-arm from current dirty state even when this command itself
			// wrote nothing, so an invalidate or a full queue cannot strand a
			// dirty batch until Close.
			armSave(c.now())
		case <-c.progressWake:
			// A prefix was stored or the store was cleared; re-arm to the new
			// earliest expiry. The entries are read under the cache lock, so a
			// coalesced wake can only re-read current state. The save timer is
			// deliberately untouched: progress is not persisted.
			armExpiry()
		}
	}
}

// serviceSave writes dirty memory only when the ordinary interval has elapsed.
// A younger dirty state is left to the caller's armSave, which schedules its
// trailing edge.
func (c *detectionCache) serviceSave(now time.Time) {
	c.mu.Lock()
	dirty := c.version != c.savedVersion
	due := dirty && (c.lastSave.IsZero() || !now.Before(c.lastSave.Add(c.saveInterval)))
	if due {
		c.lastSave = now
	}
	generation := c.generation
	c.mu.Unlock()
	if !due {
		return
	}
	_ = c.writeSnapshot(generation)
}

// nextSaveDelay reports how long until dirty memory may be written, or false
// when nothing is dirty.
func (c *detectionCache) nextSaveDelay(now time.Time) (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version == c.savedVersion {
		return 0, false
	}
	if c.lastSave.IsZero() {
		return 0, true
	}
	if due := c.lastSave.Add(c.saveInterval); now.Before(due) {
		return due.Sub(now), true
	}
	return 0, true
}

// markSaveAttempt records a write that was not an ordinary coalesced save, so
// the next ordinary save still respects the minimum spacing after it.
func (c *detectionCache) markSaveAttempt(now time.Time) {
	c.mu.Lock()
	c.lastSave = now
	c.mu.Unlock()
}

// invalidateStale removes the cache file of a fenced generation. It runs on the
// disk owner and deliberately ignores any caller context: a fence is permanent,
// so a canceled or already-failed reset must still leave no reloadable file
// behind. Its pending intent stays set while the removal is in flight, so a
// concurrent settle cannot mistake an unfinished removal for success. Until the
// removal succeeds, loadFile refuses to read the file at all.
func (c *detectionCache) invalidateStale() error {
	c.mu.Lock()
	if !c.pendingInvalidate || c.path == "" {
		c.mu.Unlock()
		return nil
	}
	generation := c.generation
	c.mu.Unlock()

	remove := c.remove
	if remove == nil {
		remove = os.Remove
	}
	if err := remove(c.path); err != nil && !os.IsNotExist(err) {
		// Keep the intent: the next command (or Close's settle) tries again, and
		// nothing may load the file in the meantime.
		return codeError(CodeInstallFailed)
	}
	_ = syncDirectory(filepath.Dir(c.path))
	c.mu.Lock()
	// A fence that landed while the removal was in flight owns a new intent;
	// only the generation that asked for this removal may settle it.
	if c.generation == generation {
		c.staleFile = false
		c.pendingInvalidate = false
	}
	c.mu.Unlock()
	return nil
}

// settle waits until the disk owner has applied every pending fence, and reports
// a removal that could not be done. It never runs the removal itself, so the
// single disk owner stays the only writer. A removal error is reported at once
// rather than retried in a loop: the intent stays pending, so a later Close
// attempt or the owner's next command tries again.
func (c *detectionCache) settle(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	c.mu.Lock()
	pending := c.pendingInvalidate
	c.mu.Unlock()
	if !pending {
		return nil
	}
	done := make(chan error, 1)
	select {
	case c.commands <- cacheCommand{kind: cacheCommandInvalidate, done: done}:
	case <-ctx.Done():
		return processError(ctx.Err())
	case <-c.done:
		// The owner has stopped; nothing can reload the file in this process,
		// and Close reports the fence as unsettled.
		return codeError(CodeInstallFailed)
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return processError(ctx.Err())
	case <-c.done:
		// The owner stopped without answering. The fence stays pending, and
		// Close reports it rather than waiting for a reply that cannot come.
		return codeError(CodeInstallFailed)
	}
}

func (c *detectionCache) currentGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// invalidationPending reports whether a fenced file may still be reloadable.
func (c *detectionCache) invalidationPending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pendingInvalidate
}

// use loads one key identity before its first lookup. Only completed reads are
// published, including an empty cache or a same-scope damage marker.
func (c *detectionCache) use(key cacheKey) {
	c.mu.Lock()
	for c.loadDone != nil {
		done := c.loadDone
		c.mu.Unlock()
		<-done
		c.mu.Lock()
	}
	if c.loaded && c.tag == key.tag {
		c.mu.Unlock()
		return
	}
	c.resetMemoryLocked()
	c.tag = key.tag
	c.damaged = false
	// Never read a file the disk owner still owes removing.
	if c.path == "" || c.staleFile {
		c.loaded = true
		c.mu.Unlock()
		return
	}
	c.loaded = false
	c.loadDone = make(chan struct{})
	c.loadInvalidated = false
	generation := c.generation
	c.mu.Unlock()

	raw, err := c.read(c.path, cacheMaxBytes+cacheFileSlack)
	var entries []cacheEntry
	var damaged bool
	if err == nil {
		entries, err = decodeCacheFile(raw, key.tag)
		if err != nil {
			fileTag, ok := cacheFileTag(raw)
			damaged = ok && fileTag == key.tag
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.loadDone)
	c.loadDone = nil
	if c.generation != generation || c.loadInvalidated {
		return
	}
	c.loaded, c.damaged = true, damaged
	for _, entry := range entries {
		entry.generation = generation
		c.putLocked(entry)
	}
	// The loaded entries are what the file held; any put that landed during
	// this read is either part of this loop (the lock is held) or waits for
	// loaded to become true, so marking the version saved here cannot lose a
	// concurrent put.
	c.savedVersion = c.version
}

func (c *detectionCache) resetMemoryLocked() {
	c.entries = make(map[[32]byte]*lruNode)
	c.lru = newLRUList()
	c.bytes = 0
	// A memory reset is a scope change, not a mutation to persist: the disk
	// owner removes or replaces the old file through its own command. Marking
	// the version saved keeps a stray wake from re-persisting cleared state.
	c.version++
	c.savedVersion = c.version
	c.progress.reset()
	c.wakeProgress()
}

// get returns the cached spans for text, or false. An entry whose spans do not
// fit the text (out of range, reversed or splitting a UTF-8 rune) is treated as
// a miss so a damaged file can never cut a text. An entry from an earlier
// generation is a miss: a reset fences it permanently.
func (c *detectionCache) get(key cacheKey, text string, generation uint64) ([]privacy.Found, bool) {
	spans, state := c.lookup(key, text, generation)
	return spans, state == cacheLookupHit
}

// cacheLookupState distinguishes a genuine miss from a same-scope record that
// exists but cannot be trusted. Stale and foreign scopes are ordinary misses:
// only corruption under the current key, identity and generation fails closed.
type cacheLookupState uint8

const (
	cacheLookupMiss cacheLookupState = iota
	cacheLookupHit
	cacheLookupStale
	cacheLookupCorrupt
)

// lookup is the one cache read used by both Find and the cache-only reuse half.
// A same-generation entry that fails the bounds/label validator is corrupt, not
// absent; a file whose own authenticated format was damaged marks every lookup
// in that scope corrupt until a new snapshot replaces it. Every call increments
// exactly one of the cumulative hit/miss counters, so Hits+Misses is the total
// number of whole-text lookups.
func (c *detectionCache) lookup(key cacheKey, text string, generation uint64) (spans []privacy.Found, state cacheLookupState) {
	c.mu.Lock()
	defer func() {
		if state == cacheLookupHit {
			c.hits++
		} else {
			c.misses++
		}
		c.mu.Unlock()
	}()
	if !c.loaded || c.tag != key.tag {
		return nil, cacheLookupMiss
	}
	if c.generation != generation {
		return nil, cacheLookupStale
	}
	if c.damaged {
		return nil, cacheLookupCorrupt
	}
	node, ok := c.entries[key.textKey(text)]
	if !ok {
		return nil, cacheLookupMiss
	}
	if node.entry.generation != generation {
		return nil, cacheLookupStale
	}
	if !spansFit(text, node.entry.spans) {
		return nil, cacheLookupCorrupt
	}
	c.lru.moveToFront(node)
	out := make([]privacy.Found, len(node.entry.spans))
	copy(out, node.entry.spans)
	return out, cacheLookupHit
}

// proofCurrent reports whether a cache-only proof still names this cache's exact
// loaded key, identity and generation. It performs no I/O.
func (c *detectionCache) proofCurrent(proof privacy.CachedProof) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loaded && c.tag == proof.KeyTag && c.generation == proof.Generation
}

// spansFit reports that every cached span is a valid range of text at a UTF-8
// rune boundary with a label this helper may return.
func spansFit(text string, spans []privacy.Found) bool {
	for _, span := range spans {
		if span.Start < 0 || span.End <= span.Start || span.End > len(text) {
			return false
		}
		if !utf8.RuneStart(text[span.Start]) || (span.End < len(text) && !utf8.RuneStart(text[span.End])) {
			return false
		}
		if !helperLabels[span.Label] {
			return false
		}
	}
	return true
}

// put records one text's spans under generation gen. A never-served generation
// (one fenced by a reset while this batch ran) is discarded, so a late writeback
// can never republish a cleared result.
func (c *detectionCache) put(key cacheKey, text string, spans []privacy.Found, gen uint64) {
	if !spansFit(text, spans) {
		return
	}
	entry := cacheEntry{key: key.textKey(text), spans: make([]privacy.Found, len(spans))}
	copy(entry.spans, spans)
	entry.cost = cacheEntryCost(entry.spans)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded || c.tag != key.tag || c.generation != gen {
		return
	}
	entry.generation = gen
	c.putLocked(entry)
	// A complete detection result supersedes any unfinished prefix of the same
	// text; a later retry must never re-read a prefix beside the whole result.
	if c.progress != nil {
		c.progress.forget(entry.key)
	}
}

func (c *detectionCache) putLocked(entry cacheEntry) {
	if entry.cost > cacheMaxBytes {
		return
	}
	if node, ok := c.entries[entry.key]; ok {
		c.bytes -= node.entry.cost
		node.entry = entry
		c.bytes += node.entry.cost
		c.lru.moveToFront(node)
	} else {
		node := &lruNode{entry: entry}
		c.entries[entry.key] = node
		c.lru.pushFront(node)
		c.bytes += entry.cost
	}
	for len(c.entries) > cacheMaxEntries || c.bytes > cacheMaxBytes {
		if c.lru.tail == nil {
			return
		}
		victim := c.lru.tail
		c.lru.remove(victim)
		delete(c.entries, victim.entry.key)
		c.bytes -= victim.entry.cost
		c.evictions++
	}
	// Any mutation that changes what should be on disk advances the version.
	// The disk owner's trailing-edge timer writes at most once per interval;
	// a burst of puts between two writes still produces exactly one snapshot.
	c.version++
}

// signalSave wakes the disk owner once. The owner writes only when the ordinary
// interval has elapsed; a burst costs at most one write per interval and never
// a goroutine. The trailing-edge timer is armed by the owner from the dirty
// version, so no further signal is needed for a later write.
func (c *detectionCache) signalSave() {
	select {
	case c.commands <- cacheCommand{kind: cacheCommandSave}:
	default:
	}
}

// fence advances the cache generation first and returns it. Nothing recorded
// before this call is served again, and the file that may still hold those
// entries is invalidated before it could ever be read back — a canceled or
// failed reset does not withdraw either effect.
func (c *detectionCache) fence() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	// The fence is permanent, so the entries it fences leave memory now and the
	// generation they belonged to can never be published: the encoder writes
	// only entries of the generation it snapshots.
	c.resetMemoryLocked()
	c.loaded = false
	c.damaged = false
	c.staleFile = c.path != ""
	c.pendingInvalidate = c.path != ""
	// The disk owner removes the fenced file before its next command, so the
	// caller does not need a usable key or a live context for the fence half.
	c.signal()
	return c.generation
}

// signal asks the disk owner to look at its pending work without blocking and
// without a goroutine.
func (c *detectionCache) signal() {
	select {
	case c.commands <- cacheCommand{kind: cacheCommandInvalidate}:
	default:
	}
}

// generation reads the current generation.
func (c *detectionCache) generationNow() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// reset waits for the disk owner to clear the memory and the file in order. The
// call obeys ctx: a canceled reset keeps the fence and returns the fixed
// cancellation code, and the disk owner still finishes the clear.
func (c *detectionCache) reset(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	done := make(chan error, 1)
	select {
	case c.commands <- cacheCommand{kind: cacheCommandReset, ctx: ctx, done: done}:
	case <-ctx.Done():
		return processError(ctx.Err())
	case <-c.done:
		return codeError(CodeCanceled)
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return processError(ctx.Err())
	case <-c.done:
		// The fence is already permanent; a stopped owner cannot clear the
		// file, so the caller must not be told the reset completed.
		return codeError(CodeCanceled)
	}
}

// flush persists the current state for Close and returns once the disk owner has
// finished, bounded by ctx.
func (c *detectionCache) flush(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	done := make(chan error, 1)
	select {
	case c.commands <- cacheCommand{kind: cacheCommandFlush, done: done}:
	case <-ctx.Done():
		return processError(ctx.Err())
	case <-c.done:
		return codeError(CodeInstallFailed)
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return processError(ctx.Err())
	case <-c.done:
		// The owner stopped before writing the final snapshot. Reporting a
		// fixed failure (never nil success) keeps Close's caller honest about
		// a flush that did not happen.
		return codeError(CodeInstallFailed)
	}
}

// stopAndWait ends the disk owner and joins it. It is called once, by Close,
// after any final flush.
func (c *detectionCache) stopAndWait() {
	c.stopOnce.Do(func() { close(c.stop) })
	<-c.done
}

func (c *detectionCache) clear(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return processError(err)
		}
	}
	c.mu.Lock()
	c.resetMemoryLocked()
	c.loaded = false
	c.damaged = false
	c.loadInvalidated = true
	c.staleFile = c.path != ""
	c.pendingInvalidate = c.staleFile
	generation := c.generation
	c.mu.Unlock()

	if c.path != "" {
		if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
			return codeError(CodeInstallFailed)
		}
		if err := syncDirectory(filepath.Dir(c.path)); err != nil {
			return codeError(CodeInstallFailed)
		}
		// Only a clear of the still-current generation settles the fence. A
		// fence that happened while this clear ran keeps its own intent.
		c.mu.Lock()
		if c.generation == generation {
			c.staleFile = false
			c.pendingInvalidate = false
		}
		c.mu.Unlock()
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return processError(err)
		}
	}
	return nil
}

// writeSnapshot writes the entries of generation gen to a private staging file
// and renames it over the cache file only while that generation is still
// current. A version captured before encoding lets it mark exactly that state
// saved: a put that landed during the encode leaves the cache dirty so the
// owner's next write publishes it.
func (c *detectionCache) writeSnapshot(gen uint64) error {
	if c.path == "" {
		// A memory-only cache has no disk state to be behind; treating it as
		// saved prevents the trailing-edge timer from re-checking it forever.
		c.mu.Lock()
		c.savedVersion = c.version
		c.mu.Unlock()
		return nil
	}
	c.mu.Lock()
	if c.generation != gen || !c.loaded {
		c.mu.Unlock()
		return nil
	}
	version := c.version
	data := c.encodeLocked()
	c.mu.Unlock()

	f, err := platform.CreatePrivateTemp(filepath.Dir(c.path), cacheTempPattern)
	if err != nil {
		return codeError(CodeInstallFailed)
	}
	temp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(temp)
		}
	}()
	write := c.write
	if write == nil {
		write = func(f *os.File, data []byte) (int, error) { return f.Write(data) }
	}
	if _, err := write(f, data); err != nil {
		return codeError(CodeInstallFailed)
	}
	if err := f.Sync(); err != nil {
		return codeError(CodeInstallFailed)
	}
	if err := f.Close(); err != nil {
		return codeError(CodeInstallFailed)
	}
	// The fence decides publication: a reset that happened while the bytes were
	// being written wins, and the staged file never becomes visible.
	c.mu.Lock()
	stale := c.generation != gen
	c.mu.Unlock()
	if stale {
		return nil
	}
	if err := os.Rename(temp, c.path); err != nil {
		return codeError(CodeInstallFailed)
	}
	cleanup = false
	// The file now holds exactly this generation's entries, so any earlier
	// fenced copy is gone: a previous stale file is no longer reloadable.
	c.mu.Lock()
	if c.generation == gen {
		c.staleFile = false
		c.pendingInvalidate = false
		c.damaged = false
	}
	c.mu.Unlock()
	if err := syncDirectory(filepath.Dir(c.path)); err != nil {
		// The bytes are published, but the directory entry is not durable yet.
		// Leave the version dirty so an ordinary save can retry after the
		// interval instead of treating an unsynced file as saved.
		return codeError(CodeInstallFailed)
	}
	c.mu.Lock()
	if c.generation == gen && c.version == version {
		c.savedVersion = version
	}
	c.mu.Unlock()
	return nil
}

func (c *detectionCache) encodeLocked() []byte {
	// Only the current generation is ever written: a snapshot must never carry
	// entries a fence has retired, or a later process could reload them.
	current := make([]*lruNode, 0, len(c.entries))
	for node := c.lru.tail; node != nil; node = node.prev {
		if node.entry.generation == c.generation {
			current = append(current, node)
		}
	}
	size := 0
	for _, node := range current {
		size += int(node.entry.cost)
	}
	out := make([]byte, 0, 8+32+4+size+cacheFileSlack)
	out = append(out, cacheMagic...)
	out = append(out, c.tag[:]...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(current)))
	// Oldest first, so a later load restores the same recency order.
	for _, node := range current {
		out = append(out, node.entry.key[:]...)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(node.entry.spans)))
		for _, span := range node.entry.spans {
			out = binary.LittleEndian.AppendUint32(out, uint32(span.Start))
			out = binary.LittleEndian.AppendUint32(out, uint32(span.End))
			out = append(out, byte(len(span.Label)))
			out = append(out, span.Label...)
		}
	}
	return out
}

// cacheFileTag reads the file identity only when the fixed magic is intact. It
// does not validate any entry; a matching tag is what authenticates a damaged
// payload to the current key/model scope instead of an unrelated file.
func cacheFileTag(data []byte) ([32]byte, bool) {
	var tag [32]byte
	if len(data) < 8+32 || string(data[:8]) != cacheMagic {
		return tag, false
	}
	copy(tag[:], data[8:40])
	return tag, true
}

// decodeCacheFile reads one cache file. Any inconsistency (wrong magic, another
// key identity, a truncated entry, an impossible span or an unknown label) makes
// the whole file a miss: a damaged file is never read as an empty result.
func decodeCacheFile(data []byte, tag [32]byte) ([]cacheEntry, error) {
	const header = 8 + 32 + 4
	if len(data) < header || string(data[:8]) != cacheMagic {
		return nil, fmt.Errorf("privacy cache header")
	}
	if string(data[8:40]) != string(tag[:]) {
		return nil, fmt.Errorf("privacy cache identity")
	}
	count := binary.LittleEndian.Uint32(data[40:44])
	if count > cacheMaxEntries {
		return nil, fmt.Errorf("privacy cache count")
	}
	reader := cacheReader{data: data, at: header}
	out := make([]cacheEntry, 0, count)
	for index := uint32(0); index < count; index++ {
		var entry cacheEntry
		copy(entry.key[:], reader.take(32))
		if reader.err != nil {
			return nil, reader.err
		}
		spans := reader.u16()
		if reader.err != nil {
			return nil, reader.err
		}
		entry.spans = make([]privacy.Found, 0, spans)
		for span := uint16(0); span < spans; span++ {
			start := reader.u32()
			end := reader.u32()
			length := reader.u8()
			label := reader.take(int(length))
			if reader.err != nil {
				return nil, reader.err
			}
			if start >= end || int(length) == 0 || int(length) > maxLabelBytes ||
				!helperLabels[string(label)] {
				return nil, fmt.Errorf("privacy cache span")
			}
			entry.spans = append(entry.spans, privacy.Found{Start: int(start), End: int(end), Label: string(label)})
		}
		entry.cost = cacheEntryCost(entry.spans)
		out = append(out, entry)
	}
	if reader.at != len(data) {
		return nil, fmt.Errorf("privacy cache trailing bytes")
	}
	return out, nil
}

type cacheReader struct {
	data []byte
	at   int
	err  error
}

func (r *cacheReader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || r.at+n > len(r.data) {
		r.err = fmt.Errorf("privacy cache truncated")
		return nil
	}
	out := r.data[r.at : r.at+n]
	r.at += n
	return out
}

func (r *cacheReader) u8() uint8 {
	raw := r.take(1)
	if raw == nil {
		return 0
	}
	return raw[0]
}

func (r *cacheReader) u16() uint16 {
	raw := r.take(2)
	if raw == nil {
		return 0
	}
	return binary.LittleEndian.Uint16(raw)
}

// Guard progress store methods. These are memory-only and share the cache's key
// and generation scope: an entry is only served under the same loaded key and
// generation as the whole-text cache, and resetMemoryLocked clears them.

// wakeProgress tells the disk owner to re-arm its expiry timer. It is safe from
// under the cache lock and never blocks. A full wake buffer already means the
// owner has not run since the previous put, and it re-reads current entries
// when it does, so dropping a second wake cannot lose an expiry.
func (c *detectionCache) wakeProgress() {
	if c.progressWake != nil {
		select {
		case c.progressWake <- struct{}{}:
		default:
		}
	}
}

// purgeGuardProgress drops the prefixes that expired at rest. The caller is the
// single owner goroutine, so no lock ordering question arises beyond the cache
// lock the store's whole contract already assumes.
func (c *detectionCache) purgeGuardProgress() {
	if c == nil || c.progress == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.progress.purgeExpired(c.progress.now())
}

// progressExpiryDelay is how long until the next retained prefix expires, or
// false when the store is empty. An expiry already due is purged here so arming
// a zero timer cannot busy-loop; the next put or reset re-signals the owner.
func (c *detectionCache) progressExpiryDelay() (time.Duration, bool) {
	if c == nil || c.progress == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next, ok := c.progress.nextExpiry()
	if !ok {
		return 0, false
	}
	// The purge and delay must agree on which entries are still live.
	now := c.progress.now()
	if !next.After(now) {
		c.progress.purgeExpired(now)
		if next, ok = c.progress.nextExpiry(); !ok {
			return 0, false
		}
	}
	return next.Sub(now), true
}

// getGuardProgress returns one retained unfinished prefix, or false. The result
// is a copy and is safe to mutate.
func (c *detectionCache) getGuardProgress(key cacheKey, text string, generation uint64) (guardProgress, bool) {
	if c == nil || c.progress == nil || text == "" {
		return guardProgress{}, false
	}
	textKey := key.textKey(text)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded || c.tag != key.tag || c.generation != generation {
		return guardProgress{}, false
	}
	return c.progress.lookup(textKey)
}

// guardProgressReady reports whether this scope has any retained prefix. Queue
// scheduling calls it once when a request has a long text, so the common empty
// store costs a single lock instead of one per text.
func (c *detectionCache) guardProgressReady(key cacheKey, generation uint64) bool {
	if c == nil || c.progress == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded || c.tag != key.tag || c.generation != generation {
		return false
	}
	return len(c.progress.entries) != 0
}

// peekGuardProgressRead returns only the retained read offset, for scheduling.
// It neither copies the prefix into a caller's state nor refreshes its recency,
// because a queued job that has not taken ownership must not outlive the entry.
func (c *detectionCache) peekGuardProgressRead(key cacheKey, text string, generation uint64) int {
	if c == nil || c.progress == nil || text == "" {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded || c.tag != key.tag || c.generation != generation || len(c.progress.entries) == 0 {
		return 0
	}
	return c.progress.peek(key.textKey(text))
}

// putGuardProgress records one retained unfinished prefix. A prefix whose read
// covers the whole text or none of it is not retained: the whole-text cache or a
// fresh start already covers that case. A text whose whole result is already
// cached in this generation keeps no prefix either, so completion always wins by
// text key rather than by the index that happened to be partial.
func (c *detectionCache) putGuardProgress(key cacheKey, text string, generation uint64, progress guardProgress) {
	if c == nil || c.progress == nil || text == "" {
		return
	}
	if progress.read <= 0 || progress.read >= len(text) {
		return
	}
	textKey := key.textKey(text)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded || c.tag != key.tag || c.generation != generation {
		return
	}
	if node, ok := c.entries[textKey]; ok && node.entry.generation == generation {
		c.progress.forget(textKey)
		return
	}
	c.progress.put(textKey, progress)
	c.wakeProgress()
}

// forgetGuardProgress drops one text's retained prefix.
func (c *detectionCache) forgetGuardProgress(key cacheKey, text string, generation uint64) {
	if c == nil || c.progress == nil || text == "" {
		return
	}
	textKey := key.textKey(text)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded || c.tag != key.tag || c.generation != generation {
		return
	}
	c.progress.forget(textKey)
}

func (r *cacheReader) u32() uint32 {
	raw := r.take(4)
	if raw == nil {
		return 0
	}
	return binary.LittleEndian.Uint32(raw)
}
