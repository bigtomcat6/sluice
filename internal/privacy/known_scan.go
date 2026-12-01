package privacy

import (
	"context"
	"unsafe"
)

// Sparse byte edges and terminal links: no inherited output lists or owned
// pattern payload. Entry zero denotes no terminal; other entries are 1-based.
type knownState struct {
	child, sibling, fail, output, entry int32
	b                                   byte
}

type knownBuildStats struct {
	States, StateCapacity, QueueCapacity, Entries, KindSlots, PatternBytes, Work  int
	AllocatedBytes, RetainedBytes, StatePageBytes, PageDirectoryBytes, QueueBytes int64
}

// Pages never relocate: prefix sharing allocates only actual states, and a
// disjoint trie never requires an old and a new contiguous state array.
const knownStatePageShift = 12
const knownStatePageSize = 1 << knownStatePageShift

type knownStates struct {
	pages                     [][]knownState
	length, capacity, maximum int
}

func (s *knownStates) at(index int32) *knownState {
	return &s.pages[int(index)>>knownStatePageShift][int(index)&(knownStatePageSize-1)]
}

func (s *knownStates) appendContext(ctx context.Context, state knownState) (int32, error) {
	if s.length >= s.maximum {
		return 0, unavailableError()
	}
	if s.length == s.capacity {
		if err := maskingContextError(ctx); err != nil {
			return 0, err
		}
		n := min(knownStatePageSize, s.maximum-s.capacity)
		s.pages = append(s.pages, make([]knownState, n))
		s.capacity += n
		if err := maskingContextError(ctx); err != nil {
			return 0, err
		}
	}
	index := int32(s.length)
	*s.at(index) = state
	s.length++
	return index, nil
}

type knownMachine struct {
	states        knownStates
	entries       []*knownValueEntry
	kindOffsets   []int
	eligibleKinds []bool
	min           int
}

type knownWork struct {
	ctx   context.Context
	steps int
	err   error
}

func (w *knownWork) step() bool {
	w.steps++
	if w.steps&1023 == 0 {
		w.err = maskingContextError(w.ctx)
	}
	return w.err == nil
}

func (m *knownMachine) edge(w *knownWork, node int32, b byte) int32 {
	for c := m.states.at(node).child; c != 0; c = m.states.at(c).sibling {
		if !w.step() {
			return 0
		}
		if m.states.at(c).b == b {
			return c
		}
	}
	return 0
}

func (k *knownIndex) buildContext(ctx context.Context, maxText int, eligible func(string, string) bool) (*knownMachine, error) {
	if err := maskingContextError(ctx); err != nil {
		return nil, err
	}
	if k == nil || maxText < minKnown {
		return nil, nil
	}
	w := knownWork{ctx: ctx}
	total, count, kindSlots, minimum := 1, 0, 0, maxText
	admitted := func(e *knownValueEntry) bool {
		if len(e.value) > maxText {
			return false
		}
		for _, kind := range e.kinds {
			if !w.step() {
				return false
			}
			if eligible == nil || eligible(kind, e.value) {
				return true
			}
		}
		return false
	}
	// Two selection passes avoid allocating even an entry list for impossible
	// lengths. Checked arithmetic uses admitted data, not a smaller capacity.
	for _, e := range k.values {
		if !w.step() {
			return nil, w.err
		}
		if !admitted(e) {
			continue
		}
		if len(e.value) > int(^uint(0)>>1)-total {
			return nil, unavailableError()
		}
		total += len(e.value)
		count++
		if len(e.kinds) > int(^uint(0)>>1)-kindSlots {
			return nil, unavailableError()
		}
		kindSlots += len(e.kinds)
		if len(e.value) < minimum {
			minimum = len(e.value)
		}
	}
	if w.err != nil {
		return nil, w.err
	}
	if err := maskingContextError(ctx); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, maskingContextError(ctx)
	}
	// int32 indexes cover every possible state under the existing 64 MiB
	// payload budget. Also check allocation multiplication on narrow hosts.
	stateSize := int(unsafe.Sizeof(knownState{}))
	if total > int(^uint32(0)>>1) || total > int(^uint(0)>>1)/(stateSize+4) {
		return nil, unavailableError()
	}
	entrySize := int(unsafe.Sizeof((*knownValueEntry)(nil))) + int(unsafe.Sizeof(int(0)))
	if count > (int(^uint(0)>>1)-kindSlots)/entrySize {
		return nil, unavailableError()
	}
	m := &knownMachine{states: knownStates{pages: make([][]knownState, 0, (total+knownStatePageSize-1)/knownStatePageSize), maximum: total}, entries: make([]*knownValueEntry, 0, count), kindOffsets: make([]int, 0, count), eligibleKinds: make([]bool, 0, kindSlots), min: minimum}
	if _, err := m.states.appendContext(ctx, knownState{}); err != nil {
		return nil, err
	}
	for _, e := range k.values {
		if !w.step() {
			return nil, w.err
		}
		if !admitted(e) {
			continue
		}
		m.entries = append(m.entries, e)
		m.kindOffsets = append(m.kindOffsets, len(m.eligibleKinds))
		// Freeze the gate once. Rechecking a long allow-list value for every
		// terminal output could reintroduce length*output amplification.
		for _, kind := range e.kinds {
			if !w.step() {
				return nil, w.err
			}
			m.eligibleKinds = append(m.eligibleKinds, eligible == nil || eligible(kind, e.value))
		}
		node := int32(0)
		for i := 0; i < len(e.value); i++ {
			if !w.step() {
				return nil, w.err
			}
			next := m.edge(&w, node, e.value[i])
			if next == 0 {
				var err error
				next, err = m.states.appendContext(ctx, knownState{b: e.value[i], sibling: m.states.at(node).child})
				if err != nil {
					return nil, err
				}
				m.states.at(node).child = next
			}
			node = next
		}
		m.states.at(node).entry = int32(len(m.entries))
	}
	if w.err != nil {
		return nil, w.err
	}
	if err := maskingContextError(ctx); err != nil {
		return nil, err
	}
	queue := make([]int32, 0, m.states.length)
	for c := m.states.at(0).child; c != 0; c = m.states.at(c).sibling {
		queue = append(queue, c)
	}
	// For a root-to-pattern path, failure depth increases at most one per
	// edge; every failed hop decreases it. Thus all failure hops on that
	// path are O(pattern length). Summing over input patterns bounds this
	// BFS by O(S*256), even where trie paths share prefixes (S=sum lengths).
	for head := 0; head < len(queue); head++ {
		node := queue[head]
		for c := m.states.at(node).child; c != 0; c = m.states.at(c).sibling {
			if !w.step() {
				return nil, w.err
			}
			f := m.states.at(node).fail
			next := m.edge(&w, f, m.states.at(c).b)
			for f != 0 && next == 0 {
				if !w.step() {
					return nil, w.err
				}
				f = m.states.at(f).fail
				next = m.edge(&w, f, m.states.at(c).b)
			}
			m.states.at(c).fail = next
			if m.states.at(next).entry != 0 {
				m.states.at(c).output = next
			} else {
				m.states.at(c).output = m.states.at(next).output
			}
			queue = append(queue, c)
		}
	}
	if w.err != nil {
		return nil, w.err
	}
	if k.onBuild != nil {
		pages := int64(m.states.capacity) * int64(stateSize)
		directory := int64(cap(m.states.pages)) * int64(unsafe.Sizeof([]knownState{}))
		retained := pages + directory + int64(count)*int64(entrySize) + int64(kindSlots)
		queueBytes := int64(cap(queue)) * 4
		// State pages and the fixed directory allocate once. Cumulative explicit
		// arrays include the temporary BFS queue; retained scan arrays do not.
		k.onBuild(knownBuildStats{States: m.states.length, StateCapacity: m.states.capacity, QueueCapacity: cap(queue), Entries: count, KindSlots: kindSlots, PatternBytes: total - 1, Work: w.steps, AllocatedBytes: retained + queueBytes, RetainedBytes: retained, StatePageBytes: pages, PageDirectoryBytes: directory, QueueBytes: queueBytes})
	}
	if k.onScan != nil {
		k.onScan(w.steps)
	}
	return m, maskingContextError(ctx)
}

func (m *knownMachine) scanContext(ctx context.Context, text string) ([]Candidate, int, error) {
	if err := maskingContextError(ctx); err != nil {
		return nil, 0, err
	}
	if m == nil || len(text) < m.min {
		return nil, 0, nil
	}
	w := knownWork{ctx: ctx}
	node := int32(0) // Always reset between units: matches cannot cross fields.
	var out []Candidate
	for i := 0; i < len(text); i++ {
		if !w.step() {
			return nil, w.steps, w.err
		}
		next := m.edge(&w, node, text[i])
		for node != 0 && next == 0 {
			if !w.step() {
				return nil, w.steps, w.err
			}
			node = m.states.at(node).fail
			next = m.edge(&w, node, text[i])
		}
		node = next
		terminal := node
		if m.states.at(terminal).entry == 0 {
			terminal = m.states.at(terminal).output
		}
		for terminal != 0 {
			at := m.states.at(terminal).entry - 1
			entry := m.entries[at]
			for j, kind := range entry.kinds {
				if !w.step() {
					return nil, w.steps, w.err
				}
				start, end := i+1-len(entry.value), i+1
				if m.eligibleKinds[m.kindOffsets[at]+j] && standsAlone(kind, text, start, end) {
					out = append(out, Candidate{Start: start, End: end, Kind: kind, By: ByKnown})
				}
			}
			terminal = m.states.at(terminal).output
		}
	}
	if w.err != nil {
		return nil, w.steps, w.err
	}
	if err := maskingContextError(ctx); err != nil {
		return nil, w.steps, err
	}
	return out, w.steps, nil
}

func (k *knownIndex) spansContext(ctx context.Context, text string, eligible func(string, string) bool) ([]Candidate, int, error) {
	m, err := k.buildContext(ctx, len(text), eligible)
	if err != nil {
		return nil, 0, err
	}
	return m.scanContext(ctx, text)
}
