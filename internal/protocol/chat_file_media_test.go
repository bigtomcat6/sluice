package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
)

func normalizeChatMediaForTest(t *testing.T, body []byte, limit int64) ([]byte, bool, error) {
	t.Helper()
	top, err := decodeObject(body, "request")
	if err != nil {
		t.Fatal(err)
	}
	media, err := inspectChatMedia(top)
	if err != nil {
		t.Fatal(err)
	}
	out, err := NormalizeSelectedChatMediaWithin(body, top, media, limit)
	return out, !bytes.Equal(out, body), err
}

func TestNormalizeChatFileMedia(t *testing.T) {
	const pdf = "JVBERi0xLjQK"
	t.Run("bare_pdf_gains_data_url_and_default_filename", func(t *testing.T) {
		body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"file","file":{"file_data":"` + pdf + `"}}],"custom":{"keep":true}}]}`)
		out, changed, err := normalizeChatMediaForTest(t, body, int64(len(body)+256))
		if err != nil || !changed {
			t.Fatalf("normalize: changed=%v err=%v", changed, err)
		}
		var wire struct {
			Messages []struct {
				Content []struct {
					Type string `json:"type"`
					File struct {
						FileData string `json:"file_data"`
						Filename string `json:"filename"`
					} `json:"file"`
				} `json:"content"`
				Custom map[string]bool `json:"custom"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatal(err)
		}
		if got := wire.Messages[0].Content[1].File; got.FileData != "data:application/pdf;base64,"+pdf || got.Filename != "document.pdf" {
			t.Fatalf("canonical file = %+v", got)
		}
		if !wire.Messages[0].Custom["keep"] {
			t.Fatalf("unknown message sibling was dropped: %s", out)
		}
	})

	t.Run("data_url_without_filename_gains_only_filename", func(t *testing.T) {
		body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,` + pdf + `"}}]}]}`)
		out, changed, err := normalizeChatMediaForTest(t, body, 0)
		if err != nil || !changed {
			t.Fatalf("normalize: changed=%v err=%v", changed, err)
		}
		if !bytes.Contains(out, []byte(`"file_data":"data:application/pdf;base64,`+pdf+`"`)) ||
			!bytes.Contains(out, []byte(`"filename":"document.pdf"`)) {
			t.Fatalf("normalized body = %s", out)
		}
	})

	t.Run("canonical_pdf_and_unaffected_images_are_unchanged", func(t *testing.T) {
		for _, body := range [][]byte{
			[]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,` + pdf + `","filename":"report.pdf"}}]}]}`),
			[]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.test/picture"}}]}]}`),
		} {
			out, changed, err := normalizeChatMediaForTest(t, body, 0)
			if err != nil || changed || !bytes.Equal(out, body) {
				t.Fatalf("unchanged body rewritten: changed=%v err=%v %s", changed, err, out)
			}
		}
	})

	t.Run("text_only_does_not_allocate", func(t *testing.T) {
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}],"metadata":{"file_data":"text only"}}`)
		top, err := decodeObject(body, "request")
		if err != nil {
			t.Fatal(err)
		}
		media, err := inspectChatMedia(top)
		if err != nil {
			t.Fatal(err)
		}
		allocs := testing.AllocsPerRun(100, func() {
			out, err := NormalizeSelectedChatMediaWithin(body, top, media, 0)
			if err != nil || !bytes.Equal(out, body) {
				t.Fatalf("text body changed: err=%v", err)
			}
		})
		if allocs != 0 {
			t.Fatalf("text-only normalization allocated %v times", allocs)
		}
	})
}
