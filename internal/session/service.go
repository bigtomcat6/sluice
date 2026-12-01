package session

import (
	"crypto/rand"
	"encoding/hex"
)

// maxSessionStates is the fixed in-memory keyed-state capacity.
const maxSessionStates = 10_000

// randomRequestID returns a cryptographically random local request identity.
func randomRequestID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
