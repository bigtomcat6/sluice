// Package pii owns the pinned local privacy detector artifacts: the fixed
// model and the pf-serve helper archive, their bounded download and resume
// state, and the private installer that verifies them before a process may
// start. It never contacts a download site on package initialization, never
// accepts a production URL or digest from a control request, and stores every
// artifact below the private state directory.
package pii

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"sluice/internal/privacy"
)

// Detector format identity bound to every installed artifact. Bump it only
// when the model output shape or detection semantics change.
const detectorVersion = "privacy-detection/v2"

// The fixed LocalAI GGUF revision. The URL, size and digest are compile-time
// constants; no caller or control request can replace them.
const (
	pinnedModelID   = "privacy-filter-q8"
	pinnedModelURL  = "https://huggingface.co/LocalAI-io/privacy-filter-GGUF/resolve/935d86882f4b5dc6e0eef05aae48ae5ba0a82a7a/privacy-filter-q8.gguf"
	pinnedModelSize = int64(1637572192)
	pinnedModelSHA  = "80efc1803eda7c095a79741d2008c07e2e0a57b01bac8825fbeb448fd097998c"

	pinnedHelperTag  = "pf-v2"
	pinnedHelperBase = "https://github.com/yetone/magpie/releases/download/" + pinnedHelperTag + "/"
)

// pinnedHelperSHA is the fixed pf-v2 archive table from the reference
// release. A target that is absent has no pinned helper and therefore stays
// unsupported; it is never guessed from "latest".
var pinnedHelperSHA = map[string]string{
	"darwin-amd64":  "4b68c9f06b14b909ec35e491ba58fcb06df500a5a0985465dd1115f9e7a5d753",
	"darwin-arm64":  "13ea258cc139dd0fc024f8eab70ee3566aa12ce6b5ab71f890b68bc8507159d3",
	"linux-amd64":   "ff0af5cd1a3d350e7c93ca45c0b5285088c9666340826e87fbb14e5dcb23f772",
	"linux-arm64":   "05970f7c5ba202e0e577cb22e0d12f009789c321583574a1ae1196d9522f7181",
	"windows-amd64": "f4993000cc09500c907d3dd7042d783fa0b9310f272bc0bdf323ba9d012556f0",
}

// Download and archive bounds. The compressed helper download and the model
// download are bounded separately; the expanded helper is bounded by both
// entry count and total bytes so an archive header cannot force an unbounded
// allocation.
const (
	maxHelperArchiveBytes  = int64(64 << 20)
	maxHelperEntries       = 16
	maxHelperExpandedBytes = int64(128 << 20)
	defaultHeaderTimeout   = 60 * time.Second
	defaultStallTimeout    = 60 * time.Second
	maxArtifactReadBytes   = 1 << 20
	receiptDownloading     = "downloading"
	receiptInstalled       = "installed"
)

// Fixed error codes exposed by the installer and the status DTO. They never
// carry an OS error, URL, path or response detail.
const (
	CodeUnsupported        = "privacy_model_unsupported"
	CodeDownloadFailed     = "privacy_model_download_failed"
	CodeDownloadCorrupt    = "privacy_model_download_corrupt"
	CodeDiskFull           = "privacy_disk_full"
	CodeTimeout            = "privacy_timeout"
	CodeNotInstalled       = "privacy_model_not_installed"
	CodeVerificationFailed = "privacy_model_verification_failed"
	CodeCredentialInvalid  = "privacy_model_credential_invalid"
	CodeCanceled           = "privacy_canceled"
	CodeBusy               = "privacy_model_busy"
	CodeInstallFailed      = "privacy_model_install_failed"
)

// Exported receipt states keep the parent wire contract explicit.
const (
	ReceiptDownloading = receiptDownloading
	ReceiptInstalled   = receiptInstalled
)

// Error is a fixed, safe installer failure. It has no wrapped cause so no
// filesystem path, URL, response or archive member can leak through it.
type Error struct {
	Code string
}

func (e *Error) Error() string {
	if e == nil || e.Code == "" {
		return "privacy model error"
	}
	return e.Code
}

func (e *Error) String() string { return e.Error() }

func (e *Error) GoString() string {
	if e == nil {
		return "pii.Error<nil>"
	}
	return "pii.Error{Code:" + e.Code + "}"
}

func codeError(code string) *Error { return &Error{Code: code} }

// inputRefusalError is the fixed failure of a request whose own content the
// detector cannot represent. It is a 413, never a 503: retrying the same request
// cannot succeed, so it must not look like an unavailable detector.
func inputRefusalError() *privacy.Error {
	return &privacy.Error{Code: privacy.CodePayloadTooLarge}
}

// Artifact is one fixed downloadable object. Size is exact when known and 0
// otherwise; it is the pinned size, never a caller-supplied length.
type Artifact struct {
	ID     string
	URL    string
	SHA256 string
	Target string
	Size   int64
}

// Manifest is the complete fixed artifact set. Helpers is keyed by the
// runtime target string (GOOS-GOARCH).
type Manifest struct {
	Model   Artifact
	Helpers map[string]Artifact
}

// PinnedManifest returns a deep copy of the approved artifact manifest. The
// package table stays unexported and every call returns independent values, so
// a caller cannot change a later download.
func PinnedManifest() Manifest {
	helpers := make(map[string]Artifact, len(pinnedHelperSHA))
	for target, sha := range pinnedHelperSHA {
		helpers[target] = Artifact{
			ID:     "pf-serve",
			URL:    pinnedHelperBase + "pf-serve-" + target + ".zip",
			SHA256: sha,
			Target: target,
			Size:   0,
		}
	}
	return Manifest{
		Model: Artifact{
			ID:     pinnedModelID,
			URL:    pinnedModelURL,
			SHA256: pinnedModelSHA,
			Size:   pinnedModelSize,
		},
		Helpers: helpers,
	}
}

// Identity projects the fixed manifest for the current platform into the
// parent's path-free policy identity. An unsupported target still reports the
// fixed model and detector format but has no helper digest.
func (m Manifest) Identity() privacy.ModelIdentity {
	target := runtimeTarget()
	identity := privacy.ModelIdentity{
		ModelSHA256:     m.Model.SHA256,
		Target:          target,
		DetectorVersion: detectorVersion,
	}
	if helper, ok := m.helperFor(target); ok {
		identity.HelperArchiveSHA256 = helper.SHA256
	}
	return identity
}

func runtimeTarget() string { return runtime.GOOS + "-" + runtime.GOARCH }

func (m Manifest) helperFor(target string) (Artifact, bool) {
	helper, ok := m.Helpers[target]
	if !ok || helper.URL == "" || helper.SHA256 == "" || helper.Target != target {
		return Artifact{}, false
	}
	return helper, true
}

// helperExecutableName is the required helper program for a target. Windows
// archives carry the .exe suffix.
func helperExecutableName(target string) string {
	if strings.HasPrefix(target, "windows-") {
		return "pf-serve.exe"
	}
	return "pf-serve"
}

// helperVulkanName is the optional Vulkan program in the targets whose pinned
// archive builds one. No other target may contain it.
func helperVulkanName(target string) string {
	switch target {
	case "linux-amd64":
		return "pf-serve-vulkan"
	case "windows-amd64":
		return "pf-serve-vulkan.exe"
	default:
		return ""
	}
}

const (
	licensePrivacyFilter = "LICENSE-privacy-filter.cpp"
	licenseGGML          = "LICENSE-ggml"
)

// helperLayout is the complete whitelist of members allowed in the private
// helper directory. The executable and both license files are required; the
// Vulkan program is required exactly on the platforms that build it.
type helperLayout struct {
	exe         string
	vulkan      string
	licenses    [2]string
	allowed     map[string]os.FileMode
	executables map[string]bool
}

func layoutFor(target string) helperLayout {
	exe := helperExecutableName(target)
	vulkan := helperVulkanName(target)
	layout := helperLayout{
		exe:         exe,
		vulkan:      vulkan,
		licenses:    [2]string{licensePrivacyFilter, licenseGGML},
		allowed:     map[string]os.FileMode{exe: 0o700, licensePrivacyFilter: 0o600, licenseGGML: 0o600},
		executables: map[string]bool{exe: true},
	}
	if vulkan != "" {
		layout.allowed[vulkan] = 0o700
		layout.executables[vulkan] = true
	}
	return layout
}

// InstallDeps binds lifecycle admission and the narrow transport/write seams.
// Production leaves transport, write and timeout overrides zero.
type InstallDeps struct {
	// AcquireMutation is the Core lifecycle admission for one new installation.
	// It runs under installer.mu and must not perform I/O or acquire installer
	// locks. The returned release runs once, outside mu, after terminal state.
	// Duplicate starts and observations do not acquire a lease.
	AcquireMutation func() (func(), error)
	// Client supplies the transport. Its cookie jar, timeout and redirect
	// policy are deliberately not used: a download never inherits credentials.
	// Only a bounded HTTPS redirect chain from the pinned URL is followed, and
	// each hop is rebuilt without the previous request's headers.
	Client *http.Client
	// Write replaces the file write used for artifact bytes. Tests use it to
	// simulate a full disk.
	Write func(*os.File, []byte) (int, error)
	// Sync replaces the file flush used before a downloaded or resumed part is
	// closed or published. Tests use it to simulate a flush failure.
	Sync func(*os.File) error
	// HeaderTimeout and StallTimeout default to the approved 60 seconds when
	// zero.
	HeaderTimeout time.Duration
	StallTimeout  time.Duration
}

func (d InstallDeps) headerTimeout() time.Duration {
	if d.HeaderTimeout > 0 {
		return d.HeaderTimeout
	}
	return defaultHeaderTimeout
}

func (d InstallDeps) stallTimeout() time.Duration {
	if d.StallTimeout > 0 {
		return d.StallTimeout
	}
	return defaultStallTimeout
}

func (d InstallDeps) write(f *os.File, b []byte) (int, error) {
	if d.Write != nil {
		return d.Write(f, b)
	}
	return f.Write(b)
}

func (d InstallDeps) sync(f *os.File) error {
	if d.Sync != nil {
		return d.Sync(f)
	}
	return f.Sync()
}

// storage paths below the private state root. model-cache is a dedicated
// 0700 directory; only the installer owns its contents.
func cacheDirectory(stateDir string) string {
	return filepath.Join(stateDir, "privacy", "model-cache")
}

// privacyDirectory is the intermediate private directory between the state
// root and the model cache. Its owner, permissions and identity are pinned like
// the other roots so replacing it cannot redirect the installer.
func privacyDirectory(stateDir string) string {
	return filepath.Join(stateDir, "privacy")
}

func modelFilename() string { return pinnedModelID + ".gguf" }

func archiveFilename(target string) string { return "pf-serve-" + target + ".zip" }

func helperDirectoryName(target string) string { return "pf-serve-" + target }

func stagingDirectoryName(target string) string { return ".pf-serve-" + target + ".staged" }

func partName(path string) string { return path + ".part" }

func safeBaseName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\\\x00`) {
		return false
	}
	if filepath.Base(name) != name {
		return false
	}
	return true
}
