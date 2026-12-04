package pii

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guardort"
)

// The experimental FP16 CoreML path is an explicit operator opt-in. These are
// the publisher's exact pinned bytes for the official static-512 FP16 model;
// the path itself is only a local source and is never launched.
const (
	guardFP16ModelName   = "model_fp16_static512.onnx"
	guardFP16ModelBytes  = 73_945_956
	guardFP16ModelSHA256 = "ade35d3d5dbec10860d3cea5b25ad0facb27fa59c0e6547d91598afaa0012af6"
)

// errGuardFP16Artifact is a fixed local-artifact refusal. It never carries the
// operator's path or file contents.
var errGuardFP16Artifact = errors.New("guard: fp16 model unavailable")

// guardFP16Config is one startup opt-in. Its size and digest are immutable, so
// even a synthetic test cannot widen the accepted bytes.
type guardFP16Config struct {
	path string
	size int64
	sha  string
}

// newGuardFP16Config accepts only an absolute local path. A relative or empty
// value disables the trial instead of failing Core startup.
func newGuardFP16Config(path string) *guardFP16Config {
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return nil
	}
	return &guardFP16Config{path: filepath.Clean(path), size: guardFP16ModelBytes, sha: guardFP16ModelSHA256}
}

// guardFP16Identity is the additive actual identity of a successful FP16
// session. The public engine spelling stays "ort"; only the model digest and
// helper pair describe the bytes that actually produced the result. The frozen
// policy identity is never rewritten.
func guardFP16Identity(base privacy.ModelIdentity) privacy.ModelIdentity {
	out := base
	out.ModelSHA256 = guardFP16ModelSHA256
	out.HelperArchiveSHA256 = guardort.ManifestDigest()
	out.Engine = privacy.ModelEngineORT
	return out
}

// readGuardFP16Model reads exactly the pinned size from the operator's local
// file and verifies its digest before any staging or launch. It rejects a
// symlink or non-regular replacement and never returns a partial buffer.
func readGuardFP16Model(path string, size int64, wantSHA string) ([]byte, error) {
	if path == "" || !filepath.IsAbs(path) || size <= 0 || wantSHA == "" {
		return nil, errGuardFP16Artifact
	}
	before, err := os.Lstat(path)
	if err != nil || before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() || before.Size() != size {
		return nil, errGuardFP16Artifact
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errGuardFP16Artifact
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || after.Size() != size || !os.SameFile(before, after) {
		return nil, errGuardFP16Artifact
	}
	raw, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil || int64(len(raw)) != size {
		return nil, errGuardFP16Artifact
	}
	sum := sha256.Sum256(raw)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), wantSHA) {
		return nil, errGuardFP16Artifact
	}
	return raw, nil
}

// stageGuardORTFP16Model copies the verified bytes into the existing private
// session root under the helper's fixed member name. The child never receives
// the mutable operator path.
func stageGuardORTFP16Model(stateDir string, raw []byte) (string, func(), error) {
	return stageGuardORTModelFiles(stateDir, []guardStagedModelFile{
		{name: guardFP16ModelName, raw: raw},
	})
}
