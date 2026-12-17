package protocol

import (
	"strings"
	"unicode/utf8"
)

// Document media types this package names directly. Codecs still apply their
// own protocol scope; for example Chat accepts only PDF and Anthropic admits
// raw text only as text/plain.
const (
	documentPDF  = "application/pdf"
	documentText = "text/plain"
)

// DocumentInput is one user document in the shared representation. It names
// exactly one source:
//
//   - inline bytes: nonempty Data with MediaType, where Data is canonical bare
//     base64 (a data URL is a wire form only)
//   - explicit plain text: nonempty Data with MediaType text/plain, where Data
//     is the text itself rather than base64
//   - an ordinary URL: nonempty URL (absolute HTTPS, kept byte for byte)
//
// Filename, Title, Context and Detail are optional audited metadata. Detail is
// the PDF page-image detail and is empty or auto/low/high. CitationsEnabled is
// nil when the source omitted citations and false when it explicitly disabled
// them; true is not representable and is refused rather than normalized to
// false. There is deliberately no bare file ID, provider URI or arbitrary raw
// field.
type DocumentInput struct {
	MediaType string
	Data      string
	URL       string
	Filename  string
	Title     string
	Context   string
	Detail    string

	CitationsEnabled *bool
}

// ValidateDocumentPart checks one shared-representation document. It rejects
// document fields on the outer Part, more than one source, missing source
// fields, unsupported media types, bytes that disagree with the PDF signature,
// any enabled citation, and metadata that the source could not express.
func ValidateDocumentPart(p Part) error {
	if p.Kind != PartDocument {
		return invalidf("part is not a document")
	}
	if p.Text != "" || p.ID != "" || p.Name != "" || len(p.Args) > 0 || p.ArgsText != "" ||
		p.CallID != "" || len(p.Content) > 0 || p.IsError || p.Signature != "" ||
		p.Opaque != "" || p.Origin != "" || p.MediaType != "" || p.Data != "" ||
		p.URL != "" || p.Detail != "" || p.Audio != nil || p.Video != nil {
		return unsupportedf("document part carries an unsupported field")
	}
	if p.Document == nil {
		return invalidf("document part has no document")
	}
	return validateDocumentInput(*p.Document)
}

func validateDocumentInput(d DocumentInput) error {
	if d.URL != "" {
		if d.Data != "" || d.MediaType != "" {
			return invalidf("document names more than one source")
		}
		if err := validateDocumentReference(d.URL); err != nil {
			return err
		}
	} else {
		if d.Data == "" || d.MediaType == "" {
			return invalidf("document must name a URL or inline data with a media type")
		}
		if err := validateDocumentMediaType(d.MediaType); err != nil {
			return err
		}
		if err := validateInlineDocument(d.MediaType, d.Data); err != nil {
			return err
		}
	}
	if err := validateDocumentFilename(d.Filename); err != nil {
		return err
	}
	if err := validateDocumentText("title", d.Title); err != nil {
		return err
	}
	if err := validateDocumentText("context", d.Context); err != nil {
		return err
	}
	if d.Detail != "" {
		if !validImageDetail(d.Detail) {
			return unsupportedf("document detail is not supported")
		}
		if d.URL == "" && d.MediaType != documentPDF {
			return unsupportedf("document detail applies only to PDF")
		}
	}
	if d.CitationsEnabled != nil {
		if *d.CitationsEnabled {
			// Inline PDF and plain-text documents may carry enabled citations
			// across Chat or Responses; the decoder keeps the flag so those
			// targets can ignore it. Same-wire Messages and every other
			// media/target keep the old refusal.
			if d.URL != "" || (d.MediaType != documentPDF && d.MediaType != documentText) {
				return unsupportedf("document citations cannot be enabled")
			}
		} else if d.URL == "" && d.MediaType != documentPDF && d.MediaType != documentText {
			return unsupportedf("document citations are not supported for this media type")
		}
	}
	return nil
}

// validateDocumentReference keeps only an ordinary absolute HTTPS URL. It never
// normalizes, decodes or fetches the string, and refuses every provider Files
// resource address rather than treating it as a public document URL.
func validateDocumentReference(ref string) error {
	return validateMediaReference(ref)
}

// validateDocumentMediaType accepts a strict lowercase type/subtype token and
// refuses the other media families. It does not enumerate every protocol's
// accepted document MIME list; codecs enforce their narrower scope.
func validateDocumentMediaType(mediaType string) error {
	typ, sub, ok := strings.Cut(mediaType, "/")
	if !ok || typ == "" || sub == "" || strings.Contains(sub, "/") {
		return invalidf("document media type is not valid")
	}
	if !documentMediaToken(typ) || !documentMediaToken(sub) {
		return invalidf("document media type is not valid")
	}
	switch typ {
	case "image", "audio", "video":
		return unsupportedf("document media type is not supported")
	}
	return nil
}

func documentMediaToken(token string) bool {
	for i := 0; i < len(token); i++ {
		c := token[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '!', c == '#', c == '$', c == '&', c == '^', c == '_', c == '.', c == '+', c == '-':
		default:
			return false
		}
	}
	return token != ""
}

// validateInlineDocument checks the canonical inline form. Plain text keeps
// raw text; every other media type is bare padded base64. A PDF must begin with
// the PDF signature. The bytes are never parsed as a page or Office document.
func validateInlineDocument(mediaType, data string) error {
	if data == "" {
		return invalidf("inline document data is empty")
	}
	if mediaType == documentText {
		if !utf8.ValidString(data) {
			return invalidf("inline document text is not valid UTF-8")
		}
		if strings.ContainsRune(data, '\x00') {
			return invalidf("inline document text contains a null character")
		}
		return nil
	}
	if strings.HasPrefix(data, "data:") {
		return unsupportedf("inline document data must be bare base64")
	}
	need := 1
	if mediaType == documentPDF {
		need = len(pdfSignature)
	}
	header, err := decodeBase64Prefix(data, need)
	if err != nil {
		return err
	}
	if mediaType == documentPDF {
		if !strings.HasPrefix(string(header), pdfSignature) {
			return invalidf("document data does not match its media type")
		}
	}
	return nil
}

const pdfSignature = "%PDF-"

func validateDocumentFilename(name string) error {
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return invalidf("document filename contains a control character")
		}
	}
	return nil
}

func validateDocumentText(field, value string) error {
	if strings.ContainsRune(value, '\x00') {
		return invalidf("document %s contains a null character", field)
	}
	return nil
}

// documentPartFromWireSource maps one data URL or bare PDF base64 to exactly
// one IR source. A data URL is unwrapped without re-encoding; text/plain is
// decoded to raw text because that is the IR's explicit text form.
func documentPartFromWireSource(ref, filename string, detail string, allowBarePDF bool) (DocumentInput, error) {
	var d DocumentInput
	d.Filename, d.Detail = filename, detail
	if strings.HasPrefix(ref, "data:") {
		mediaType, data, err := parseDocumentDataURL(ref)
		if err != nil {
			return DocumentInput{}, err
		}
		if mediaType == documentText {
			raw, err := decodeBase64Prefix(data, len(data))
			if err != nil {
				return DocumentInput{}, err
			}
			d.MediaType, d.Data = mediaType, string(raw)
		} else {
			d.MediaType, d.Data = mediaType, data
		}
	} else if allowBarePDF {
		// A bare Chat file_data string carries PDF bytes only. Every other
		// protocol form names its media type in a data URL first.
		d.MediaType, d.Data = documentPDF, ref
	} else {
		return DocumentInput{}, invalidf("document data URL is not recognized")
	}
	if err := validateDocumentInput(d); err != nil {
		return DocumentInput{}, err
	}
	return d, nil
}

// parseDocumentDataURL accepts only data:<document-media-type>;base64,<payload>.
// A charset, another encoding or a non-document media type is refused.
func parseDocumentDataURL(raw string) (string, string, error) {
	rest, ok := strings.CutPrefix(raw, "data:")
	if !ok {
		return "", "", invalidf("document data URL is not recognized")
	}
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", invalidf("document data URL has no payload")
	}
	meta, payload := rest[:comma], rest[comma+1:]
	if !strings.HasSuffix(meta, ";base64") {
		return "", "", unsupportedf("document data URL encoding is not supported")
	}
	mediaType := strings.TrimSuffix(meta, ";base64")
	if err := validateDocumentMediaType(mediaType); err != nil {
		return "", "", err
	}
	return mediaType, payload, nil
}

// inspectChatDocumentPart validates Chat's user file content part. Chat admits
// only inline PDF bytes. Unknown siblings are stripped at the request
// boundary; this inspector reads only the source members it owns.
func inspectChatDocumentPart(item object) error {
	_, _, _, err := chatDocumentInput(item)
	return err
}

func chatDocumentInput(item object) (object, string, DocumentInput, error) {
	// Unknown siblings were already removed by the request boundary. Known
	// source alternatives this wire cannot carry stay typed refusals.
	rawFile, ok := item.get("file")
	if !ok {
		return nil, "", DocumentInput{}, invalidf("document content part source is required")
	}
	file, err := decodeObject(rawFile, "file")
	if err != nil {
		return nil, "", DocumentInput{}, err
	}
	filename, err := documentWireString(file, "filename", "file filename", false)
	if err != nil {
		return nil, "", DocumentInput{}, err
	}
	ref, err := documentWireString(file, "file_data", "file data", true)
	if err != nil {
		return nil, "", DocumentInput{}, err
	}
	document, err := documentPartFromWireSource(ref, filename, "", true)
	if err != nil {
		return nil, "", DocumentInput{}, err
	}
	if document.MediaType != documentPDF && document.MediaType != documentText {
		return nil, "", DocumentInput{}, unsupportedf("Chat file only supports PDF or text/plain")
	}
	return file, ref, document, nil
}

// inspectResponsesDocumentPart validates one input_file item. Exactly one of
// file_data and file_url is allowed; file_id is not a first-release source.
// Inline data must be a data URL so the media type is explicit.
func inspectResponsesDocumentPart(item object) error {
	if _, exists := item["file_id"]; exists {
		return unsupportedf("document file sources cannot be converted")
	}
	_, hasData := item["file_data"]
	_, hasURL := item["file_url"]
	if hasData && hasURL {
		return invalidf("document content part names more than one source")
	}
	if !hasData && !hasURL {
		return invalidf("document content part source is required")
	}
	filename, err := documentWireString(item, "filename", "file filename", false)
	if err != nil {
		return err
	}
	detail, err := documentWireDetail(item)
	if err != nil {
		return err
	}
	if hasData {
		ref, err := documentWireString(item, "file_data", "file data", true)
		if err != nil {
			return err
		}
		document, err := documentPartFromWireSource(ref, filename, detail, false)
		if err != nil {
			return err
		}
		if document.MediaType != documentPDF && document.Detail != "" {
			return unsupportedf("document detail applies only to PDF")
		}
		return ValidateDocumentPart(Part{Kind: PartDocument, Document: &document})
	}
	ref, err := documentWireString(item, "file_url", "file URL", true)
	if err != nil {
		return err
	}
	document := DocumentInput{URL: ref, Filename: filename, Detail: detail}
	return ValidateDocumentPart(Part{Kind: PartDocument, Document: &document})
}

// inspectAnthropicDocumentBlock validates one user document block. Anthropic's
// PDF base64/url forms and its explicit text/plain form are admitted here;
// file IDs, container uploads and enabled citations are not. Unknown siblings
// were already removed by the request boundary.
func inspectAnthropicDocumentBlock(block object, strict bool) error {
	title, err := documentWireString(block, "title", "document title", false)
	if err != nil {
		return err
	}
	contextText, err := documentWireString(block, "context", "document context", false)
	if err != nil {
		return err
	}
	citations, err := documentCitations(block)
	if err != nil {
		return err
	}
	if strict && citations != nil && *citations {
		return unsupportedf("document citations cannot be enabled")
	}
	rawSource, ok := block.get("source")
	if !ok {
		return invalidf("document block source is required")
	}
	source, err := decodeObject(rawSource, "document source")
	if err != nil {
		return err
	}
	kind, err := source.requiredStr("type", "document source type")
	if err != nil {
		return err
	}
	var document DocumentInput
	switch kind {
	case "base64":
		mediaType, err := documentWireString(source, "media_type", "document media type", true)
		if err != nil {
			return err
		}
		if mediaType != documentPDF {
			return unsupportedf("document base64 source only supports PDF")
		}
		data, err := documentWireString(source, "data", "document data", true)
		if err != nil {
			return err
		}
		document = DocumentInput{MediaType: mediaType, Data: data}
	case "text":
		mediaType, err := documentWireString(source, "media_type", "document media type", true)
		if err != nil {
			return err
		}
		if mediaType != documentText {
			return unsupportedf("document text source only supports text/plain")
		}
		data, err := documentWireString(source, "data", "document text", true)
		if err != nil {
			return err
		}
		document = DocumentInput{MediaType: mediaType, Data: data}
	case "url":
		ref, err := documentWireString(source, "url", "document URL", true)
		if err != nil {
			return err
		}
		document = DocumentInput{URL: ref}
	default:
		return unsupportedf("document source type is not supported")
	}
	document.Title, document.Context, document.CitationsEnabled = title, contextText, citations
	return ValidateDocumentPart(Part{Kind: PartDocument, Document: &document})
}

// documentCitations admits the omitted form or a well-formed
// {"enabled":bool}. Enabled is kept for the caller: only an inline PDF may
// drop it when converting to Chat or Responses, while same-wire Messages and
// every other media/target keep the old refusal.
func documentCitations(block object) (*bool, error) {
	raw, present := block["citations"]
	if !present {
		return nil, nil
	}
	if isNull(raw) {
		return nil, unsupportedf("document citations cannot be null")
	}
	citations, err := decodeObject(raw, "document citations")
	if err != nil {
		return nil, err
	}
	rawEnabled, present := citations["enabled"]
	if !present {
		return nil, invalidf("document citations require enabled")
	}
	if isNull(rawEnabled) {
		return nil, unsupportedf("document citations enabled cannot be null")
	}
	enabled, err := decodeBool(rawEnabled, "document citations enabled")
	if err != nil {
		return nil, err
	}
	return &enabled, nil
}

// documentWireString reads a present member strictly. Explicit null and an
// explicit empty string are refused when the field is present; absence is only
// allowed for optional metadata.
func documentWireString(o object, key, what string, required bool) (string, error) {
	raw, present := o[key]
	if !present {
		if required {
			return "", invalidf("%s is required", what)
		}
		return "", nil
	}
	if isNull(raw) {
		return "", unsupportedf("%s cannot be null", what)
	}
	value, err := decodeString(raw, what)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", invalidf("%s must not be empty", what)
	}
	return value, nil
}

func documentWireDetail(o object) (string, error) {
	raw, present := o["detail"]
	if !present {
		return "", nil
	}
	if isNull(raw) {
		return "", unsupportedf("document detail cannot be null")
	}
	detail, err := decodeString(raw, "document detail")
	if err != nil {
		return "", err
	}
	if !validImageDetail(detail) {
		return "", unsupportedf("document detail is not supported")
	}
	return detail, nil
}
