package protocol

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

var testMP4Base64 = mediaBase64("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2")

func TestMediaNativeVideo(t *testing.T) {
	t.Run("gemini inline round trip preserves bytes mime and metadata", func(t *testing.T) {
		body := []byte(`{"contents":[{"role":"user","parts":[` +
			`{"text":"clip"},` +
			`{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"1s","endOffset":"2.5s","fps":2}},` +
			`{"inlineData":{"mimeType":"audio/wav","data":"` + testWAVBase64 + `"}},` +
			`{"inlineData":{"mimeType":"audio/mp3","data":"` + testMP3Base64 + `"}}` +
			`]}]}`)
		req, lossy, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g"})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("decode: %v %v", err, lossy)
		}
		parts := req.Messages[0].Parts
		wantKinds := []PartKind{PartText, PartVideo, PartAudio, PartAudio}
		if len(parts) != len(wantKinds) {
			t.Fatalf("parts = %d, want %d", len(parts), len(wantKinds))
		}
		for i, kind := range wantKinds {
			if parts[i].Kind != kind {
				t.Fatalf("part %d kind = %s, want %s", i, parts[i].Kind, kind)
			}
		}
		video := parts[1].Video
		if video == nil || video.MediaType != videoMP4 || video.Data != testMP4Base64 ||
			video.StartOffset != "1s" || video.EndOffset != "2.5s" || video.FPS != "2" {
			t.Fatalf("video = %+v", video)
		}
		if a := parts[2].Audio; a == nil || a.MediaType != audioWAV || a.Data != testWAVBase64 || a.Format != "" {
			t.Fatalf("wav audio = %+v", a)
		}
		if a := parts[3].Audio; a == nil || a.MediaType != audioMP3 || a.Data != testMP3Base64 || a.Format != "" {
			t.Fatalf("mp3 audio = %+v", a)
		}
		summary, err := InspectRequestMedia(Gemini, body)
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		if summary.Video != 1 || summary.Audio != 2 || summary.Images != 0 || summary.Documents != 0 {
			t.Fatalf("summary = %+v", summary)
		}

		out, lossy, err := EncodeRequest(Gemini, req, RequestOptions{Model: "g"})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("encode: %v %v", err, lossy)
		}
		var wire struct {
			Contents []struct {
				Parts []struct {
					Text       string `json:"text"`
					InlineData struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
					VideoMetadata map[string]json.RawMessage `json:"videoMetadata"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatalf("wire: %v", err)
		}
		encoded := wire.Contents[0].Parts
		if len(encoded) != 4 || encoded[1].InlineData.MimeType != videoMP4 || encoded[1].InlineData.Data != testMP4Base64 {
			t.Fatalf("wire video: %s", out)
		}
		if string(encoded[1].VideoMetadata["startOffset"]) != `"1s"` ||
			string(encoded[1].VideoMetadata["endOffset"]) != `"2.5s"` ||
			string(encoded[1].VideoMetadata["fps"]) != `2` {
			t.Fatalf("wire metadata: %s", out)
		}
		if encoded[2].InlineData.MimeType != audioWAV || encoded[2].InlineData.Data != testWAVBase64 ||
			encoded[3].InlineData.MimeType != audioMP3 || encoded[3].InlineData.Data != testMP3Base64 {
			t.Fatalf("wire audio: %s", out)
		}

		converted, err := ConvertRequest(Gemini, Gemini, body, RequestOptions{Model: "g"})
		if err != nil {
			t.Fatalf("same-protocol conversion: %v", err)
		}
		if summary, err := InspectRequestMedia(Gemini, converted.Body); err != nil || summary.Video != 1 || summary.Audio != 2 {
			t.Fatalf("converted inspect: %+v %v", summary, err)
		}

		mpegBody := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/mpeg","data":"` + testMP3Base64 + `"}}]}]}`)
		mpegReq, _, err := DecodeRequest(Gemini, mpegBody, RequestOptions{Model: "g"})
		if err != nil {
			t.Fatalf("decode audio/mpeg: %v", err)
		}
		if a := mpegReq.Messages[0].Parts[0].Audio; a == nil || a.MediaType != audioMPEG || a.Data != testMP3Base64 {
			t.Fatalf("audio/mpeg source = %+v", a)
		}
		if summary, err := InspectRequestMedia(Gemini, mpegBody); err != nil || summary.Audio != 1 {
			t.Fatalf("audio/mpeg inspect: %+v %v", summary, err)
		}
		mpegOut, _, err := EncodeRequest(Gemini, mpegReq, RequestOptions{Model: "g"})
		if err != nil {
			t.Fatalf("encode audio/mpeg: %v", err)
		}
		if !strings.Contains(string(mpegOut), `"mimeType":"audio/mpeg"`) {
			t.Fatalf("audio/mpeg MIME was normalized: %s", mpegOut)
		}
	})

	t.Run("validator", func(t *testing.T) {
		valid := []VideoInput{
			{MediaType: videoMP4, Data: testMP4Base64},
			{MediaType: videoMP4, Data: testMP4Base64, StartOffset: "0s", EndOffset: "10s", FPS: "1.5"},
			{MediaType: videoMP4, Data: testMP4Base64, FPS: "24"},
		}
		for i, v := range valid {
			if err := ValidateVideoPart(Part{Kind: PartVideo, Video: &v}); err != nil {
				t.Fatalf("valid video %d rejected: %v", i, err)
			}
		}
		invalid := []struct {
			name string
			part Part
			code string
		}{
			{"wrong kind", Part{Kind: PartAudio, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64}}, CodeInvalidBody},
			{"no video", Part{Kind: PartVideo}, CodeInvalidBody},
			{"no data", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4}}, CodeInvalidBody},
			{"unsupported mime", Part{Kind: PartVideo, Video: &VideoInput{MediaType: "video/webm", Data: testMP4Base64}}, CodeUnsupported},
			{"magic mismatch", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: testWAVBase64}}, CodeInvalidBody},
			{"data url", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: "data:video/mp4;base64," + testMP4Base64}}, CodeUnsupported},
			{"bad base64", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: "AAAAGGZ0!eXBpc29t"}}, CodeInvalidBody},
			{"end before start", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64, StartOffset: "2s", EndOffset: "1s"}}, CodeInvalidBody},
			{"bad duration", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64, StartOffset: "1"}}, CodeInvalidBody},
			{"fps zero", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64, FPS: "0"}}, CodeInvalidBody},
			{"fps too high", Part{Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64, FPS: "24.0001"}}, CodeInvalidBody},
			{"audio field", Part{Kind: PartVideo, Audio: &AudioInput{Data: testWAVBase64, Format: "wav"}, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64}}, CodeUnsupported},
			{"document field", Part{Kind: PartVideo, Document: &DocumentInput{MediaType: documentPDF, Data: documentTestPDF()}, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64}}, CodeUnsupported},
			{"outer text", Part{Kind: PartVideo, Text: "x", Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64}}, CodeUnsupported},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				assertProtocolCode(t, ValidateVideoPart(tc.part), tc.code)
			})
		}
	})

	t.Run("metadata variants and ranges", func(t *testing.T) {
		valid := []struct {
			name string
			meta string
			fps  string
		}{
			{"absent", "", ""},
			{"start", `{"startOffset":"0s"}`, ""},
			{"end", `{"endOffset":"10s"}`, ""},
			{"equal", `{"startOffset":"1.5s","endOffset":"1.5s"}`, ""},
			{"fps integer", `{"fps":1}`, "1"},
			{"fps decimal", `{"fps":1.0}`, "1.0"},
			{"fps max", `{"fps":24}`, "24"},
			{"fps low", `{"fps":0.5}`, "0.5"},
			{"nanos", `{"startOffset":"0.000000001s"}`, ""},
		}
		for _, tc := range valid {
			t.Run("valid_"+tc.name, func(t *testing.T) {
				part := `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"}`
				if tc.meta != "" {
					part += `,"videoMetadata":` + tc.meta
				}
				body := geminiImageUserRequest(part + `}`)
				req, _, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g"})
				if err != nil {
					t.Fatalf("decode: %v", err)
				}
				video := req.Messages[0].Parts[0].Video
				if video == nil || video.FPS != json.Number(tc.fps) {
					t.Fatalf("video = %+v", video)
				}
				if summary, err := InspectRequestMedia(Gemini, body); err != nil || summary.Video != 1 {
					t.Fatalf("inspect: %+v %v", summary, err)
				}
			})
		}

		invalid := []struct{ name, part string }{
			{"metadata null", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":null}`},
			{"metadata array", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":[]}`},
			{"metadata string", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":"x"}`},
			{"unknown metadata", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"1s","unit":"s"}}`},
			{"null start", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":null}}`},
			{"null end", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"endOffset":null}}`},
			{"null fps", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":null}}`},
			{"number start", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":1}}`},
			{"string fps", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":"1"}}`},
			{"end before start", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"2s","endOffset":"1s"}}`},
			{"duration no suffix", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"1"}}`},
			{"duration negative", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"-1s"}}`},
			{"duration leading zero", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"01s"}}`},
			{"duration empty fraction", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"1.s"}}`},
			{"duration long fraction", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"1.1234567890s"}}`},
			{"duration exponent", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"1e2s"}}`},
			{"fps zero", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":0}}`},
			{"fps too high", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":24.0001}}`},
			{"fps negative", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":-1}}`},
			{"fps overflow", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":1e400}}`},
			{"metadata without inline", `{"text":"x","videoMetadata":{"fps":1}}`},
			{"metadata on image", `{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"},"videoMetadata":{"fps":1}}`},
			{"metadata on pdf", `{"inlineData":{"mimeType":"application/pdf","data":"` + documentTestPDF() + `"},"videoMetadata":{"fps":1}}`},
			{"metadata on audio", `{"inlineData":{"mimeType":"audio/wav","data":"` + testWAVBase64 + `"},"videoMetadata":{"fps":1}}`},
			{"unsupported video", `{"inlineData":{"mimeType":"video/webm","data":"GkXf"}}`},
			{"audio x-mp3 alias", `{"inlineData":{"mimeType":"audio/x-mp3","data":"` + testMP3Base64 + `"}}`},
			{"video magic mismatch", `{"inlineData":{"mimeType":"video/mp4","data":"` + testWAVBase64 + `"}}`},
			{"audio magic mismatch", `{"inlineData":{"mimeType":"audio/wav","data":"` + testMP3Base64 + `"}}`},
			{"data url", `{"inlineData":{"mimeType":"video/mp4","data":"data:video/mp4;base64,` + testMP4Base64 + `"}}`},
			{"bad base64", `{"inlineData":{"mimeType":"video/mp4","data":"AAAAGGZ0!eXBpc29t"}}`},
			{"unknown inline field", `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `","displayName":"x"}}`},
		}
		for _, tc := range invalid {
			t.Run("invalid_"+tc.name, func(t *testing.T) {
				body := geminiImageUserRequest(tc.part)
				if _, _, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g"}); err == nil {
					t.Fatal("unaudited Gemini audio/video accepted")
				}
				if _, err := InspectRequestMedia(Gemini, body); err == nil {
					t.Fatal("inspector accepted unaudited Gemini audio/video")
				}
			})
		}
	})

	t.Run("tool output and stream boundaries", func(t *testing.T) {
		business := []byte(`{"contents":[
			{"role":"model","parts":[{"functionCall":{"name":"make","args":{"type":"video","inlineData":{"mimeType":"video/mp4","data":"bad"},"videoMetadata":{"fps":1}}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"make","response":{"output":"ok"}}}]}]}`)
		req, _, err := DecodeRequest(Gemini, business, RequestOptions{Model: "g", Strict: true})
		if err != nil {
			t.Fatalf("decode business args: %v", err)
		}
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if p.Kind == PartVideo || p.Kind == PartAudio {
					t.Fatalf("business tool value became media: %#v", p)
				}
			}
		}
		out, _, err := EncodeRequest(Gemini, req, RequestOptions{Model: "g", Strict: true})
		if err != nil {
			t.Fatalf("encode business args: %v", err)
		}
		if !strings.Contains(string(out), `"videoMetadata":{"fps":1}`) || strings.Contains(string(out), `"parts":[{"inlineData"`) {
			t.Fatalf("business tool value did not survive: %s", out)
		}
		if summary, err := InspectRequestMedia(Gemini, business); err != nil || summary.Video != 0 || summary.Audio != 0 {
			t.Fatalf("business tool value counted: %+v %v", summary, err)
		}

		functionResponseMedia := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"}}]}}]}]}`)
		if _, _, err := DecodeRequest(Gemini, functionResponseMedia, RequestOptions{Model: "g"}); err == nil {
			t.Fatal("functionResponse media accepted")
		}
		if _, err := InspectRequestMedia(Gemini, functionResponseMedia); err == nil {
			t.Fatal("inspector accepted functionResponse media")
		}

		part := `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":1}}`
		if _, _, err := DecodeResponse(Gemini, geminiImageOutput(part), ResponseOptions{}); err == nil {
			t.Fatal("response video was admitted")
		}
		d, err := NewDecoder(Gemini)
		if err != nil {
			t.Fatal(err)
		}
		wire := append([]byte("data: "), geminiImageOutput(part)...)
		wire = append(wire, '\n', '\n')
		if _, err = d.Feed(wire); err == nil {
			_, err = d.Close()
		}
		if err == nil {
			t.Fatal("stream video was admitted")
		}
		for name, p := range map[string]Part{
			"video": {Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64}},
			"audio": {Kind: PartAudio, Audio: &AudioInput{MediaType: audioWAV, Data: testWAVBase64}},
		} {
			if _, _, err := EncodeResponse(Gemini, &Response{Finish: FinishStop, Parts: []Part{p}}, ResponseOptions{}); err == nil {
				t.Fatalf("%s response was encoded", name)
			}
		}

		if _, _, err := DecodeRequest(Gemini, []byte(`{"contents":[{"role":"model","parts":[`+part+`]}]}`), RequestOptions{Model: "g"}); err == nil {
			t.Fatal("model video was admitted")
		}
		if _, _, err := DecodeRequest(Gemini, []byte(`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"systemInstruction":{"parts":[{"inlineData":{"mimeType":"audio/wav","data":"`+testWAVBase64+`"}}]}}`), RequestOptions{Model: "g"}); err == nil {
			t.Fatal("system audio was admitted")
		}
	})

	t.Run("cross protocol audio and video are not invented", func(t *testing.T) {
		audio := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/wav","data":"` + testWAVBase64 + `"}}]}]}`)
		video := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"fps":1}}]}]}`)
		for _, body := range [][]byte{audio, video} {
			for _, target := range []ID{OpenAIChat, OpenAIResponses, AnthropicMessages, Ollama} {
				if _, err := ConvertRequest(Gemini, target, body, RequestOptions{Model: "g"}); err == nil {
					t.Fatalf("Gemini media converted to %s", target)
				}
			}
			req, _, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g"})
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range []ID{OpenAIChat, OpenAIResponses, AnthropicMessages, Ollama} {
				if _, _, err := EncodeRequest(target, req, RequestOptions{Model: "g"}); err == nil {
					t.Fatalf("Gemini media encoded as %s", target)
				}
			}
		}
	})

	t.Run("encoded budget applies", func(t *testing.T) {
		raw := make([]byte, 6<<20)
		copy(raw[4:8], "ftyp")
		data := base64.StdEncoding.EncodeToString(raw)
		req := &Request{
			Model: "g",
			Messages: []Message{{Role: RoleUser, Parts: []Part{{
				Kind: PartVideo, Video: &VideoInput{MediaType: videoMP4, Data: data},
			}}}},
		}
		if _, _, err := EncodeRequest(Gemini, req, RequestOptions{Model: "g"}); err == nil {
			t.Fatal("oversized encoded video was accepted")
		} else {
			assertProtocolCode(t, err, CodeTooLarge)
		}
		body := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + data + `"}}]}]}`)
		if len(body) <= maxRequestBytes {
			t.Fatal("budget fixture is not oversized")
		}
		if _, err := ConvertRequest(Gemini, Gemini, body, RequestOptions{Model: "g"}); err == nil {
			t.Fatal("oversized ingress video was accepted")
		} else {
			assertProtocolCode(t, err, CodeTooLarge)
		}
	})
}
