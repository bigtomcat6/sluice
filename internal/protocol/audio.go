package protocol

import (
	"strings"
)

// Audio media types and Chat wire formats this release can carry natively.
// Gemini documents both audio/mp3 and audio/mpeg for MP3; keeping both exact
// strings is native fidelity, not an alias rewrite. No other audio MIME type
// is admitted.
const (
	audioWAV       = "audio/wav"
	audioMP3       = "audio/mp3"
	audioMPEG      = "audio/mpeg"
	audioFormatWAV = "wav"
	audioFormatMP3 = "mp3"
)

// AudioInput is one user audio source in the shared representation. It is
// always inline bytes with canonical bare base64 Data. Exactly one native wire
// label is set:
//
//   - Format is Chat's input_audio.format (wav or mp3)
//   - MediaType is Gemini's inlineData.mimeType (audio/wav, audio/mp3 or
//     audio/mpeg)
//
// The labels are protocol-native alternatives, not interchangeable aliases: a
// decoder sets only its own protocol's label, so no cross-protocol conversion
// silently claims native audio support. There is deliberately no URL, file ID,
// provider URI, output media or arbitrary raw field.
type AudioInput struct {
	MediaType string
	Data      string
	Format    string
}

// ValidateAudioPart checks one shared-representation audio part: outer fields,
// exactly one native label, canonical bare base64, and bytes that begin with
// the header the format promises. It never decodes a whole audio stream.
func ValidateAudioPart(p Part) error {
	if p.Kind != PartAudio {
		return invalidf("part is not audio")
	}
	if p.Text != "" || p.ID != "" || p.Name != "" || len(p.Args) > 0 || p.ArgsText != "" ||
		p.CallID != "" || len(p.Content) > 0 || p.IsError || p.Signature != "" ||
		p.Opaque != "" || p.Origin != "" || p.MediaType != "" || p.Data != "" ||
		p.URL != "" || p.Detail != "" || p.Document != nil || p.Video != nil {
		return unsupportedf("audio part carries an unsupported field")
	}
	if p.Audio == nil {
		return invalidf("audio part has no audio")
	}
	return validateAudioInput(*p.Audio)
}

func validateAudioInput(a AudioInput) error {
	if a.Data == "" {
		return invalidf("audio data is required")
	}
	if (a.Format == "") == (a.MediaType == "") {
		return invalidf("audio must name exactly one native wire label")
	}
	mediaType := a.MediaType
	if a.Format != "" {
		switch a.Format {
		case audioFormatWAV:
			mediaType = audioWAV
		case audioFormatMP3:
			mediaType = audioMP3
		default:
			return unsupportedf("audio format is not supported")
		}
	} else {
		switch a.MediaType {
		case audioWAV, audioMP3, audioMPEG:
		default:
			return unsupportedf("audio media type is not supported")
		}
	}
	if strings.HasPrefix(a.Data, "data:") {
		return unsupportedf("inline audio data must be bare base64")
	}
	need := audioHeaderBytes(mediaType)
	if need == 0 {
		return unsupportedf("audio media type is not supported")
	}
	header, err := decodeBase64Prefix(a.Data, need)
	if err != nil {
		return err
	}
	if !audioHeaderMatches(mediaType, header) {
		return invalidf("audio data does not match its format")
	}
	return nil
}

func audioHeaderBytes(mediaType string) int {
	switch mediaType {
	case audioWAV:
		return 12
	case audioMP3, audioMPEG:
		return 3
	}
	return 0
}

// audioHeaderMatches checks only the container signature: RIFF/WAVE, an ID3
// tag, or the MPEG audio frame sync (the top eleven bits). It does not parse
// frame headers, tags or duration.
func audioHeaderMatches(mediaType string, raw []byte) bool {
	switch mediaType {
	case audioWAV:
		return len(raw) >= 12 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WAVE"
	case audioMP3, audioMPEG:
		if len(raw) >= 3 && string(raw[:3]) == "ID3" {
			return true
		}
		return len(raw) >= 2 && raw[0] == 0xff && raw[1]&0xe0 == 0xe0
	}
	return false
}

// chatAudioInput reads Chat's nested input_audio object. Chat carries no MIME
// type, so only Format is populated; the shared validator checks the format,
// bare base64 and byte signature together.
func chatAudioInput(item object) (AudioInput, error) {
	if len(restOf(item, "type", "input_audio")) > 0 {
		return AudioInput{}, unsupportedf("audio content part contains an unsupported field")
	}
	rawAudio, ok := item["input_audio"]
	if !ok || isNull(rawAudio) {
		return AudioInput{}, invalidf("input_audio part requires input_audio")
	}
	audio, err := decodeObject(rawAudio, "input_audio")
	if err != nil {
		return AudioInput{}, err
	}
	if len(restOf(audio, "data", "format")) > 0 {
		return AudioInput{}, unsupportedf("input_audio contains an unsupported field")
	}
	data, err := documentWireString(audio, "data", "audio data", true)
	if err != nil {
		return AudioInput{}, err
	}
	format, err := documentWireString(audio, "format", "audio format", true)
	if err != nil {
		return AudioInput{}, err
	}
	return AudioInput{Data: data, Format: format}, nil
}

// inspectChatAudioPart validates one Chat user input_audio content part
// without materializing it for conversion.
func inspectChatAudioPart(item object) error {
	input, err := chatAudioInput(item)
	if err != nil {
		return err
	}
	return validateAudioInput(input)
}
