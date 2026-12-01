package guard

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

// The logits goldens pin the exact float32 bits the CPU network returns for
// fixed inputs, with the assembly kernels switched off so the result does not
// depend on which kernel set init picked. The Go compiler may fuse float32
// operations differently on arm64 and amd64, so each architecture has its own
// value (captured before the scratch-buffer change). The synthetic cases need
// no assets; the pinned case also needs the opt-in publisher bytes. The encode
// fixture is small enough to give the same bits on both tested architectures.
// TestKernelsMatchGo covers the assembly kernels themselves.

// splitmix64 is a small deterministic generator for test inputs. It is not
// math/rand: its sequence is part of the fixture.
type splitmix64 struct{ state uint64 }

func (s *splitmix64) next() uint64 {
	s.state += 0x9e3779b97f4a7c15
	z := s.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (s *splitmix64) unit() float32 {
	return float32(s.next()>>40) / float32(1<<24)
}

func disableFastKernels(t *testing.T) {
	t.Helper()
	dot, scores, mix, expSub, gelu := dot4fast, scoresFast, mixFast, expSubFast, geluFast
	dot4fast, scoresFast, mixFast, expSubFast, geluFast = nil, nil, nil, nil, nil
	t.Cleanup(func() {
		dot4fast, scoresFast, mixFast, expSubFast, geluFast = dot, scores, mix, expSub, gelu
	})
}

// logitsDigest hashes the bits of out, explicitly little-endian so the golden
// does not depend on the host's byte order.
func logitsDigest(out []float32) string {
	h := sha256.New()
	var b [4]byte
	for _, v := range out {
		binary.LittleEndian.PutUint32(b[:], math.Float32bits(v))
		h.Write(b[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// syntheticTestNet builds a deterministic 12-layer network with the model's
// fixed shapes. Its weights are synthetic: this exercises the same code as the
// pinned model without requiring its bytes.
func syntheticTestNet(seed uint64) *net {
	r := &splitmix64{state: seed}
	f := func() float32 { return float32(int64(r.next()%2001)-1000) / 1000 }
	positive := func() float32 { return float32(r.next()%900+100) / 500 } // [0.2, 2)
	qm := func(k, n int) qmat {
		m := qmat{k: k, n: n, w: make([]int8, k*n), scale: make([]float32, n), zp: make([]int32, n), sum: make([]int32, n)}
		for c := 0; c < n; c++ {
			m.scale[c] = float32(r.next()%900+100) / 1e6
			m.zp[c] = int32(int8(uint8(r.next())))
			for row := 0; row < k; row++ {
				v := int8(int(r.next()&0xff) - 128)
				m.w[c*k+row] = v
				m.sum[c] += int32(v)
			}
		}
		return m
	}
	floats := func(n int, scale float32) []float32 {
		out := make([]float32, n)
		for i := range out {
			out[i] = f() * scale
		}
		return out
	}
	nt := &net{labels: len(labels), clsBias: floats(len(labels), 1)}
	for i := range nt.layers {
		l := &nt.layers[i]
		l.qkv = qm(hidden, 3*hidden)
		l.qkvBias = floats(3*hidden, 1)
		l.attnOut = qm(hidden, hidden)
		l.attnBias = floats(hidden, 1)
		l.ln1w = floats(hidden, 0.1)
		l.ln1b = floats(hidden, 1)
		for j := range l.ln1w {
			l.ln1w[j] += 1
		}
		l.up = qm(hidden, inter)
		l.upBias = floats(inter, 1)
		l.smooth = floats(inter, 1)
		for j := range l.smooth {
			l.smooth[j] = positive()
		}
		l.down = qm(inter, hidden)
		l.downBias = floats(hidden, 1)
		l.ln2w = floats(hidden, 0.1)
		l.ln2b = floats(hidden, 1)
		for j := range l.ln2w {
			l.ln2w[j] += 1
		}
	}
	nt.cls = qm(hidden, len(labels))
	// Embeddings for the full logits path: word is the publisher's quantized
	// layout, the rest are the small position/type and layer-norm tensors.
	nt.word = make([]uint8, vocabSize*hidden)
	for i := range nt.word {
		nt.word[i] = uint8(r.next())
	}
	nt.wordScale = make([]float32, hidden)
	nt.wordZP = make([]int32, hidden)
	for i := range nt.wordScale {
		nt.wordScale[i] = float32(r.next()%900+100) / 1e6
		nt.wordZP[i] = int32(int8(uint8(r.next())))
	}
	nt.pos = floats(maxPos*hidden, 1)
	nt.typ = floats(2*hidden, 1)
	nt.posIDs = make([]int64, maxPos)
	for i := range nt.posIDs {
		nt.posIDs[i] = int64(i)
	}
	nt.embLNw = floats(hidden, 0.1)
	nt.embLNb = floats(hidden, 1)
	for i := range nt.embLNw {
		nt.embLNw[i] += 1
	}
	return nt
}

// The encoder's exact output bits are part of the fixture, and reading on one
// or several goroutines must not change them.
func TestSyntheticEncodeGolden(t *testing.T) {
	disableFastKernels(t)
	nt := syntheticTestNet(1)
	const n = 9
	r := &splitmix64{state: 2}
	x := make([]float32, n*hidden)
	for i := range x {
		x[i] = r.unit()*2 - 1
	}
	one := nt.encode(x, n, 1)
	three := nt.encode(x, n, 3)
	if len(one) != n*len(labels) || len(three) != len(one) {
		t.Fatalf("logits shape: %d and %d, want %d", len(one), len(three), n*len(labels))
	}
	for i := range one {
		if math.Float32bits(one[i]) != math.Float32bits(three[i]) {
			t.Fatalf("procs changed logits[%d]: %v vs %v", i, one[i], three[i])
		}
	}
	got := logitsDigest(one)
	if got != syntheticEncodeGolden {
		t.Fatalf("synthetic logits golden changed:\n got %s\nwant %s", got, syntheticEncodeGolden)
	}
}

// The full logits path, embeddings included, on the synthetic network. It
// pins the same bits on arm64 and amd64 without needing the publisher's bytes.
func TestSyntheticLogitsGolden(t *testing.T) {
	disableFastKernels(t)
	nt := syntheticTestNet(1)
	ids := []int{0, 7, 99, 1000, 20000, 39999, 123, 4567, 2}
	one := nt.logits(ids, 1)
	three := nt.logits(ids, 3)
	if len(one) != len(ids)*len(labels) || len(three) != len(one) {
		t.Fatalf("logits shape: %d and %d, want %d", len(one), len(three), len(ids)*len(labels))
	}
	for i := range one {
		if math.Float32bits(one[i]) != math.Float32bits(three[i]) {
			t.Fatalf("procs changed logits[%d]: %v vs %v", i, one[i], three[i])
		}
	}
	got := logitsDigest(one)
	want, ok := syntheticLogitsGoldens[runtime.GOARCH]
	if !ok {
		t.Skipf("no synthetic logits golden for %s", runtime.GOARCH)
	}
	if got != want {
		t.Fatalf("synthetic logits golden changed:\n got %s\nwant %s", got, want)
	}
}

// The pinned model's exact logits bits for testdata/tokens.json and
// deterministic synthetic texts. Skipped without the opt-in model bytes or on
// an architecture without a recorded golden.
func TestPinnedModelLogitsGolden(t *testing.T) {
	want, ok := pinnedModelLogitsGoldens[runtime.GOARCH]
	if !ok {
		t.Skipf("no pinned model logits golden for %s", runtime.GOARCH)
	}
	m := loadAssetModel(t)
	disableFastKernels(t)
	raw, err := os.ReadFile(filepath.Join("testdata", "tokens.json"))
	if err != nil {
		t.Fatalf("case=guard-token-cases-read-failed: %v", err)
	}
	var cases []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("case=guard-token-cases-parse-failed: %v", err)
	}
	texts := make([]string, 0, 8)
	// A handful of the tokenizer's cases, including one long text, keep this
	// golden meaningful without spending a whole test run on every case.
	n := min(6, len(cases))
	for _, c := range cases[:n] {
		texts = append(texts, c.Text)
	}
	// Deterministic random texts over an alphabet with ASCII, CJK and
	// punctuation, so several kinds of tokens and byte spans are covered.
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789 @.-_\n联系人电话邮箱：，。"
	for _, size := range []int{80, 320} {
		r := &splitmix64{state: uint64(size)}
		var b []byte
		for len(b) < size {
			b = append(b, alphabet[r.next()%uint64(len(alphabet))])
		}
		texts = append(texts, string(b))
	}
	h := sha256.New()
	for _, text := range texts {
		toks := m.tok.encode(text)
		if len(toks) > window {
			toks = toks[:window]
		}
		ids := make([]int, 0, len(toks)+2)
		ids = append(ids, 0)
		for _, tok := range toks {
			ids = append(ids, tok.id)
		}
		ids = append(ids, 2)
		out := m.net.logits(ids, 1)
		for _, v := range out {
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], math.Float32bits(v))
			h.Write(b[:])
		}
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		t.Fatalf("pinned model logits golden changed:\n got %s\nwant %s", got, want)
	}
}

// The loaded network is safe for concurrent reads. Each concurrently read
// window must return exactly the logits of the same ids read alone.
func TestConcurrentLogitsGolden(t *testing.T) {
	m := loadAssetModel(t)
	disableFastKernels(t)
	text := "联系人：张三，电话 13800138000，邮箱 zhangsan@example.com。"
	toks := m.tok.encode(text)
	ids := make([]int, 0, len(toks)+2)
	ids = append(ids, 0)
	for _, tok := range toks {
		ids = append(ids, tok.id)
	}
	ids = append(ids, 2)
	want := logitsDigest(m.net.logits(ids, 1))
	const workers = 8
	got := make(chan string, workers)
	for range workers {
		go func() { got <- logitsDigest(m.net.logits(ids, Cores())) }()
	}
	for range workers {
		if d := <-got; d != want {
			t.Fatalf("concurrent logits differ: %s, want %s", d, want)
		}
	}
}

// The public Find path is safe under concurrent calls: each caller sees the
// same spans, including their scores, as a single call.
func TestConcurrentFind(t *testing.T) {
	m := loadAssetModel(t)
	disableFastKernels(t)
	text := "联系人：张三，电话 13800138000，邮箱 zhangsan@example.com。"
	want := m.Find(text)
	const workers = 8
	got := make(chan []Span, workers)
	for range workers {
		go func() { got <- m.Find(text) }()
	}
	for range workers {
		if have := <-got; !reflect.DeepEqual(have, want) {
			t.Fatalf("concurrent Find = %v, want %v", have, want)
		}
	}
}

// Captured from the code before the scratch-buffer change, with fast kernels
// disabled. Where an architecture differs, both values were captured on it.
const syntheticEncodeGolden = "d769300f161b6e4967a414d52269a9468d7e9c9bafe05ae4c345c4f2dab39b7c"

var (
	syntheticLogitsGoldens = map[string]string{
		"arm64": "5443d8429b22cc933065adaea5a983b8f4e9f981e73271ff9b9d998e3150d051",
		"amd64": "0dda213b2d68c3bc20a7d4b00da8b4358da6cfd69b9b93cc2217eb3435673883",
	}
	pinnedModelLogitsGoldens = map[string]string{
		"arm64": "2b60089884ffa06181f2140fc294dfa2ead2114929fe4e98b52b3c6981c32cd6",
		"amd64": "6463bd8850549c32bb6f676d174747e8c8d317336a2d8351aef8a9432bd221b5",
	}
)
