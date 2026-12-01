package journal

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"

	"sluice/internal/privacy"
)

// Detail accounting. Every stored byte is charged, including the entry
// metadata and the per-fragment overhead, so the completed budget is never
// under-stated by the capture copy or by bookkeeping.
const (
	detailEntryOverhead = 112
	detailSnipOverhead  = 48
	// detailHitOverhead is the per-row metadata a ticket owns while the request
	// is still open (ID, kind, source, action, placeholder and length), charged
	// so an open ticket cannot hide hit metadata from the in-flight budget.
	detailHitOverhead = 32
	maxSnipsPerRecord = 64
	snipContextBytes  = 64
)

// detailEntry is one record's bounded sensitive memory. It holds no Prepared,
// lease, restorer or TokenStore pointer: only owned copies made while the
// request was still prepared.
//
// While open or queued, body is the raw masked payload. The packer takes that
// slice out of the entry and installs only the budgeted compressed stream.
// A non-nil pendingDone marks an unpublished FIFO slot, not a readable detail.
type detailEntry struct {
	recordID      string
	body          []byte
	pendingDone   chan struct{}
	pendingCharge int64
	snips         []Snip
	capture       privacy.Capture
	packed        bool
	broken        bool
	hasCapture    bool
	dispatched    bool
	bytes         int64
}

// detailStore is a FIFO budget across records. Snip slots, body slots and the
// aggregate completed-byte budget are enforced before publication; the oldest
// entry is evicted whole so a record never loses only part of its mapping.
// Pending work reserves slots in the same FIFO, but is not published. Its raw
// bytes, snips and capture are charged to the in-flight budget until conversion.
//
// order is the FIFO index of live entries only: a drop, eviction or reuse
// unlinks that record immediately and clears the vacated slot, so the index and
// its backing array never hold a reference to a discarded payload. It is
// therefore bounded by the live entry capacity rather than by how many records
// were ever finished.
type detailStore struct {
	entries map[string]*detailEntry
	order   []orderRef
	snips   int
	bodies  int
	bytes   int64

	maxSnips  int
	maxBodies int
	maxBytes  int64
	// maxBody is the original-body bound one stored record may decompress to.
	// The payload path refuses a stream that expands past it, so a corrupted
	// compressed body can never allocate beyond the approved per-request size.
	maxBody int64
	// onPendingRelease reports the raw in-flight charge of a pending entry that
	// was removed before its compressor could transfer it. Callers invoke it
	// only while the journal state lock is held, so the journal can release the
	// reservation in the same critical section that removed the payload.
	onPendingRelease func(int64)
}

// orderRef is one FIFO position: the record ID and the exact entry inserted
// there. Pointer identity distinguishes a re-inserted request ID from the older
// position of the same ID; the position is unlinked before a new one is added.
type orderRef struct {
	id    string
	entry *detailEntry
}

func newDetailStore(opts *options) *detailStore {
	maxBody := opts.maxBodyBytes
	if maxBody <= 0 {
		maxBody = productionBodyBytes
	}
	return &detailStore{
		entries:   make(map[string]*detailEntry),
		maxSnips:  opts.snips,
		maxBodies: opts.bodies,
		maxBytes:  opts.detailBytes,
		maxBody:   maxBody,
	}
}

func (s *detailStore) entryFor(recordID string) *detailEntry {
	if s == nil {
		return nil
	}
	return s.entries[recordID]
}

// put stores one record's detail under the store's own budget.
func (s *detailStore) put(entry *detailEntry) bool {
	return s.putWithin(entry, s.maxBytes)
}

// putWithin stores one record's detail while respecting the completed store's
// own compressed-byte allowance. The in-flight budget is a separate bound, so
// nothing here subtracts another ticket's reservation: a full completed store
// cannot deny a live request its transient copy, and a busy request period
// cannot evict a finished record.
func (s *detailStore) putWithin(entry *detailEntry, limit int64) bool {
	if s == nil || entry == nil || entry.recordID == "" {
		return false
	}
	if limit < 0 {
		limit = 0
	}
	maxBytes := s.maxBytes
	if limit < maxBytes {
		maxBytes = limit
	}
	entry.bytes = detailSize(entry)
	if entry.bytes > maxBytes {
		entry.body = nil
		entry.packed = false
		entry.snips = nil
		entry.capture = privacy.Capture{}
		entry.hasCapture = false
		entry.bytes = detailEntryOverhead
		if entry.bytes > maxBytes {
			return false
		}
	}
	for s.len()+1 > s.maxEntries() ||
		s.snips+len(entry.snips) > s.maxSnips ||
		s.bodies+bodySlots(entry) > s.maxBodies ||
		s.bytes+entry.bytes > maxBytes {
		if !s.evictOldest() {
			break
		}
	}
	if s.snips+len(entry.snips) > s.maxSnips ||
		s.bodies+bodySlots(entry) > s.maxBodies ||
		s.bytes+entry.bytes > maxBytes {
		// A single record can still exceed a slot budget. Keep what fits
		// without sharing a mapping with another record.
		if s.bodies+bodySlots(entry) > s.maxBodies {
			entry.body = nil
			entry.packed = false
		}
		if s.snips+len(entry.snips) > s.maxSnips {
			entry.snips = nil
		}
		entry.bytes = detailSize(entry)
		if s.bytes+entry.bytes > maxBytes {
			entry.capture = privacy.Capture{}
			entry.hasCapture = false
			entry.bytes = detailSize(entry)
		}
		if s.bytes+entry.bytes > maxBytes {
			return false
		}
	}
	if old := s.entries[entry.recordID]; old != nil {
		s.remove(old)
	}
	s.entries[entry.recordID] = entry
	s.appendOrder(entry)
	s.snips += len(entry.snips)
	s.bodies += bodySlots(entry)
	s.bytes += entry.bytes
	return true
}

// putPending reserves the finished record's place in the detail FIFO without
// publishing any payload. The ticket hands its raw charge to the pending job.
func (s *detailStore) putPending(entry *detailEntry, charge int64) bool {
	if s == nil || entry == nil || entry.recordID == "" || len(entry.body) == 0 {
		return false
	}
	for s.len()+1 > s.maxEntries() ||
		s.snips+len(entry.snips) > s.maxSnips ||
		s.bodies+bodySlots(entry) > s.maxBodies {
		if !s.evictOldest() {
			break
		}
	}
	if s.snips+len(entry.snips) > s.maxSnips {
		entry.snips = nil
	}
	if s.len()+1 > s.maxEntries() ||
		s.bodies+bodySlots(entry) > s.maxBodies {
		return false
	}
	if old := s.entries[entry.recordID]; old != nil {
		s.remove(old)
	}
	entry.pendingDone = make(chan struct{})
	entry.pendingCharge = charge
	entry.bytes = 0
	s.entries[entry.recordID] = entry
	s.appendOrder(entry)
	s.snips += len(entry.snips)
	s.bodies += bodySlots(entry)
	return true
}

// oldestPending returns the oldest entry awaiting publication by the packer.
// It scans the bounded FIFO index, so the packer never keeps a separate,
// possibly unbounded job queue.
func (s *detailStore) oldestPending() *detailEntry {
	if s == nil {
		return nil
	}
	for _, ref := range s.order {
		if ref.entry.pendingDone != nil {
			return ref.entry
		}
	}
	return nil
}

// completePending publishes a compressed candidate only after making room for
// it. Identity fences eviction, reused IDs, Clear and Close without resurrection.
func (s *detailStore) completePending(entry *detailEntry, packed []byte) {
	if s.entries[entry.recordID] != entry {
		return
	}
	size := detailSize(entry) + int64(len(packed)) // the worker took entry.body
	if size > s.maxBytes {
		// Match a synchronous insertion that cannot fit even in an empty store.
		packed = nil
		s.snips -= len(entry.snips)
		entry.snips = nil
		entry.capture = privacy.Capture{}
		entry.hasCapture = false
		size = detailEntryOverhead
		if size > s.maxBytes {
			s.remove(entry)
			return
		}
	}
	for s.bytes+size > s.maxBytes {
		if !s.evictOldest() || s.entries[entry.recordID] != entry {
			return
		}
	}
	s.bytes += size
	entry.bytes = size
	entry.body = packed
	entry.packed = len(packed) > 0
	if !entry.packed {
		s.bodies--
	}
	s.resolvePending(entry)
}

// resolvePending wakes waiters after publication or removal. It refunds only
// the reservation still owned by the entry, never the worker's active slice.
func (s *detailStore) resolvePending(entry *detailEntry) {
	if entry.pendingDone == nil {
		return
	}
	if s.onPendingRelease != nil {
		s.onPendingRelease(entry.pendingCharge)
	}
	entry.pendingCharge = 0
	close(entry.pendingDone)
	entry.pendingDone = nil
}

// appendOrder records one live record's FIFO position.
func (s *detailStore) appendOrder(entry *detailEntry) {
	s.order = append(s.order, orderRef{id: entry.recordID, entry: entry})
}

// removeOrder removes the exact entry's FIFO position immediately and clears the
// vacated slot, so neither the slice nor its backing array keeps a discarded
// payload reachable.
func (s *detailStore) removeOrder(entry *detailEntry) {
	for i := 0; i < len(s.order); i++ {
		if s.order[i].entry != entry {
			continue
		}
		copy(s.order[i:], s.order[i+1:])
		s.order[len(s.order)-1] = orderRef{}
		s.order = s.order[:len(s.order)-1]
		return
	}
}

// maxEntries bounds the number of records that may hold a detail entry. Body
// and snip slot budgets already bound totality; this is the small remainder
// for a record that stored only a capture.
func (s *detailStore) maxEntries() int { return s.maxSnips + s.maxBodies }

func (s *detailStore) len() int { return len(s.entries) }

func bodySlots(entry *detailEntry) int {
	if entry == nil || (len(entry.body) == 0 && entry.pendingDone == nil) {
		return 0
	}
	return 1
}

func (s *detailStore) evictOldest() bool {
	for len(s.order) > 0 {
		ref := s.order[0]
		// Pop from the front without reslicing, so the backing array's first
		// slot is cleared and can never pin the evicted payload.
		copy(s.order, s.order[1:])
		s.order[len(s.order)-1] = orderRef{}
		s.order = s.order[:len(s.order)-1]
		if ref.entry == nil || s.entries[ref.id] != ref.entry {
			continue
		}
		s.remove(ref.entry)
		return true
	}
	return false
}

// remove forgets one live stored entry and releases its payload at once. A
// superseded entry (a reused request ID) is not the live one, so only its own
// copies are dropped: the live entry of the same ID keeps its budget and FIFO
// position.
func (s *detailStore) remove(entry *detailEntry) {
	if entry == nil {
		return
	}
	if s.entries[entry.recordID] != entry {
		s.resolvePending(entry)
		entry.release()
		return
	}
	delete(s.entries, entry.recordID)
	s.removeOrder(entry)
	s.snips -= len(entry.snips)
	s.bodies -= bodySlots(entry)
	s.bytes -= entry.bytes
	if s.snips < 0 {
		s.snips = 0
	}
	if s.bodies < 0 {
		s.bodies = 0
	}
	if s.bytes < 0 {
		s.bytes = 0
	}
	s.resolvePending(entry)
	entry.release()
}

// drop forgets one record's detail. A clear or a rejected generation uses it.
func (s *detailStore) drop(recordID string) {
	if s == nil {
		return
	}
	if entry := s.entries[recordID]; entry != nil {
		s.remove(entry)
	}
}

// reset forgets every detail entry without touching durable summaries. Each
// payload is released before the maps are replaced, so a reset never waits for a
// later garbage collection pass to unreference a body, fragment or original.
func (s *detailStore) reset() {
	if s == nil {
		return
	}
	for _, entry := range s.entries {
		s.resolvePending(entry)
		entry.release()
	}
	s.entries = make(map[string]*detailEntry)
	s.order = nil
	s.snips = 0
	s.bodies = 0
	s.bytes = 0
}

// packBody replaces an owned body with compressed storage for callers that
// build a completed entry directly (the live Finish path hands the raw body to
// the single packer instead, which also runs outside every journal lock).
func (e *detailEntry) packBody() {
	if e == nil || e.packed || len(e.body) == 0 {
		return
	}
	packed := compressBody(e.body)
	if len(packed) == 0 {
		// A compressor failure is treated as an unavailable body: the accounting
		// must never keep an uncompressed copy outside the completed budget.
		e.body = nil
		e.packed = false
		e.bytes = detailSize(e)
		return
	}
	e.body = packed
	e.packed = true
	e.bytes = detailSize(e)
}

// release dereferences the payload copies an entry owns. The store calls it at
// every removal point, so a finished record's sensitive detail is unreachable
// immediately rather than whenever the whole entry is next collected.
func (e *detailEntry) release() {
	if e == nil {
		return
	}
	e.body = nil
	e.packed = false
	e.broken = false
	e.snips = nil
	e.capture = privacy.Capture{}
	e.hasCapture = false
	e.bytes = 0
}

func (e *detailEntry) String() string {
	if e == nil {
		return "journal.detailEntry<nil>"
	}
	return "journal.detailEntry{body_len:" + itoa(len(e.body)) + " snips:" + itoa(len(e.snips)) +
		" capture:" + boolString(e.hasCapture) + " bytes:" + itoa(int(e.bytes)) + "}"
}

func (e *detailEntry) GoString() string { return e.String() }

func detailSize(entry *detailEntry) int64 {
	if entry == nil {
		return 0
	}
	size := int64(detailEntryOverhead)
	if entry.packed {
		// A completed body is charged by the compressed storage it actually
		// keeps, not by the original length it was derived from.
		size += int64(len(entry.body))
	} else {
		// An open ticket owns the uncompressed copy; spare capacity is still
		// owned, so the transient charge must not understate it.
		size += int64(cap(entry.body))
	}
	size += int64(cap(entry.snips)) * detailSnipOverhead
	for _, snip := range entry.snips {
		size += int64(len(snip.HitID) + len(snip.Text))
	}
	if entry.hasCapture {
		size += captureCharge(entry.capture)
	}
	return size
}

func captureCharge(capture privacy.Capture) int64 {
	if capture.Len() == 0 {
		return 0
	}
	// Include the small-map minimum group/header allocation, then ample slot,
	// table and load-factor headroom per two-string binding. SizeBytes alone
	// accounts only for text, not the independent clone's map allocation.
	return int64(capture.SizeBytes()) + 512 + int64(capture.Len())*128
}

// payloadFrom builds the request-scoped detail of one finished request. It takes
// ownership of the ticket's already-bounded body and capture instead of copying
// them again. Only the masked fragments are derived here.
func payloadFrom(recordID string, body []byte, hits []privacy.Hit, capture privacy.Capture, dispatched bool, opts *options) *detailEntry {
	entry := &detailEntry{recordID: recordID, dispatched: dispatched}
	// A request with nothing replaced has no detail worth keeping: the design
	// says a no-hit request needs no per-request entry, so its body is not
	// copied into the observation budget at all.
	if dispatched && len(hits) > 0 {
		if len(body) > 0 && int64(len(body)) <= opts.maxBodyBytes {
			entry.body = body
			entry.snips = snipsFrom(body, hits)
		}
	}
	if dispatched && capture.SizeBytes() > 0 {
		entry.capture = capture
		entry.hasCapture = true
	}
	// A finished entry's body is stored compressed. This helper has no caller in
	// the live request path (the ticket writes its own entry); packing here keeps
	// any future or test caller on the same completed representation.
	entry.packBody()
	entry.bytes = detailSize(entry)
	return entry
}

// snipsFrom derives bounded masked context fragments around the placeholders
// actually present in the final body. Each fragment names the record-local hit
// it belongs to; the string is the already-masked outgoing text, bounded and
// cut on a rune boundary so it never splits UTF-8.
func snipsFrom(body []byte, hits []privacy.Hit) []Snip {
	return snipsWithin(body, hits, -1)
}

// snipsFromBounded derives the same fragments but keeps their retained size,
// including the ledger overhead, inside allowance. It is the ticket path, so a
// fragment set is never copied outside the aggregate detail budget.
func snipsFromBounded(body []byte, hits []privacy.Hit, allowance int64) []Snip {
	if allowance <= 0 {
		return nil
	}
	return snipsWithin(body, hits, allowance)
}

func snipsWithin(body []byte, hits []privacy.Hit, allowance int64) []Snip {
	if len(body) == 0 || len(hits) == 0 {
		return nil
	}
	slots := len(hits)
	if slots > maxSnipsPerRecord {
		slots = maxSnipsPerRecord
	}
	if allowance >= 0 {
		if int64(slots)*detailSnipOverhead > allowance {
			slots = int(allowance / detailSnipOverhead)
		}
		allowance -= int64(slots) * detailSnipOverhead
	}
	if slots == 0 {
		return nil
	}
	snips := make([]Snip, 0, slots)
	seen := make(map[string]struct{}, len(hits))
	for _, hit := range hits {
		if len(snips) >= slots {
			break
		}
		if hit.Placeholder == "" || hit.ID == "" {
			continue
		}
		if _, ok := seen[hit.ID]; ok {
			continue
		}
		at := bytes.Index(body, []byte(hit.Placeholder))
		if at < 0 {
			continue
		}
		seen[hit.ID] = struct{}{}
		start := at - snipContextBytes
		if start < 0 {
			start = 0
		}
		end := at + len(hit.Placeholder) + snipContextBytes
		if end > len(body) {
			end = len(body)
		}
		start, end = runeBounds(body, start, end)
		if end-start > maxSnipBytes {
			end = start + maxSnipBytes
			for end > start && !utf8.Valid(body[start:end]) {
				end--
			}
		}
		cost := int64(len(hit.ID) + end - start)
		if allowance >= 0 {
			if cost > allowance {
				break
			}
			allowance -= cost
		}
		snips = append(snips, Snip{HitID: hit.ID, Text: string(body[start:end])})
	}
	return snips
}

// runeBounds moves a byte window inward to rune boundaries without crossing
// the placeholder span it was built around.
func runeBounds(body []byte, start, end int) (int, int) {
	for start > 0 && start < len(body) && !utf8.RuneStart(body[start]) {
		start++
	}
	for end > start && end < len(body) && !utf8.RuneStart(body[end]) {
		end--
	}
	return start, end
}

// payloadView is an immutable view of one stored payload, captured under the
// store lock. entry is kept only for identity-checked invalidation later.
type payloadView struct {
	entry   *detailEntry
	body    []byte
	snips   []Snip
	packed  bool
	maxBody int64
}

// payloadSource captures the immutable parts needed to assemble one payload.
// The caller holds the store lock only for this read; the referenced body bytes
// are never mutated in place (packing replaces the slice, release drops the
// field), so a pushed-out entry cannot corrupt an in-progress expansion.
func (s *detailStore) payloadSource(recordID string) (payloadView, bool) {
	entry := s.entryFor(recordID)
	if entry == nil || !entry.dispatched || entry.broken || entry.pendingDone != nil {
		return payloadView{}, false
	}
	if len(entry.body) == 0 && len(entry.snips) == 0 {
		return payloadView{}, false
	}
	src := payloadView{entry: entry, body: entry.body, packed: entry.packed, maxBody: s.maxBody}
	if len(entry.snips) > 0 {
		src.snips = make([]Snip, len(entry.snips))
		copy(src.snips, entry.snips)
	}
	return src, true
}

// markBroken records that one stored body failed to expand. It is identity
// checked so a newer entry that reused the request ID is never affected; every
// other record keeps its payload. The compressed bytes stay charged until the
// entry is naturally evicted, so the store ledger remains truthful.
func (s *detailStore) markBroken(recordID string, entry *detailEntry) {
	if s == nil || entry == nil {
		return
	}
	if s.entries[recordID] != entry {
		return
	}
	entry.broken = true
}

// assemblePayload expands a completed body (when it was stored compressed) and
// builds the served payload outside the store lock. A failed expansion, or one
// that would exceed the original per-record bound, makes this record's payload
// unavailable exactly like an evicted detail; no other record is affected.
func assemblePayload(src payloadView) (Payload, bool) {
	body := src.body
	if src.packed {
		expanded, ok := decompressBody(body, src.maxBody)
		if !ok {
			return Payload{}, false
		}
		body = expanded
	}
	if len(body) == 0 && len(src.snips) == 0 {
		return Payload{}, false
	}
	out := Payload{Body: string(body), Snips: src.snips}
	return out, true
}

// payload returns the record's exact masked body and fragments. It is the
// store-level helper used by tests; the journal splits the read and the
// decompression so the state lock is never held during expansion.
func (s *detailStore) payload(recordID string) (Payload, bool) {
	src, ok := s.payloadSource(recordID)
	if !ok {
		return Payload{}, false
	}
	return assemblePayload(src)
}

// reveal resolves only a hit ID owned by this record. An arbitrary placeholder,
// another record's hit and an evicted entry are all absent.
func (s *detailStore) reveal(recordID, hitID string) (string, bool) {
	entry := s.entryFor(recordID)
	if entry == nil || !entry.hasCapture || entry.pendingDone != nil || hitID == "" {
		return "", false
	}
	return entry.capture.Reveal(hitID)
}

// available advertises a retained payload, including one still being packed.
func (s *detailStore) available(recordID string) bool {
	entry := s.entryFor(recordID)
	if entry == nil || !entry.dispatched || entry.broken {
		return false
	}
	return entry.pendingDone != nil || len(entry.body) > 0 || len(entry.snips) > 0
}

// detailSnapshot is the fixed diagnostic view used by tests: only counts and
// byte totals, never a body, fragment or original.
func (s *detailStore) String() string {
	if s == nil {
		return "journal.detailStore<nil>"
	}
	return "journal.detailStore{entries:" + itoa(len(s.entries)) + " snips:" + itoa(s.snips) +
		" bodies:" + itoa(s.bodies) + " bytes:" + itoa(int(s.bytes)) + "}"
}

func (s *detailStore) GoString() string { return s.String() }

func (s *detailStore) snapshot() (records, snips, bodies int, bytes int64) {
	if s == nil {
		return 0, 0, 0, 0
	}
	return len(s.entries), s.snips, s.bodies, s.bytes
}

// marshalBounded reports the encoded size of one record without keeping the
// bytes. It is the fixed diagnostic helper used by tests and by the page budget
// accounting.
func marshalBounded(record Record) int {
	raw, err := json.Marshal(record)
	if err != nil {
		return maxPageBytes + 1
	}
	return len(raw)
}
