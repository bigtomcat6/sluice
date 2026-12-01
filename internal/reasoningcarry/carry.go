// Package reasoningcarry owns the Router's private records for sealed
// Responses reasoning that a Chat Completions client cannot hold. Each record
// is keyed by a replacement tool-call id the Router hands to the client, and
// holds only the original call id, sealed reasoning items, their order, the
// assistant-message phase, the session chain, the public model route and the
// issuing target. No message text, tool arguments or credential value is
// stored.
package reasoningcarry

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"strings"
	"time"

	"sluice/internal/credentials"
)

const (
	// Prefix marks a Router-owned replacement tool-call id. It is deliberately
	// not a plausible upstream call id.
	Prefix = "mrrc_"

	// randomBytes is the 128-bit minimum the task requires.
	randomBytes = 16
	// checksumBytes is truncated to three base32 characters (15 bits).
	checksumBytes = 2

	maxIDBytes = 40

	// DirName is the private directory inside the Router state directory. It
	// is separate from router.db so no schema migration is involved.
	DirName = "reasoning-carry"

	// MaxRecordBytes bounds one record file.
	MaxRecordBytes = 1 << 20

	// MaxItems bounds the reasoning items one record may carry.
	MaxItems = 64

	Retention = 90 * 24 * time.Hour
)

var encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// Issuer is the exact target that produced the sealed reasoning. Restoration is
// allowed only when every field still matches the selected route.
type Issuer struct {
	ProviderID   string          `json:"provider_id"`
	Protocol     string          `json:"protocol"`
	CanonicalURL string          `json:"canonical_url"`
	WireModel    string          `json:"wire_model"`
	Credential   credentials.Ref `json:"credential"`
}

// Item is one sealed reasoning item in its upstream order.
type Item struct {
	ID         string `json:"id,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Ciphertext string `json:"ciphertext"`
}

// Phase is shared turn metadata, indexed by the call position of the text.
type Phase struct {
	Value string `json:"value,omitempty"`
	Set   bool   `json:"set,omitempty"`
	Null  bool   `json:"null,omitempty"`
}

// Record is one replacement id's restore material.
type Record struct {
	Version     int    `json:"version"`
	Replacement string `json:"replacement"`
	Original    string `json:"original"`
	// Chain is the installation-keyed session HMAC the turn belongs to. A
	// different chain can never restore this ciphertext.
	Chain string `json:"chain"`
	// Model is the client-validated public Chat model that issued the turn. A
	// different model on the same chain is an explicit client route change.
	Model      string `json:"model"`
	Endpoint   string `json:"endpoint"`
	Round      string `json:"round"`
	BeforeCall int    `json:"before_call"`
	HasText    bool   `json:"has_text,omitempty"`
	Phase      string `json:"phase,omitempty"`
	HasPhase   bool   `json:"has_phase,omitempty"`
	PhaseNull  bool   `json:"phase_null,omitempty"`
	Items      []Item `json:"items"`
	Issuer     Issuer `json:"issuer"`
}

// NewID returns a bounded replacement id: fixed prefix, 128 random bits encoded
// without padding, then a checksum over the random part. Only [A-Za-z0-9_] is
// used.
func NewID() (string, error) {
	random := make([]byte, randomBytes)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	payload := strings.ToLower(encoding.EncodeToString(random))
	sum := sha256.Sum256([]byte(payload))
	checksum := strings.ToLower(encoding.EncodeToString(sum[:checksumBytes]))[:3]
	return Prefix + payload + checksum, nil
}

// ValidID reports whether id is a well-formed replacement id. A prefixed id
// that fails this check is truncated or corrupted and must fail closed rather
// than reach an upstream as an ordinary tool id.
func ValidID(id string) bool {
	if !strings.HasPrefix(id, Prefix) || len(id) > maxIDBytes {
		return false
	}
	rest := id[len(Prefix):]
	if len(rest) < 3 {
		return false
	}
	payload, checksum := rest[:len(rest)-3], rest[len(rest)-3:]
	if len(payload) != encodedLen(randomBytes) {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	sum := sha256.Sum256([]byte(payload))
	want := strings.ToLower(encoding.EncodeToString(sum[:checksumBytes]))[:3]
	return checksum == want
}

// HasPrefix reports whether id is Router-owned at all, valid or not.
func HasPrefix(id string) bool { return strings.HasPrefix(id, Prefix) }

const maxPayloadBytes = 64

func encodedLen(n int) int { return (n*8 + 4) / 5 }

func init() {
	if encodedLen(randomBytes) > maxPayloadBytes {
		panic("reasoningcarry: payload bound is too small")
	}
}
