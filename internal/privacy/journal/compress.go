package journal

import (
	"bytes"
	"compress/flate"
	"io"
)

// Completed detail bodies are stored compressed, so a finished record retains
// roughly a quarter of its masked body while the payload view still serves the
// exact original bytes. The ticket's copy stays uncompressed; packing happens
// only after the response path has finished, off the journal state lock.
func compressBody(body []byte) []byte {
	packed := bytes.NewBuffer(make([]byte, 0, len(body)/2))
	writer, err := flate.NewWriter(packed, flate.BestSpeed)
	if err != nil {
		return nil
	}
	if _, err := writer.Write(body); err != nil {
		return nil
	}
	if err := writer.Close(); err != nil {
		return nil
	}
	// Copy into an exactly sized slice: the buffer's spare capacity is not part
	// of the stored stream, so the completed charge is the real compressed size
	// and the large working buffer can be collected.
	out := make([]byte, len(packed.Bytes()))
	copy(out, packed.Bytes())
	return out
}

// decompressBody reverses compressBody and refuses any stream whose output
// exceeds limit, so a corrupted or maliciously large stored body cannot expand
// past the original per-record bound. A failure returns ok=false.
func decompressBody(data []byte, limit int64) ([]byte, bool) {
	if len(data) == 0 || limit <= 0 {
		return nil, false
	}
	reader := flate.NewReader(bytes.NewReader(data))
	defer func() { _ = reader.Close() }()
	initial := limit
	if initial > 1<<20 {
		initial = 1 << 20
	}
	body := bytes.NewBuffer(make([]byte, 0, int(initial)))
	n, err := io.Copy(body, io.LimitReader(reader, limit+1))
	if err != nil || n > limit {
		return nil, false
	}
	return body.Bytes(), true
}
