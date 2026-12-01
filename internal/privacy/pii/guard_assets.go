package pii

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"

	"sluice/internal/privacy"
	"sluice/internal/privacy/pii/guardort"
)

// AstrLink Guard (QuantumNous/astrlink-guard, Apache-2.0) is the second pinned
// local model: a 39 MB int8 token classifier for Chinese and English. Its
// default engine runs in this process on the CPU (internal/privacy/pii/guard);
// the optional engine runs only the forward logits in a verified local sidecar.
// Its three files are
// fetched from the publisher's Hugging Face repository at the revision their
// published digests were taken at, kept under their own private directory, and
// verified from their actual bytes before anything is parsed.
// This package owns no second state root: the guard shares the Core state
// directory with the Privacy Filter installer but never shares an artifact or
// detection-cache path.
const (
	// guardModelID is the model status identity used by the control API.
	guardModelID = "astrlink-guard"
	// guardVersion identifies the detector format and asset manifest. Bump it
	// only when the output shape, detection semantics or file set change.
	guardVersion = "astrlink-guard/v1"

	guardRevision = "7216b6a3b897ef903d4b1ba367ae6fb95b0fa5e4"
	guardBaseURL  = "https://huggingface.co/QuantumNous/astrlink-guard/resolve/" + guardRevision + "/"

	// guardAssetDirectoryName is the guard's own private artifact directory.
	// It never shares a path with the Privacy Filter model cache.
	guardAssetDirectoryName = "astrlink-guard"
	// guardCacheDirectoryName is the guard's own detection cache directory.
	guardCacheDirectoryName = "astrlink-guard-cache"
	// guardORTCacheDirectoryName is the optional ORT engine's own detection
	// cache directory. It is never shared with the Go engine and is created
	// only when the optional engine is actually attempted.
	guardORTCacheDirectoryName = "astrlink-guard-ort-cache"
	// guardORTModelDirectoryName holds the staging directories for the exact
	// verified model bytes an ORT child loads. It is separate from the
	// installer's artifact directory and from both detection caches.
	guardORTModelDirectoryName = "astrlink-guard-ort-model"
	// guardPartSuffix is the resumable suffix appended to each final name.
	guardPartSuffix = ".part"
)

// guardAsset is one pinned file. Its size and digest are compile-time
// constants from the publisher's own listing at guardRevision; no caller can
// replace a URL, size or digest.
type guardAsset struct {
	// Name is the file's fixed base name in the repository and on disk.
	Name string
	// RelPath is the file's path in the repository.
	RelPath string
	Size    int64
	SHA     string
}

// guardManifest is one fixed file set and detector version. Production uses
// pinnedGuardManifest; tests build the same structure over synthetic bytes.
type guardManifest struct {
	Version string
	BaseURL string
	Files   []guardAsset
}

// pinnedGuardManifest is the approved artifact set: the exact bytes of
// QuantumNous/astrlink-guard at guardRevision, as the publisher listed them.
func pinnedGuardManifest() guardManifest {
	return guardManifest{
		Version: guardVersion,
		BaseURL: guardBaseURL,
		Files: []guardAsset{
			{
				Name:    "model_int8.onnx",
				RelPath: "int8/model_int8.onnx",
				Size:    330781,
				SHA:     "0a070d3113615e33ba3b84d6bd486f663a377c04c4b056e7381732179f51832a",
			},
			{
				Name:    "model_int8.onnx_data",
				RelPath: "int8/model_int8.onnx_data",
				Size:    37124608,
				SHA:     "0ba34216ceead01e0ae2dfd8e46d52b67e7aee80b04f722d9b758613a91c0067",
			},
			{
				Name:    "tokenizer.json",
				RelPath: "int8/tokenizer.json",
				Size:    1502881,
				SHA:     "0cf3b235ef125658015a6c8026a5fe6f28088bf825101a990ec18a10200feef4",
			},
		},
	}
}

// URL is one asset's fixed resolved URL. The base and the relative path are
// joined with exactly one slash so a caller-supplied test base cannot produce a
// malformed URL.
func (m guardManifest) URL(asset guardAsset) string {
	return strings.TrimSuffix(m.BaseURL, "/") + "/" + strings.TrimPrefix(asset.RelPath, "/")
}

// Size is the exact byte total of the file set.
func (m guardManifest) Size() int64 {
	var total int64
	for _, asset := range m.Files {
		total += asset.Size
	}
	return total
}

// Digest is the deterministic all-file manifest digest: one SHA-256 over the
// detector version and every file's name, size and digest in fixed manifest
// order. It changes if any pinned file or the file set changes, so a policy
// bound to it can never silently run different bytes; the per-file digests
// remain the load gate.
func (m guardManifest) Digest() string {
	h := sha256.New()
	writeField := func(value string) {
		_, _ = h.Write([]byte(strconv.Itoa(len(value))))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(value))
		_, _ = h.Write([]byte{0})
	}
	writeField(m.Version)
	for _, asset := range m.Files {
		writeField(asset.Name)
		writeField(strconv.FormatInt(asset.Size, 10))
		writeField(asset.SHA)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Identity is the path-free policy identity: the manifest digest as the model
// digest, no helper archive (the guard has no process), this target and the
// guard detector version.
func (m guardManifest) Identity() privacy.ModelIdentity {
	return privacy.ModelIdentity{
		ModelSHA256:         m.Digest(),
		HelperArchiveSHA256: "",
		Target:              runtimeTarget(),
		DetectorVersion:     m.Version,
	}
}

// supported reports whether this build target can run the CPU model. The model
// is Go with optional amd64/arm64 assembly kernels and needs no cgo; the gate
// names exactly the targets the packaged desktop builds use, so an unlisted
// target is refused rather than silently enabled.
func guardSupportedTarget() bool {
	switch runtimeTarget() {
	case "darwin-amd64", "darwin-arm64",
		"linux-amd64", "linux-arm64",
		"windows-amd64", "windows-arm64":
		return true
	default:
		return false
	}
}

// guardDirectory is the guard's private artifact directory.
func guardDirectory(stateDir string) string {
	return filepath.Join(stateDir, "privacy", guardAssetDirectoryName)
}

// guardCacheDirectory is the guard's own detection cache directory, beside the
// artifact directory and never inside it, so removing the model cannot race the
// cache owner over the same directory.
func guardCacheDirectory(stateDir string) string {
	return filepath.Join(stateDir, "privacy", guardCacheDirectoryName)
}

// guardORTCacheDirectory is the optional ORT engine's separate detection cache.
func guardORTCacheDirectory(stateDir string) string {
	return filepath.Join(stateDir, "privacy", guardORTCacheDirectoryName)
}

// guardORTModelDirectory is the private staging root for the exact verified
// model bytes passed to an ORT child.
func guardORTModelDirectory(stateDir string) string {
	return filepath.Join(stateDir, "privacy", guardORTModelDirectoryName)
}

// guardORTIdentity derives the optional engine's actual identity from the
// frozen, engine-less policy identity. Engine and the helper pair digest are
// appended only here; the frozen policy identity is never rewritten.
func guardORTIdentity(base privacy.ModelIdentity) privacy.ModelIdentity {
	out := base
	out.Engine = privacy.ModelEngineORT
	out.HelperArchiveSHA256 = guardort.ManifestDigest()
	return out
}

// guardAssetPath is one asset's final private path.
func guardAssetPath(dir string, asset guardAsset) string { return filepath.Join(dir, asset.Name) }

// guardPartPath is one asset's resumable private download path.
func guardPartPath(dir string, asset guardAsset) string {
	return filepath.Join(dir, asset.Name+guardPartSuffix)
}
