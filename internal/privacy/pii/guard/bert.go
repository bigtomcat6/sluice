package guard

import (
	"context"
	"fmt"
	"math"
	"slices"
)

// Ported from magpie commit ef997d186c679d33bad487a29aceae96fc874c31,
// internal/pii/guard/bert.go (MIT; see THIRD_PARTY_NOTICES.md).
//
// The network: a 12-layer BERT (Multilingual-MiniLM, 384 wide, 12
// heads) with a token classifier, as the publisher quantized it to int8
// for ONNX Runtime. Its weights are int8 (per column, with a scale and a
// zero point), and each matmul's input is quantized as it comes, to uint8
// over its own range (DynamicQuantizeLinear). This does what ONNX Runtime
// does with the same weights: the integer sums exactly, the rest in
// float32, so what it labels is what the publisher's int8 model labels.

const (
	hidden = 384
	heads  = 12
	inter  = 1536
	layers = 12
	maxPos = 512
)

// qmat is a quantized weight [k, n], kept by column (w[c*k : c*k+k]) so
// that each output is one contiguous dot product.
type qmat struct {
	k, n  int
	w     []int8
	scale []float32
	zp    []int32
	sum   []int32 // each column's sum of w
}

type layer struct {
	qkv        qmat
	qkvBias    []float32
	attnOut    qmat
	attnBias   []float32
	ln1w, ln1b []float32
	up         qmat
	upBias     []float32
	smooth     []float32
	down       qmat
	downBias   []float32
	ln2w, ln2b []float32
}

type net struct {
	// the word embeddings as the model has them, [vocabSize, hidden]
	// uint8 with a scale and zero point per column (15 MB, where
	// dequantized they would be 61), and the position and type ones
	// dequantized
	word           []uint8
	wordScale      []float32
	wordZP         []int32
	pos, typ       []float32
	posIDs         []int64
	embLNw, embLNb []float32
	layers         [layers]layer
	cls            qmat
	clsBias        []float32
	labels         int
}

func loadNetBytes(onnx, external []byte) (*net, error) {
	ts, err := readONNXBytes(onnx, external)
	if err != nil {
		return nil, err
	}
	var missing error
	get := func(name string, dtype int, dims ...int64) *tensor {
		t := ts[name]
		if missing != nil {
			return t
		}
		if t == nil {
			missing = fmt.Errorf("the model has no %s", name)
			return nil
		}
		if t.dtype != dtype || len(t.dims) != len(dims) {
			missing = fmt.Errorf("%s is %d %v", name, t.dtype, t.dims)
			return nil
		}
		for i, d := range dims {
			if d >= 0 && t.dims[i] != d {
				missing = fmt.Errorf("%s is %v", name, t.dims)
				return nil
			}
		}
		return t
	}
	fl := func(name string, n int64) []float32 {
		t := get(name, tFloat, n)
		if t == nil {
			return nil
		}
		return t.floats()
	}
	embQ := func(name string, rows int64) ([]uint8, []float32, []int32) {
		q := get(name+".weight_quantized", tUint8, rows, hidden)
		s := get(name+".weight_scale", tFloat, hidden)
		z := get(name+".weight_zero_point", tUint8, hidden)
		if missing != nil {
			return nil, nil, nil
		}
		zp := make([]int32, hidden)
		for c := range zp {
			zp[c] = int32(z.raw[c])
		}
		// a copy: raw is a slice of the whole data file, which is let go
		return slices.Clone(q.raw), s.floats(), zp
	}
	emb := func(name string, rows int64) []float32 {
		q, sc, zp := embQ(name, rows)
		if q == nil {
			return nil
		}
		out := make([]float32, len(q))
		for i, b := range q {
			c := i % hidden
			out[i] = float32(int32(b)-zp[c]) * sc[c]
		}
		return out
	}
	mat := func(prefix string, k, n int64) qmat {
		q := get(prefix+"_quantized", tInt8, k, n)
		if missing != nil {
			return qmat{}
		}
		n = q.dims[1]
		s := get(prefix+"_scale", tFloat, n)
		z := get(prefix+"_zero_point", tInt8, n)
		if missing != nil {
			return qmat{}
		}
		m := qmat{k: int(k), n: int(n), w: make([]int8, k*n), scale: s.floats(), zp: make([]int32, n), sum: make([]int32, n)}
		for c := 0; c < m.n; c++ {
			m.zp[c] = int32(int8(z.raw[c]))
			for r := 0; r < m.k; r++ {
				v := int8(q.raw[r*m.n+c])
				m.w[c*m.k+r] = v
				m.sum[c] += int32(v)
			}
		}
		return m
	}
	nt := &net{}
	nt.word, nt.wordScale, nt.wordZP = embQ("inner.bert.embeddings.word_embeddings", vocabSize)
	nt.pos = emb("inner.bert.embeddings.position_embeddings", maxPos)
	nt.typ = emb("inner.bert.embeddings.token_type_embeddings", 2)
	if t := get("onnx::Slice_206", tInt64, 1, maxPos); t != nil {
		nt.posIDs = t.int64s()
	}
	nt.embLNw = fl("inner.bert.embeddings.LayerNorm.weight", hidden)
	nt.embLNb = fl("inner.bert.embeddings.LayerNorm.bias", hidden)
	for i := range nt.layers {
		l := &nt.layers[i]
		p := fmt.Sprintf("inner.bert.encoder.layer.%d.", i)
		m := 1299 + 16*i // the exporter's names for the layer's three matmuls
		l.qkv = mat(fmt.Sprintf("Attention_%d_qkv_weight", i), hidden, 3*hidden)
		l.qkvBias = fl(fmt.Sprintf("Attention_%d_qkv_bias", i), 3*hidden)
		l.attnOut = mat(fmt.Sprintf("onnx::MatMul_%d", m), hidden, hidden)
		l.attnBias = fl(p+"attention.output.dense.bias", hidden)
		l.ln1w = fl(p+"attention.output.LayerNorm.weight", hidden)
		l.ln1b = fl(p+"attention.output.LayerNorm.bias", hidden)
		l.up = mat(fmt.Sprintf("onnx::MatMul_%d", m+1), hidden, inter)
		l.upBias = fl(p+"intermediate.dense.bias", inter)
		l.smooth = fl(fmt.Sprintf("r15_smooth_inv_s_%d", i), inter)
		l.down = mat(fmt.Sprintf("onnx::MatMul_%d", m+2), inter, hidden)
		l.downBias = fl(p+"output.dense.bias", hidden)
		l.ln2w = fl(p+"output.LayerNorm.weight", hidden)
		l.ln2b = fl(p+"output.LayerNorm.bias", hidden)
	}
	nt.cls = mat("onnx::MatMul_1478", hidden, -1)
	if missing == nil {
		nt.labels = nt.cls.n
		nt.clsBias = fl("inner.classifier.bias", int64(nt.labels))
	}
	if missing != nil {
		return nil, missing
	}
	return nt, nil
}

// quant is DynamicQuantizeLinear: x as uint8 over its range (0 always in
// it), with its scale and zero point, as ONNX Runtime computes them. q is
// written in full; a reused q keeps the allocation off the hot path.
func quant(x []float32, dst []uint8) (q []uint8, scale float32, zp int32) {
	lo, hi := rangeOf(x)
	scale = float32(1)
	if hi != lo {
		scale = (hi - lo) / 255
	}
	z := min(float32(255), max(float32(0), 0-lo/scale))
	zp = int32(math.RoundToEven(float64(z)))
	q = dst[:len(x)]
	for i, v := range x {
		r := int32(math.RoundToEven(float64(v/scale))) + zp
		q[i] = uint8(min(255, max(0, r)))
	}
	return q, scale, zp
}

// matmul is x [rows, m.k] quantized, times m: float32(Σ (x-xz)(w-wz)) *
// (xs*ws), as MatMulInteger, Cast and Mul do it, in out [rows, m.n], over
// t workers. The
// kernels take int8 on both sides, so x's uint8 q goes as q-128, and
// Σ q·w = Σ (q-128)·w + 128·Σ w.
func (m *qmat) matmul(x []float32, rows, t int, sc *scratch, out []float32) []float32 {
	q, xs, xz := quant(x, fit(sc.quant, len(x)))
	sc.quant = q
	s := fit(sc.s, len(q))
	sc.s = s
	xsum := fit(sc.xsum, rows)
	sc.xsum = xsum
	for r := 0; r < rows; r++ {
		var sum int32
		for i, v := range q[r*m.k : r*m.k+m.k] {
			sum += int32(v)
			s[r*m.k+i] = int8(int32(v) - 128)
		}
		xsum[r] = sum
	}
	out = fit(out, rows*m.n)
	groups := (m.n + 3) / 4
	workers := max(1, t)
	if len(sc.accs) < workers {
		sc.accs = append(sc.accs, make([]accBuf, workers-len(sc.accs))...)
	}
	sc.mm, sc.mmS, sc.mmRows, sc.mmOut = m, s, rows, out
	sc.mmXSum, sc.mmXS, sc.mmXZ = xsum, xs, xz
	sc.parallel(parallelMatmul, t, groups)
	return out
}

// matmulPart is matmul's share of its parallel loop. It reads the task sc's
// caller set just before parallel; each worker accumulates into its own array
// so the workers do not share writes.
func (sc *scratch) matmulPart(worker, g0, g1 int) {
	m, s, rows, out := sc.mm, sc.mmS, sc.mmRows, sc.mmOut
	xsum, xs, xz := sc.mmXSum, sc.mmXS, sc.mmXZ
	acc := &sc.accs[worker].v
	clear(acc[:])
	for g := g0; g < g1; g++ {
		c0 := 4 * g
		nc := min(4, m.n-c0)
		for r := 0; r < rows; r++ {
			a := s[r*m.k : r*m.k+m.k]
			if nc == 4 {
				dot4(a, m.w[c0*m.k:(c0+4)*m.k], acc)
			} else {
				for j := 0; j < nc; j++ {
					acc[j] = dot(a, m.w[(c0+j)*m.k:(c0+j+1)*m.k])
				}
			}
			for j := 0; j < nc; j++ {
				c := c0 + j
				wz := m.zp[c]
				v := acc[j] + 128*m.sum[c] - wz*xsum[r] - xz*m.sum[c] + int32(m.k)*xz*wz
				out[r*m.n+c] = float32(v) * (xs * m.scale[c])
			}
		}
	}
}

// layerNorm sets each row of x to its layer norm (epsilon 1e-12).
func layerNorm(x []float32, rows int, w, b []float32) {
	for r := 0; r < rows; r++ {
		row := x[r*hidden : r*hidden+hidden]
		var mean float32
		for _, v := range row {
			mean += v
		}
		mean /= hidden
		var vr float32
		for _, v := range row {
			d := v - mean
			vr += d * d
		}
		vr /= hidden
		inv := float32(1 / math.Sqrt(float64(vr)+1e-12))
		for i, v := range row {
			row[i] = (v-mean)*inv*w[i] + b[i]
		}
	}
}

// logits are the classifier's scores for each of ids, a sequence of up to
// maxPos tokens with its <s> and </s>: [len(ids), labels], read over procs
// workers. A direct call follows the current core mode; a scheduled window
// passes its admission snapshot through ctx.
func (nt *net) logits(ids []int, procs int) []float32 {
	return nt.logitsMode(context.Background(), ids, procs)
}

func (nt *net) logitsMode(ctx context.Context, ids []int, procs int) []float32 {
	sc := getScratch()
	defer putScratch(sc)
	sc.mode = windowMode(ctx)
	return nt.encodeScratch(sc, nt.embed(ids, sc), len(ids), procs)
}

// embed is the layer-normed embeddings of ids, [len(ids), hidden], in sc.x0.
func (nt *net) embed(ids []int, sc *scratch) []float32 {
	n := len(ids)
	x := fit(sc.x0, n*hidden)
	sc.x0 = x
	for t, id := range ids {
		row := x[t*hidden : t*hidden+hidden]
		w := nt.word[id*hidden : id*hidden+hidden]
		p := nt.pos[int(nt.posIDs[t])*hidden:]
		for i := range row {
			row[i] = (float32(int32(w[i])-nt.wordZP[i])*nt.wordScale[i] + nt.typ[i]) + p[i]
		}
	}
	layerNorm(x, n, nt.embLNw, nt.embLNb)
	return x
}

// encode is the classifier's scores for embeddings x of n tokens, over
// procs workers.
func (nt *net) encode(x []float32, n, procs int) []float32 {
	sc := getScratch()
	defer putScratch(sc)
	return nt.encodeScratch(sc, x, n, procs)
}

// encodeScratch is encode through sc's working memory. Its returned logits are
// a fresh slice: they outlive sc, which is reused for the next window.
func (nt *net) encodeScratch(sc *scratch, x []float32, n, procs int) []float32 {
	x = nt.hidden(sc, x, n, procs)
	out := nt.cls.matmul(x, n, procs, sc, nil)
	for t := 0; t < n; t++ {
		row := out[t*nt.labels : t*nt.labels+nt.labels]
		for i := range row {
			row[i] = nt.clsBias[i] + row[i]
		}
	}
	return out
}

// hidden is the encoder's last hidden state for embeddings x of n tokens,
// [n, hidden], over procs workers.
func (nt *net) hidden(sc *scratch, x []float32, n, procs int) []float32 {
	x0 := fit(sc.x0, n*hidden)
	x1 := fit(sc.x1, n*hidden)
	sc.x0, sc.x1 = x0, x1
	if n > 0 && &x[0] != &x0[0] {
		copy(x0, x)
	}
	x = x0
	sc.qkv = fit(sc.qkv, n*3*hidden)
	sc.ctx = fit(sc.ctx, n*hidden)
	sc.up = fit(sc.up, n*inter)
	for i := range nt.layers {
		l := &nt.layers[i]
		qkv := l.qkv.matmul(x, n, procs, sc, sc.qkv)
		for t := 0; t < n; t++ {
			row := qkv[t*3*hidden : t*3*hidden+3*hidden]
			for i, b := range l.qkvBias {
				row[i] += b
			}
		}
		ctx := attention(qkv, n, procs, sc)
		a := l.attnOut.matmul(ctx, n, procs, sc, x1)
		skipNorm(a, x, n, l.attnBias, l.ln1w, l.ln1b)
		h := l.up.matmul(a, n, procs, sc, sc.up)
		for t := 0; t < n; t++ {
			row := h[t*inter : t*inter+inter]
			geluRow(row, l.upBias, l.smooth)
		}
		o := l.down.matmul(h, n, procs, sc, x)
		skipNorm(o, a, n, l.downBias, l.ln2w, l.ln2b)
		x = o
	}
	return x
}

// skipNorm is SkipLayerNormalization: out = norm(out + skip + bias).
func skipNorm(out, skip []float32, rows int, bias, w, b []float32) {
	for r := 0; r < rows; r++ {
		o := out[r*hidden : r*hidden+hidden]
		s := skip[r*hidden : r*hidden+hidden]
		for i := range o {
			o[i] = o[i] + s[i] + bias[i]
		}
	}
	layerNorm(out, rows, w, b)
}

// attention is the self-attention of qkv [n, 3*hidden] (Q, K, V side by
// side, each head's 32 columns together), every token seeing every other.
// It runs over procs workers.
func attention(qkv []float32, n, procs int, sc *scratch) []float32 {
	const d = hidden / heads
	sc.ctx = fit(sc.ctx, n*hidden)
	ctx := sc.ctx
	// Each head's q and v laid out [n][d], and its k transposed, [d][np]
	// with np = n rounded up to 16, so the kernels read contiguous rows.
	np := (n + 15) &^ 15
	sc.q = fit(sc.q, heads*n*d)
	q := sc.q
	sc.kt = fit(sc.kt, heads*d*np)
	kt := sc.kt
	sc.v = fit(sc.v, heads*n*d)
	v := sc.v
	for t := 0; t < n; t++ {
		row := qkv[t*3*hidden : t*3*hidden+3*hidden]
		for h := 0; h < heads; h++ {
			o := (h*n + t) * d
			copy(q[o:o+d], row[h*d:h*d+d])
			copy(v[o:o+d], row[2*hidden+h*d:2*hidden+h*d+d])
			for i, x := range row[hidden+h*d : hidden+h*d+d] {
				kt[(h*d+i)*np+t] = x
			}
		}
	}
	// A reused kt is only written at the token columns above: clear the
	// padding up to np, which the kernels read as zero.
	for h := 0; h < heads; h++ {
		for i := 0; i < d; i++ {
			clear(kt[(h*d+i)*np+n : (h*d+i)*np+np])
		}
	}
	workers := max(1, procs)
	if len(sc.probs) < workers {
		sc.probs = append(sc.probs, make([][]float32, workers-len(sc.probs))...)
	}
	for i := 0; i < workers; i++ {
		sc.probs[i] = fit(sc.probs[i], np)
	}
	for len(sc.atWS) < workers {
		sc.atWS = append(sc.atWS, attnWorker{})
	}
	sc.atN, sc.atNP = n, np
	sc.parallel(parallelAttention, procs, heads*n)
	return ctx
}

// attentionPart is attention's share of its parallel loop. Each worker has its
// own softmax row and q/c vectors in sc, so the workers share no writes.
func (sc *scratch) attentionPart(worker, a, b int) {
	p := sc.probs[worker]
	w := &sc.atWS[worker]
	qs, c := &w.qs, &w.c
	n := sc.atN
	q, kt, v, ctx := sc.q, sc.kt, sc.v, sc.ctx
	d := len(qs)
	scale := float32(1 / math.Sqrt(float64(d)))
	for j := a; j < b; j++ {
		h, t := j/n, j%n
		for i, x := range q[(h*n+t)*d : (h*n+t)*d+d] {
			qs[i] = x * scale
		}
		scores(qs, kt[h*d*sc.atNP:(h+1)*d*sc.atNP], p)
		ps := p[:n]
		mx := maxOf(ps)
		expSub(ps, mx)
		var sum float32
		for _, e := range ps {
			sum += e
		}
		inv := 1 / sum
		for u := range ps {
			ps[u] *= inv
		}
		*c = [hidden / heads]float32{}
		mix(c, ps, v[h*n*d:(h+1)*n*d])
		copy(ctx[t*hidden+h*d:t*hidden+h*d+d], c[:])
	}
}
