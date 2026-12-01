package protocol

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// videoMP4 is the only video container this release carries inline. Other
// Gemini video MIME types stay unsupported rather than being treated as MP4.
const videoMP4 = "video/mp4"

// VideoInput is one user video source in the shared representation. It is
// always inline MP4 bytes with canonical bare base64 Data, plus the audited
// Gemini videoMetadata fields:
//
//   - StartOffset and EndOffset are protobuf JSON duration strings such as
//     "1s" or "2.5s" and are kept byte for byte
//   - FPS is the original JSON number text, empty when the source omitted it
//
// There is deliberately no URL, file ID, provider URI, output media or
// arbitrary raw field.
type VideoInput struct {
	MediaType string
	Data      string

	StartOffset string
	EndOffset   string
	FPS         json.Number
}

// ValidateVideoPart checks one shared-representation video part: outer fields,
// the MP4 container signature, and the metadata types and ranges. It never
// decodes or probes the video itself.
func ValidateVideoPart(p Part) error {
	if p.Kind != PartVideo {
		return invalidf("part is not video")
	}
	if p.Text != "" || p.ID != "" || p.Name != "" || len(p.Args) > 0 || p.ArgsText != "" ||
		p.CallID != "" || len(p.Content) > 0 || p.IsError || p.Signature != "" ||
		p.Opaque != "" || p.Origin != "" || p.MediaType != "" || p.Data != "" ||
		p.URL != "" || p.Detail != "" || p.Document != nil || p.Audio != nil {
		return unsupportedf("video part carries an unsupported field")
	}
	if p.Video == nil {
		return invalidf("video part has no video")
	}
	return validateVideoInput(*p.Video)
}

func validateVideoInput(v VideoInput) error {
	if v.MediaType != videoMP4 {
		return unsupportedf("video media type is not supported")
	}
	if v.Data == "" {
		return invalidf("video data is required")
	}
	if strings.HasPrefix(v.Data, "data:") {
		return unsupportedf("inline video data must be bare base64")
	}
	header, err := decodeBase64Prefix(v.Data, 8)
	if err != nil {
		return err
	}
	if len(header) < 8 || string(header[4:8]) != "ftyp" {
		return invalidf("video data does not match its media type")
	}

	start, haveStart, err := videoOffset(v.StartOffset, "start")
	if err != nil {
		return err
	}
	end, haveEnd, err := videoOffset(v.EndOffset, "end")
	if err != nil {
		return err
	}
	if haveStart && haveEnd && end.before(start) {
		return invalidf("video end offset precedes its start offset")
	}
	if v.FPS != "" {
		fps, err := strconv.ParseFloat(v.FPS.String(), 64)
		if err != nil || math.IsInf(fps, 0) || math.IsNaN(fps) {
			return invalidf("video fps must be a finite number")
		}
		if fps <= 0 || fps > 24 {
			return invalidf("video fps is out of range")
		}
	}
	return nil
}

type videoDuration struct {
	seconds int64
	nanos   int32
}

func (d videoDuration) before(other videoDuration) bool {
	return d.seconds < other.seconds || d.seconds == other.seconds && d.nanos < other.nanos
}

// videoOffset accepts the non-negative protobuf JSON duration form used by
// videoMetadata: decimal seconds with a trailing "s" and at most nine
// fractional digits. The string is only parsed for range checks; callers keep
// its original bytes.
func videoOffset(value, which string) (videoDuration, bool, error) {
	if value == "" {
		return videoDuration{}, false, nil
	}
	body, ok := strings.CutSuffix(value, "s")
	if !ok || body == "" {
		return videoDuration{}, false, invalidf("video %s offset is not a duration", which)
	}
	whole, fraction, hasFraction := strings.Cut(body, ".")
	if whole == "" || len(whole) > 1 && whole[0] == '0' {
		return videoDuration{}, false, invalidf("video %s offset is not a duration", which)
	}
	for i := 0; i < len(whole); i++ {
		if whole[i] < '0' || whole[i] > '9' {
			return videoDuration{}, false, invalidf("video %s offset is not a duration", which)
		}
	}
	if hasFraction {
		if len(fraction) == 0 || len(fraction) > 9 {
			return videoDuration{}, false, invalidf("video %s offset is not a duration", which)
		}
		for i := 0; i < len(fraction); i++ {
			if fraction[i] < '0' || fraction[i] > '9' {
				return videoDuration{}, false, invalidf("video %s offset is not a duration", which)
			}
		}
	}
	seconds, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || seconds > 315576000000 {
		return videoDuration{}, false, invalidf("video %s offset is out of range", which)
	}
	var nanos int64
	if hasFraction {
		padded := fraction + strings.Repeat("0", 9-len(fraction))
		if nanos, err = strconv.ParseInt(padded, 10, 32); err != nil {
			return videoDuration{}, false, invalidf("video %s offset is out of range", which)
		}
	}
	return videoDuration{seconds: seconds, nanos: int32(nanos)}, true, nil
}

// geminiVideoInput materializes one Gemini inline video part, including its
// optional videoMetadata object, into the shared representation. The caller
// has already established that the inline MIME type is video/mp4.
func geminiVideoInput(part object, mediaType, data string) (VideoInput, error) {
	video := VideoInput{MediaType: mediaType, Data: data}
	rawMeta, present := part["videoMetadata"]
	if present {
		if isNull(rawMeta) {
			return VideoInput{}, unsupportedf("videoMetadata cannot be null")
		}
		meta, err := decodeObject(rawMeta, "videoMetadata")
		if err != nil {
			return VideoInput{}, err
		}
		if len(restOf(meta, "startOffset", "endOffset", "fps")) > 0 {
			return VideoInput{}, unsupportedf("videoMetadata contains an unsupported field")
		}
		if video.StartOffset, err = documentWireString(meta, "startOffset", "video start offset", false); err != nil {
			return VideoInput{}, err
		}
		if video.EndOffset, err = documentWireString(meta, "endOffset", "video end offset", false); err != nil {
			return VideoInput{}, err
		}
		if rawFPS, ok := meta["fps"]; ok {
			if isNull(rawFPS) {
				return VideoInput{}, unsupportedf("video fps cannot be null")
			}
			if video.FPS, err = decodeNumber(rawFPS, "video fps"); err != nil {
				return VideoInput{}, err
			}
		}
	}
	if err := validateVideoInput(video); err != nil {
		return VideoInput{}, err
	}
	return video, nil
}

// geminiVideoPart writes one inline video and its audited metadata. The
// original offset strings and FPS number text are emitted unchanged.
func geminiVideoPart(p Part) (*ordered, error) {
	if err := ValidateVideoPart(p); err != nil {
		return nil, err
	}
	v := p.Video
	part := obj().set("inlineData", obj().set("mimeType", v.MediaType).set("data", v.Data))
	if v.StartOffset != "" || v.EndOffset != "" || v.FPS != "" {
		meta := obj()
		if v.StartOffset != "" {
			meta.set("startOffset", v.StartOffset)
		}
		if v.EndOffset != "" {
			meta.set("endOffset", v.EndOffset)
		}
		if v.FPS != "" {
			meta.set("fps", v.FPS)
		}
		part.set("videoMetadata", meta)
	}
	return part, nil
}
