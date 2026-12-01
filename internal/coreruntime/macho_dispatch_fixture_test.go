//go:build lifecyclefixture

package coreruntime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// Deliberately no real binary, inspector, socket or child entry in this test.
func TestFixtureSignedRootlessDigestUnsupported(t *testing.T) {
	raw := make([]byte, 48)
	binary.LittleEndian.PutUint32(raw, machMagic64)
	binary.LittleEndian.PutUint32(raw[16:], 1)
	binary.LittleEndian.PutUint32(raw[20:], 16)
	binary.LittleEndian.PutUint32(raw[32:], lcCodeSignature)
	binary.LittleEndian.PutUint32(raw[36:], 16)
	_, err := CodeSHA256(bytes.NewReader(raw))
	var stage *StageError
	if !errors.As(err, &stage) || stage.Code != CodeRuntimeUnsupported {
		t.Fatalf("rootless fixture signed digest=%v", err)
	}
}
