package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"path"
	"strings"
)

// MediaSummary is the bounded count of media content in one request body. It
// never carries a URL, inline bytes, a filename or a part index.
type MediaSummary struct {
	Images    int
	Documents int
	Audio     int
	Video     int
}

func (s *MediaSummary) add(other MediaSummary) {
	s.Images += other.Images
	s.Documents += other.Documents
	s.Audio += other.Audio
	s.Video += other.Video
}

// Supported inline image media types. The first release accepts only these
// self-contained formats and never decodes a whole image. GIF and the
// `image/jpg` alias are accepted for Chat, Responses and Messages conversion;
// Gemini keeps its narrower documented set.
const (
	imageJPEG = "image/jpeg"
	imagePNG  = "image/png"
	imageGIF  = "image/gif"
	imageWebP = "image/webp"
)

var pngSignature = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}

// ValidateImagePart checks one shared-representation image. A part names
// exactly one source: an ordinary absolute HTTPS URL, or bare base64 Data with
// MediaType. A data URL is a wire form only; codecs unwrap it into Data plus
// MediaType so the IR never stores it as a URL. The URL string is kept byte for
// byte. The decoded bytes must begin with the header the media type promises.
func ValidateImagePart(p Part) error {
	if p.Kind != PartImage {
		return invalidf("part is not an image")
	}
	if p.Text != "" || p.ID != "" || p.Name != "" || len(p.Args) > 0 || p.ArgsText != "" ||
		p.CallID != "" || len(p.Content) > 0 || p.IsError || p.Signature != "" ||
		p.Opaque != "" || p.Origin != "" || p.Document != nil || p.Audio != nil || p.Video != nil {
		return unsupportedf("image part carries an unsupported field")
	}
	if p.Detail != "" && !validImageDetail(p.Detail) {
		return unsupportedf("image detail is not supported")
	}
	if p.URL != "" {
		if p.Data != "" || p.MediaType != "" {
			return invalidf("image part names more than one source")
		}
		return validateMediaReference(p.URL)
	}
	if p.Data == "" || p.MediaType == "" {
		return invalidf("image part must name a URL or inline data with a media type")
	}
	return validateInlineImage(p.MediaType, p.Data)
}

func validImageDetail(detail string) bool {
	switch detail {
	case "auto", "low", "high":
		return true
	}
	return false
}

// validateMediaReference validates a shared IR URL source form. The caller
// keeps the original string; this never normalizes or fetches it.
func validateMediaReference(ref string) error {
	for i := 0; i < len(ref); i++ {
		if ref[i] <= 0x20 || ref[i] == 0x7f || ref[i] == '\\' {
			return invalidf("media URL contains an invalid character")
		}
	}
	u, err := url.Parse(ref)
	if err != nil {
		return invalidf("media URL is not a valid URL")
	}
	if u.Scheme == "" {
		return invalidf("media URL must be absolute")
	}
	if u.Scheme != "https" {
		return unsupportedf("media URL scheme is not supported")
	}
	if u.Opaque != "" || u.Hostname() == "" || u.User != nil || strings.Contains(ref, "#") {
		return invalidf("media URL must be absolute HTTPS without userinfo or fragment")
	}
	if providerFileURL(u) {
		return unsupportedf("media URL names a provider file resource")
	}
	return nil
}

// providerFileURL reports a Files API resource address on a known provider
// host. Classification uses the semantic decoded path only; the caller keeps
// the original string for sending. Ordinary signed HTTPS URLs on any host,
// including object storage, remain valid media sources. A path on a known
// provider host that cannot be classified unambiguously is refused rather than
// treated as an ordinary URL.
func providerFileURL(u *url.URL) bool {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	var filesPath func(string) bool
	switch host {
	case "api.openai.com", "api.anthropic.com":
		filesPath = func(p string) bool {
			return p == "/v1/files" || strings.HasPrefix(p, "/v1/files/")
		}
	case "generativelanguage.googleapis.com":
		filesPath = func(p string) bool {
			return p == "/v1/files" || strings.HasPrefix(p, "/v1/files/") ||
				p == "/v1beta/files" || strings.HasPrefix(p, "/v1beta/files/") ||
				strings.HasPrefix(p, "/upload/")
		}
	default:
		return false
	}
	semantic, ok := semanticURLPath(u)
	if !ok {
		return true
	}
	return filesPath(semantic)
}

// semanticURLPath decodes one URL path for resource classification. The caller
// never sends this value. A second percent-decoding layer, dot segments,
// repeated slashes, a control byte, a backslash or a path parameter could route
// differently upstream, so such a shape is not classified as an ordinary URL.
func semanticURLPath(u *url.URL) (string, bool) {
	decoded, err := url.PathUnescape(u.EscapedPath())
	if err != nil {
		return "", false
	}
	if second, err := url.PathUnescape(decoded); err != nil || second != decoded {
		return "", false
	}
	for i := 0; i < len(decoded); i++ {
		switch c := decoded[i]; {
		case c <= 0x20, c == 0x7f, c == '\\', c == ';':
			return "", false
		}
	}
	if path.Clean(decoded) != decoded {
		return "", false
	}
	return decoded, true
}

// imagePartFromWireSource maps one protocol URL source to exactly one IR
// source. A data URL becomes bare base64 Data plus its explicit MediaType
// without re-encoding the bytes; any other string stays the original URL. The
// returned part has passed ValidateImagePart, so callers never hold a source
// form the IR does not allow.
func imagePartFromWireSource(ref, detail string) (Part, error) {
	part := Part{Kind: PartImage, Detail: detail}
	if strings.HasPrefix(ref, "data:") {
		mediaType, data, err := parseImageDataURL(ref)
		if err != nil {
			return Part{}, err
		}
		mediaType, err = canonicalImageMediaType(mediaType, data)
		if err != nil {
			return Part{}, err
		}
		part.MediaType, part.Data = mediaType, data
	} else {
		part.URL = ref
	}
	if err := ValidateImagePart(part); err != nil {
		return Part{}, err
	}
	return part, nil
}

// parseImageDataURL accepts only data:image/<type>;base64,<payload> and
// separates the bare payload from its explicit media type. A charset, another
// encoding, or a non-image media type is refused. The payload itself is
// checked by ValidateImagePart once it is bare Data.
func parseImageDataURL(raw string) (string, string, error) {
	rest, ok := strings.CutPrefix(raw, "data:")
	if !ok {
		return "", "", invalidf("image data URL is not recognized")
	}
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", invalidf("image data URL has no payload")
	}
	meta, payload := rest[:comma], rest[comma+1:]
	switch meta {
	case "image/jpeg;base64":
		return imageJPEG, payload, nil
	case "image/jpg;base64":
		return imageJPEG, payload, nil
	case "image/png;base64":
		return imagePNG, payload, nil
	case "image/gif;base64":
		return imageGIF, payload, nil
	case "image/webp;base64":
		return imageWebP, payload, nil
	}
	return "", "", unsupportedf("image data URL media type or encoding is not supported")
}

// canonicalImageMediaType resolves one inline image source to the media type
// its leading bytes actually name. A supported declaration (including the
// image/jpg alias) is required; the header then wins when it names another
// supported image so cross-protocol targets never pair mismatched bytes and
// label. A header outside JPEG, PNG, GIF and WebP is still refused.
func canonicalImageMediaType(mediaType, data string) (string, error) {
	if _, ok := declaredImageMediaType(mediaType); !ok {
		return "", unsupportedf("image media type is not supported")
	}
	if strings.HasPrefix(data, "data:") {
		return "", unsupportedf("inline image data must be bare base64")
	}
	header, err := decodeBase64Prefix(data, 12)
	if err != nil {
		return "", err
	}
	switch {
	case len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff:
		return imageJPEG, nil
	case len(header) >= len(pngSignature) && bytes.Equal(header[:len(pngSignature)], pngSignature):
		return imagePNG, nil
	case len(header) >= 6 && (string(header[:6]) == "GIF87a" || string(header[:6]) == "GIF89a"):
		return imageGIF, nil
	case len(header) >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WEBP":
		return imageWebP, nil
	}
	return "", invalidf("image data does not match its media type")
}

func declaredImageMediaType(mediaType string) (string, bool) {
	switch mediaType {
	case imageJPEG, "image/jpg":
		return imageJPEG, true
	case imagePNG:
		return imagePNG, true
	case imageGIF:
		return imageGIF, true
	case imageWebP:
		return imageWebP, true
	}
	return "", false
}

// validateInlineImage checks bare base64 Data. It validates the whole encoding
// while decoding only the header bytes, so a large image never becomes a second
// full decoded copy. The IR carries the canonical type its decoder chose, so a
// direct mismatch is still an invalid shared-representation part.
func validateInlineImage(mediaType, data string) error {
	declared, ok := declaredImageMediaType(mediaType)
	if !ok {
		return unsupportedf("image media type is not supported")
	}
	canonical, err := canonicalImageMediaType(mediaType, data)
	if err != nil {
		return err
	}
	if canonical != declared {
		return invalidf("image data does not match its media type")
	}
	return nil
}

// decodeBase64Prefix strictly validates a padded standard base64 string and
// returns at most need decoded bytes. Padding bits must be zero, so a
// non-canonical encoding is refused rather than repaired.
func decodeBase64Prefix(data string, need int) ([]byte, error) {
	if data == "" {
		return nil, invalidf("inline media data is empty")
	}
	if len(data)%4 != 0 {
		return nil, invalidf("inline media data is not valid base64")
	}
	padding := 0
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == '=' {
			if i < len(data)-2 {
				return nil, invalidf("inline media data is not valid base64")
			}
			padding++
			if padding > 2 {
				return nil, invalidf("inline media data is not valid base64")
			}
			continue
		}
		if padding > 0 || base64Value(c) < 0 {
			return nil, invalidf("inline media data is not valid base64")
		}
	}
	if padding == 2 {
		if base64Value(data[len(data)-3])&0x0f != 0 {
			return nil, invalidf("inline media data is not valid base64")
		}
	} else if padding == 1 {
		if base64Value(data[len(data)-2])&0x03 != 0 {
			return nil, invalidf("inline media data is not valid base64")
		}
	}
	take := ((need + 2) / 3) * 4
	if take > len(data) {
		take = len(data)
	}
	raw, err := base64.StdEncoding.DecodeString(data[:take])
	if err != nil {
		return nil, invalidf("inline media data is not valid base64")
	}
	return raw, nil
}

func base64Value(c byte) int {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26
	case c >= '0' && c <= '9':
		return int(c-'0') + 52
	case c == '+':
		return 62
	case c == '/':
		return 63
	}
	return -1
}

// InspectRequestMedia counts image, document, audio and video parts at the
// exact media slots of one request protocol. It parses the parent container
// and part type, never searches arbitrary keys, and never runs a codec: tool
// arguments, tool results and tool inputs that merely contain a business
// media-shaped value are not media. Any media slot outside a user turn, any
// unsupported source form, and any provider file reference is an error rather
// than a passthrough.
func InspectRequestMedia(id ID, body []byte) (MediaSummary, error) {
	return InspectRequestMediaWithin(id, body, maxRequestBytes)
}

// InspectRequestMediaWithin is InspectRequestMedia for a request admitted up to
// limit bytes. The JSON structural scan keeps its fixed budgets.
func InspectRequestMediaWithin(id ID, body []byte, limit int64) (MediaSummary, error) {
	media, _, err := InspectRequestPrivacyWithin(id, body, limit)
	return media, err
}

// InspectRequestPrivacyWithin also reports typed Responses ciphertext, which
// excludes diagnostic payload capture without requiring media permission.
func InspectRequestPrivacyWithin(id ID, body []byte, limit int64) (MediaSummary, bool, error) {
	if _, ok := Lookup(id); !ok {
		return MediaSummary{}, false, errorf(CodeUnknownProtocol, "protocol is not registered")
	}
	if limit <= 0 {
		limit = maxRequestBytes
	}
	if err := checkDocument(body, limit); err != nil {
		return MediaSummary{}, false, err
	}
	return inspectRequestPrivacyValidated(id, body)
}

// InspectRequestMediaValidatedWithin inspects a body whose exact bytes already
// passed checkDocument with this limit. The caller owns that proof; admission
// uses it to count media once for the request instead of once per candidate.
func InspectRequestMediaValidatedWithin(id ID, body []byte, limit int64) (MediaSummary, error) {
	media, _, err := InspectRequestPrivacyValidatedWithin(id, body, limit)
	return media, err
}

// InspectRequestPrivacyValidatedWithin is InspectRequestPrivacyWithin after the
// structural boundary has already been proven for exactly these bytes. It keeps
// the decoded size bound so a caller cannot widen it accidentally.
func InspectRequestPrivacyValidatedWithin(id ID, body []byte, limit int64) (MediaSummary, bool, error) {
	if _, ok := Lookup(id); !ok {
		return MediaSummary{}, false, errorf(CodeUnknownProtocol, "protocol is not registered")
	}
	if limit <= 0 {
		limit = maxRequestBytes
	}
	if int64(len(body)) > limit {
		return MediaSummary{}, false, errorf(CodeTooLarge, "body exceeds the size limit")
	}
	return inspectRequestPrivacyValidated(id, body)
}

func inspectRequestPrivacyValidated(id ID, body []byte) (MediaSummary, bool, error) {
	top, err := decodeObject(body, "request")
	if err != nil {
		return MediaSummary{}, false, err
	}
	var summary MediaSummary
	var sealedReasoning bool
	switch id {
	case OpenAIChat:
		summary, err = inspectChatMedia(top)
	case OpenAIResponses:
		summary, err = inspectResponsesMedia(top, &sealedReasoning, false)
	case AnthropicMessages:
		summary, err = inspectAnthropicMedia(top, false)
	case Gemini:
		summary, err = inspectGeminiMedia(top)
	case Ollama:
		summary, err = inspectOllamaMedia(top)
	}
	if err != nil {
		return MediaSummary{}, false, err
	}
	return summary, sealedReasoning, nil
}

func inspectChatMedia(top object) (MediaSummary, error) {
	var summary MediaSummary
	rawMessages, ok := top.get("messages")
	if !ok {
		return summary, nil
	}
	messages, err := decodeArray(rawMessages, "messages")
	if err != nil {
		return MediaSummary{}, err
	}
	return inspectChatMessages(messages)
}

// inspectChatMessages counts exact Chat media slots over messages decoded once
// by a request-level snapshot or the media audit. Values stay raw.
func inspectChatMessages(messages []json.RawMessage) (MediaSummary, error) {
	var summary MediaSummary
	for _, rawMessage := range messages {
		message, err := decodeObject(rawMessage, "message")
		if err != nil {
			return MediaSummary{}, err
		}
		role, err := message.str("role", "message role")
		if err != nil {
			return MediaSummary{}, err
		}
		content, ok := message.get("content")
		if !ok {
			continue
		}
		n, err := inspectChatContent(content, role == "user")
		if err != nil {
			return MediaSummary{}, err
		}
		summary.add(n)
	}
	return summary, nil
}

func inspectChatContent(raw json.RawMessage, user bool) (MediaSummary, error) {
	if firstByte(raw) != '[' {
		return MediaSummary{}, nil
	}
	items, err := decodeArray(raw, "message content")
	if err != nil {
		return MediaSummary{}, err
	}
	var summary MediaSummary
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "content part")
		if err != nil {
			return MediaSummary{}, err
		}
		kind, err := item.requiredStr("type", "content part type")
		if err != nil {
			return MediaSummary{}, err
		}
		switch kind {
		case "image_url":
			if !user {
				return MediaSummary{}, unsupportedf("image content is only supported in a user message")
			}
			if err := inspectChatImagePart(item); err != nil {
				return MediaSummary{}, err
			}
			summary.Images++
		case "file":
			if !user {
				return MediaSummary{}, unsupportedf("document content is only supported in a user message")
			}
			if err := inspectChatDocumentPart(item); err != nil {
				return MediaSummary{}, err
			}
			summary.Documents++
		case "input_audio":
			if !user {
				return MediaSummary{}, unsupportedf("audio content is only supported in a user message")
			}
			if err := inspectChatAudioPart(item); err != nil {
				return MediaSummary{}, err
			}
			summary.Audio++
		case "image", "input_image", "input_file", "document", "audio", "video":
			return MediaSummary{}, unsupportedf("media content type is not supported")
		}
	}
	return summary, nil
}

func inspectChatImagePart(item object) error {
	_, _, _, err := chatImageInput(item)
	return err
}

func chatImageInput(item object) (object, string, Part, error) {
	rawSource, ok := item.get("image_url")
	if !ok {
		return nil, "", Part{}, invalidf("image content part source is required")
	}
	source, err := decodeObject(rawSource, "image_url")
	if err != nil {
		return nil, "", Part{}, err
	}
	// The request boundary retains this wrong-wire field for explicit refusal.
	if _, present := source["cache_control"]; present {
		return nil, "", Part{}, unsupportedf("image source contains an unsupported field")
	}
	ref, err := source.requiredStr("url", "image URL")
	if err != nil {
		return nil, "", Part{}, err
	}
	detail, err := strictDetail(source)
	if err != nil {
		return nil, "", Part{}, err
	}
	part, err := imagePartFromWireSource(ref, detail)
	return source, ref, part, err
}

// strictDetail reads an optional detail. Absence stays absent; an explicit
// value must be one of the protocol's auto/low/high enumerations. A present
// null or empty string is refused rather than folded back into absence.
func strictDetail(o object) (string, error) {
	raw, present := o["detail"]
	if !present {
		return "", nil
	}
	if isNull(raw) {
		return "", unsupportedf("image detail cannot be null")
	}
	detail, err := decodeString(raw, "image detail")
	if err != nil {
		return "", err
	}
	if !validImageDetail(detail) {
		return "", unsupportedf("image detail is not supported")
	}
	return detail, nil
}

func inspectResponsesMedia(top object, sealedReasoning *bool, strict bool) (MediaSummary, error) {
	var summary MediaSummary
	rawInput, ok := top.get("input")
	if !ok {
		return summary, nil
	}
	if firstByte(rawInput) == '"' {
		return summary, nil
	}
	items, err := decodeArray(rawInput, "input")
	if err != nil {
		return MediaSummary{}, err
	}
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "input item")
		if err != nil {
			return MediaSummary{}, err
		}
		kind, err := item.str("type", "input item type")
		if err != nil {
			return MediaSummary{}, err
		}
		if kind == "" {
			if _, hasRole := item.get("role"); hasRole {
				kind = "message"
			}
		}
		switch kind {
		case "message":
			role, err := item.str("role", "message role")
			if err != nil {
				return MediaSummary{}, err
			}
			content, ok := item.get("content")
			if !ok {
				continue
			}
			n, err := inspectResponsesContent(content, role == "user", strict)
			if err != nil {
				return MediaSummary{}, err
			}
			summary.add(n)
		case "function_call_output":
			n, err := inspectResponsesOutput(item)
			if err != nil {
				return MediaSummary{}, err
			}
			summary.add(n)
		case "reasoning":
			if raw, ok := item.get("encrypted_content"); ok && !bytes.Equal(raw, []byte(`""`)) {
				*sealedReasoning = true
			}
		case "input_image", "input_file", "input_audio", "image", "file", "audio", "video":
			return MediaSummary{}, unsupportedf("media input is not supported here")
		}
	}
	return summary, nil
}

func inspectResponsesContent(raw json.RawMessage, user bool, strict bool) (MediaSummary, error) {
	if firstByte(raw) != '[' {
		return MediaSummary{}, nil
	}
	items, err := decodeArray(raw, "content")
	if err != nil {
		return MediaSummary{}, err
	}
	var summary MediaSummary
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "content part")
		if err != nil {
			return MediaSummary{}, err
		}
		kind, err := item.requiredStr("type", "content part type")
		if err != nil {
			return MediaSummary{}, err
		}
		switch kind {
		case "input_image":
			if !user {
				return MediaSummary{}, unsupportedf("image content is only supported in a user message")
			}
			if err := inspectResponsesImagePart(item, strict); err != nil {
				return MediaSummary{}, err
			}
			summary.Images++
		case "input_file":
			if !user {
				return MediaSummary{}, unsupportedf("document content is only supported in a user message")
			}
			if err := inspectResponsesDocumentPart(item); err != nil {
				return MediaSummary{}, err
			}
			summary.Documents++
		case "input_audio", "image", "file", "audio", "video", "output_image":
			return MediaSummary{}, unsupportedf("media content type is not supported")
		}
	}
	return summary, nil
}

func inspectResponsesImagePart(item object, strict bool) error {
	if _, exists := item["file_id"]; exists {
		return unsupportedf("image file sources cannot be converted")
	}
	rawRef, ok := item.get("image_url")
	if !ok {
		return invalidf("image content part source is required")
	}
	if firstByte(rawRef) == '{' {
		return invalidf("image_url must be a string")
	}
	ref, err := decodeString(rawRef, "image URL")
	if err != nil {
		return err
	}
	detail, err := strictDetail(item)
	if err != nil {
		return err
	}
	if strict {
		return validateStrictImageWireSource(ref, detail)
	}
	_, err = imagePartFromWireSource(ref, detail)
	return err
}

// InspectStrictResponsesMediaTop applies the original same-protocol Responses
// image grammar during the ordinary parsed media walk over an already decoded
// top-level object, so it adds no extra body parse.
func InspectStrictResponsesMediaTop(top map[string]json.RawMessage) (MediaSummary, error) {
	var sealedReasoning bool
	return inspectResponsesMedia(object(top), &sealedReasoning, true)
}

// InspectStrictMessagesMediaTop applies the original same-wire Messages
// document guard over an already decoded top-level object, so it adds no extra
// body parse.
func InspectStrictMessagesMediaTop(top map[string]json.RawMessage) (MediaSummary, error) {
	return inspectAnthropicMedia(object(top), true)
}

func validateStrictImageWireSource(ref, detail string) error {
	if strings.HasPrefix(ref, "data:") {
		if detail != "" && !validImageDetail(detail) {
			return unsupportedf("image detail is not supported")
		}
		mediaType, data, err := parseStrictImageDataURL(ref)
		if err != nil {
			return err
		}
		return validateInlineImageStrict(mediaType, data)
	}
	if detail != "" && !validImageDetail(detail) {
		return unsupportedf("image detail is not supported")
	}
	return validateMediaReference(ref)
}

func parseStrictImageDataURL(raw string) (string, string, error) {
	rest, ok := strings.CutPrefix(raw, "data:")
	if !ok {
		return "", "", invalidf("image data URL is not recognized")
	}
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", invalidf("image data URL has no payload")
	}
	meta, payload := rest[:comma], rest[comma+1:]
	switch meta {
	case "image/jpeg;base64":
		return imageJPEG, payload, nil
	case "image/png;base64":
		return imagePNG, payload, nil
	case "image/webp;base64":
		return imageWebP, payload, nil
	}
	return "", "", unsupportedf("image data URL media type or encoding is not supported")
}

func validateInlineImageStrict(mediaType, data string) error {
	need := 0
	switch mediaType {
	case imageJPEG:
		need = 3
	case imagePNG:
		need = len(pngSignature)
	case imageWebP:
		need = 12
	default:
		return unsupportedf("image media type is not supported")
	}
	if strings.HasPrefix(data, "data:") {
		return unsupportedf("inline image data must be bare base64")
	}
	header, err := decodeBase64Prefix(data, need)
	if err != nil {
		return err
	}
	switch mediaType {
	case imageJPEG:
		if len(header) < 3 || header[0] != 0xff || header[1] != 0xd8 || header[2] != 0xff {
			return invalidf("image data does not match its media type")
		}
	case imagePNG:
		if len(header) < len(pngSignature) || !bytes.Equal(header[:len(pngSignature)], pngSignature) {
			return invalidf("image data does not match its media type")
		}
	case imageWebP:
		if len(header) < 12 || string(header[:4]) != "RIFF" || string(header[8:12]) != "WEBP" {
			return invalidf("image data does not match its media type")
		}
	}
	return nil
}

func inspectResponsesOutput(item object) (MediaSummary, error) {
	rawOutput, ok := item.get("output")
	if !ok || firstByte(rawOutput) != '[' {
		return MediaSummary{}, nil
	}
	return inspectResponsesContent(rawOutput, false, false)
}

func inspectAnthropicMedia(top object, strict bool) (MediaSummary, error) {
	var summary MediaSummary
	if rawSystem, ok := top.get("system"); ok {
		n, err := inspectAnthropicContent(rawSystem, false, strict)
		if err != nil {
			return MediaSummary{}, err
		}
		summary.add(n)
	}
	rawMessages, ok := top.get("messages")
	if !ok {
		return summary, nil
	}
	messages, err := decodeArray(rawMessages, "messages")
	if err != nil {
		return MediaSummary{}, err
	}
	for _, rawMessage := range messages {
		message, err := decodeObject(rawMessage, "message")
		if err != nil {
			return MediaSummary{}, err
		}
		role, err := message.str("role", "message role")
		if err != nil {
			return MediaSummary{}, err
		}
		content, ok := message.get("content")
		if !ok {
			continue
		}
		n, err := inspectAnthropicContent(content, role == "user", strict)
		if err != nil {
			return MediaSummary{}, err
		}
		summary.add(n)
	}
	return summary, nil
}

func inspectAnthropicContent(raw json.RawMessage, user bool, strict bool) (MediaSummary, error) {
	if firstByte(raw) != '[' {
		return MediaSummary{}, nil
	}
	blocks, err := decodeArray(raw, "content")
	if err != nil {
		return MediaSummary{}, err
	}
	var summary MediaSummary
	for _, rawBlock := range blocks {
		block, err := decodeObject(rawBlock, "content block")
		if err != nil {
			return MediaSummary{}, err
		}
		kind, err := block.requiredStr("type", "content block type")
		if err != nil {
			return MediaSummary{}, err
		}
		switch kind {
		case "image":
			if !user {
				return MediaSummary{}, unsupportedf("image content is only supported in a user message")
			}
			if err := inspectAnthropicImageBlock(block); err != nil {
				return MediaSummary{}, err
			}
			summary.Images++
		case "document":
			if !user {
				return MediaSummary{}, unsupportedf("document content is only supported in a user message")
			}
			if err := inspectAnthropicDocumentBlock(block, strict); err != nil {
				return MediaSummary{}, err
			}
			summary.Documents++
		case "tool_result":
			if err := inspectAnthropicToolResult(block); err != nil {
				return MediaSummary{}, err
			}
		case "file", "audio", "video":
			return MediaSummary{}, unsupportedf("media content type is not supported")
		}
	}
	return summary, nil
}

func inspectAnthropicToolResult(block object) error {
	rawContent, ok := block.get("content")
	if !ok || firstByte(rawContent) != '[' {
		return nil
	}
	items, err := decodeArray(rawContent, "tool result content")
	if err != nil {
		return err
	}
	for _, rawItem := range items {
		item, err := decodeObject(rawItem, "tool result content block")
		if err != nil {
			return err
		}
		kind, err := item.requiredStr("type", "content block type")
		if err != nil {
			return err
		}
		switch kind {
		case "image", "document", "file", "audio", "video":
			return unsupportedf("media content in a tool result is not supported")
		}
	}
	return nil
}

func inspectAnthropicImageBlock(block object) error {
	rawSource, ok := block.get("source")
	if !ok {
		return invalidf("image block source is required")
	}
	source, err := decodeObject(rawSource, "image source")
	if err != nil {
		return err
	}
	kind, err := source.requiredStr("type", "image source type")
	if err != nil {
		return err
	}
	switch kind {
	case "base64":
		mediaType, err := source.requiredStr("media_type", "image media type")
		if err != nil {
			return err
		}
		data, err := source.requiredStr("data", "image data")
		if err != nil {
			return err
		}
		mediaType, err = canonicalImageMediaType(mediaType, data)
		if err != nil {
			return err
		}
		return ValidateImagePart(Part{Kind: PartImage, MediaType: mediaType, Data: data})
	case "url":
		ref, err := source.requiredStr("url", "image URL")
		if err != nil {
			return err
		}
		return ValidateImagePart(Part{Kind: PartImage, URL: ref})
	}
	return unsupportedf("image source type is not supported")
}

func inspectGeminiMedia(top object) (MediaSummary, error) {
	var summary MediaSummary
	if rawSystem, ok := top.get("systemInstruction"); ok {
		system, err := decodeObject(rawSystem, "systemInstruction")
		if err != nil {
			return MediaSummary{}, err
		}
		n, err := inspectGeminiParts(system, false)
		if err != nil {
			return MediaSummary{}, err
		}
		summary.add(n)
	}
	rawContents, ok := top.get("contents")
	if !ok {
		return summary, nil
	}
	contents, err := decodeArray(rawContents, "contents")
	if err != nil {
		return MediaSummary{}, err
	}
	for _, rawContent := range contents {
		content, err := decodeObject(rawContent, "content")
		if err != nil {
			return MediaSummary{}, err
		}
		role, err := content.str("role", "content role")
		if err != nil {
			return MediaSummary{}, err
		}
		n, err := inspectGeminiParts(content, role == "user" || role == "")
		if err != nil {
			return MediaSummary{}, err
		}
		summary.add(n)
	}
	return summary, nil
}

func inspectGeminiParts(content object, user bool) (MediaSummary, error) {
	rawParts, ok := content.get("parts")
	if !ok {
		return MediaSummary{}, nil
	}
	items, err := decodeArray(rawParts, "parts")
	if err != nil {
		return MediaSummary{}, err
	}
	var summary MediaSummary
	for _, rawPart := range items {
		part, err := decodeObject(rawPart, "part")
		if err != nil {
			return MediaSummary{}, err
		}
		if part.has("inlineData") {
			if !user {
				return MediaSummary{}, unsupportedf("media content is only supported in a user turn")
			}
			n, err := inspectGeminiInlineData(part)
			if err != nil {
				return MediaSummary{}, err
			}
			summary.add(n)
			continue
		}
		if part.has("videoMetadata") {
			return MediaSummary{}, unsupportedf("video metadata requires inline video")
		}
		if part.has("fileData") {
			return MediaSummary{}, unsupportedf("file data is not supported")
		}
		if rawResult, ok := part.get("functionResponse"); ok {
			result, err := decodeObject(rawResult, "functionResponse")
			if err != nil {
				return MediaSummary{}, err
			}
			n, err := inspectGeminiParts(result, false)
			if err != nil {
				return MediaSummary{}, err
			}
			summary.add(n)
		}
	}
	return summary, nil
}

func inspectGeminiInlineData(part object) (MediaSummary, error) {
	if len(restOf(part, "inlineData", "videoMetadata")) > 0 {
		return MediaSummary{}, unsupportedf("media part contains an unsupported field")
	}
	rawData, ok := part.get("inlineData")
	if !ok {
		return MediaSummary{}, unsupportedf("media part has no inline data")
	}
	inline, err := decodeObject(rawData, "inlineData")
	if err != nil {
		return MediaSummary{}, err
	}
	if len(restOf(inline, "mimeType", "data")) > 0 {
		return MediaSummary{}, unsupportedf("inline data contains an unsupported field")
	}
	mediaType, err := inline.requiredStr("mimeType", "inline data mimeType")
	if err != nil {
		return MediaSummary{}, err
	}
	data, err := inline.requiredStr("data", "inline data")
	if err != nil {
		return MediaSummary{}, err
	}
	if mediaType == documentPDF {
		if part.has("videoMetadata") {
			return MediaSummary{}, unsupportedf("video metadata requires inline video")
		}
		document := &DocumentInput{MediaType: mediaType, Data: data}
		if err := ValidateDocumentPart(Part{Kind: PartDocument, Document: document}); err != nil {
			return MediaSummary{}, err
		}
		return MediaSummary{Documents: 1}, nil
	}
	if mediaType == audioWAV || mediaType == audioMP3 || mediaType == audioMPEG {
		if part.has("videoMetadata") {
			return MediaSummary{}, unsupportedf("video metadata requires inline video")
		}
		audio := &AudioInput{MediaType: mediaType, Data: data}
		if err := ValidateAudioPart(Part{Kind: PartAudio, Audio: audio}); err != nil {
			return MediaSummary{}, err
		}
		return MediaSummary{Audio: 1}, nil
	}
	if mediaType == videoMP4 {
		if _, err := geminiVideoInput(part, mediaType, data); err != nil {
			return MediaSummary{}, err
		}
		return MediaSummary{Video: 1}, nil
	}
	if part.has("videoMetadata") {
		return MediaSummary{}, unsupportedf("video metadata requires inline video")
	}
	if strings.HasPrefix(mediaType, "audio/") {
		return MediaSummary{}, unsupportedf("audio media type is not supported")
	}
	if strings.HasPrefix(mediaType, "video/") {
		return MediaSummary{}, unsupportedf("video media type is not supported")
	}
	// Gemini's documented inline image set stays JPEG/PNG/WebP.
	if mediaType == imageGIF || mediaType == "image/jpg" {
		return MediaSummary{}, unsupportedf("image media type is not supported")
	}
	if err := ValidateImagePart(Part{Kind: PartImage, MediaType: mediaType, Data: data}); err != nil {
		return MediaSummary{}, err
	}
	return MediaSummary{Images: 1}, nil
}

func inspectOllamaMedia(top object) (MediaSummary, error) {
	rawMessages, ok := top.get("messages")
	if !ok {
		return MediaSummary{}, nil
	}
	messages, err := decodeArray(rawMessages, "messages")
	if err != nil {
		return MediaSummary{}, err
	}
	for _, rawMessage := range messages {
		message, err := decodeObject(rawMessage, "message")
		if err != nil {
			return MediaSummary{}, err
		}
		if !message.has("images") {
			continue
		}
		rawImages, ok := message.get("images")
		if !ok {
			continue
		}
		images, err := decodeArray(rawImages, "images")
		if err != nil {
			return MediaSummary{}, err
		}
		if len(images) > 0 {
			return MediaSummary{}, unsupportedf("multimodal content cannot be converted")
		}
	}
	return MediaSummary{}, nil
}
