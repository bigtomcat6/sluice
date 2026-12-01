// Package jsonstrict scans raw JSON for duplicate object keys at every nesting
// level before any other component decodes it.
//
// Two components must agree on what a key is: encoding/json keeps the last
// duplicate key when it decodes into a map, so an attacker can smuggle a second
// value past a check that only inspects the root object. CheckNoDuplicateKeys
// walks the document itself, tracking a fresh key set per object, so a
// duplicate anywhere in the document fails closed.
//
// The walk is bounded on three axes: container nesting depth (shared with the
// router's config.MaxJSONDepth contract), the aggregate number of object members
// and the aggregate number of tokens. The scanner enforces the nesting bound
// itself, so an 8 MiB body of open delimiters cannot recurse millions of frames
// and exhaust the stack.
//
// Only object keys are decoded into strings for comparison; values are
// validated in place. Key identity follows the Go 1.25 encoding/json rules:
// unpaired Unicode surrogates and invalid UTF-8 bytes both decode to U+FFFD.
// The duplicate error never carries the decoded key text: an arbitrary key may
// contain sensitive user content.
package jsonstrict

import "errors"

// ErrDuplicateKey reports that one JSON object contained the same decoded key
// more than once. It is a fixed sentinel with no input-derived text.
var ErrDuplicateKey = errors.New("duplicate JSON object key")

// ErrTooDeep reports that the document nested past the shared JSON depth limit.
// It is exported so the gateway can map it to its stable json_depth_exceeded
// category instead of generic invalid JSON.
var ErrTooDeep = errors.New("json exceeds the maximum nesting depth")

// ErrTooLarge reports that the document exceeded the aggregate member or token
// budget. The budgets are fixed at the values sized for an 8 MiB body; a larger
// request body that carries more structure than those budgets allow is refused,
// never given a bigger scan.
var ErrTooLarge = errors.New("json exceeds the structural scan budget")

// errTrailingValue reports that bytes remained after the first complete JSON
// value. It is fixed so a trailing fragment can never be echoed.
var errTrailingValue = errors.New("json contains data after the first value")

// errSyntax reports malformed JSON without quoting any input byte.
var errSyntax = errors.New("invalid JSON")

const (
	// Config aliases these fixed limits so this scanner stays dependency-neutral.
	MaxDepth = 64
	// MaxBytes is the structural budget's reference size: the 8 MiB JSON body
	// of the original contract. Request bodies may now be much larger, so this
	// is deliberately NOT the request size bound; the member and token budgets
	// below stay at the values that were accurate for an 8 MiB body and are
	// not scaled with MaxRequestBodyBytes.
	MaxBytes = 8 << 20
	// maxScanMembers bounds the total number of object members in a document. A
	// member occupies at least four bytes ("":0), so four bytes per member was a
	// covering budget for the original 8 MiB body while still bounding the
	// summed key-set allocation. It stays fixed when the raw request bound grows.
	maxScanMembers = MaxBytes / 4

	// maxScanTokens bounds the total number of tokens. Every token occupies at
	// least one byte, so this covered any body within the original 8 MiB bound.
	// It stays fixed when the raw request bound grows.
	maxScanTokens = MaxBytes
)

// scanLimits is the explicit bound set for one scan. Production uses
// defaultScanLimits; tests inject small limits to exercise the boundaries
// without allocating a maximum-size body.
type scanLimits struct {
	depth   int
	members int
	tokens  int
}

// defaultScanLimits ties the scanner to the router's fixed structural contract:
// the JSON depth contract is config.MaxJSONDepth, and the member/token budgets
// are the exact values sized for an 8 MiB body. Enlarging the request size
// bound never enlarges this scan.
var defaultScanLimits = scanLimits{
	depth:   MaxDepth,
	members: maxScanMembers,
	tokens:  maxScanTokens,
}

// CheckNoDuplicateKeys scans raw for duplicate object keys at every nesting
// level using the production limits. It validates JSON syntax and strings
// without converting numbers through a float. A non-nil error is returned for
// malformed JSON, for any value after the first complete one, or for a document
// that exceeds the fixed depth, member or token budget; errors.Is distinguishes
// ErrDuplicateKey, ErrTooDeep and ErrTooLarge. The aggregate budgets do not grow
// with a larger request size bound.
func CheckNoDuplicateKeys(raw []byte) error {
	return checkNoDuplicateKeys(raw, defaultScanLimits)
}

// checkNoDuplicateKeys is the per-call seam so tests can supply small limits.
func checkNoDuplicateKeys(raw []byte, limits scanLimits) error {
	scanner := byteScanner{raw: raw, limits: limits}
	if err := scanner.value(1); err != nil {
		return err
	}
	// The trailing probe is not a structural token and is not charged to the
	// budget, so a document whose token count is exactly the budget still passes.
	scanner.skipSpace()
	if scanner.pos < len(raw) {
		return errTrailingValue
	}
	return nil
}
