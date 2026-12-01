package guardort

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"

	"sluice/internal/jsonstrict"
	"sluice/internal/platform"
)

// Artifact is the verified, fixed identity of the optional ONNX Runtime
// helper pair installed beside one staged Core version. Its fields are
// unexported and it is only produced by Resolve from the running Core's own
// executable directory; callers cannot construct one from request input.
type Artifact struct {
	digest     string
	helperPath string
	dylibPath  string
	protocol   int
}

// HelperPath is the verified helper executable's absolute path.
func (a Artifact) HelperPath() string { return a.helperPath }

// DylibPath is the verified ONNX Runtime dylib's absolute path.
func (a Artifact) DylibPath() string { return a.dylibPath }

// Digest is the manifest digest binding both verified files, their names,
// target and wire protocol.
func (a Artifact) Digest() string { return a.digest }

// Protocol is the wire protocol version the helper must speak.
func (a Artifact) Protocol() int { return a.protocol }

// Valid reports whether this Artifact came from Resolve.
func (a Artifact) Valid() bool { return a.digest != "" && a.helperPath != "" && a.dylibPath != "" }

// ErrArtifactInvalid reports that a pinned helper or dylib is missing, is not
// a private direct member, or does not match the embedded manifest. It never
// carries paths, digests or file bytes.
var ErrArtifactInvalid = errors.New("guardort: artifact invalid")

const (
	artifactTarget = "darwin-arm64"
	artifactSchema = "model-router/guard-ort/artifact/v1"
	maxHelperBytes = 64 << 20
	maxDylibBytes  = 64 << 20
	maxResource    = 16 << 10
)

// Fixed attachment layout shared with release packaging and Core staging.
// Versions published by an older package have no attachment and remain valid
// Go-only fallbacks.
const (
	HelperFileName    = helperName
	RuntimeFileName   = dylibName
	MaxHelperBytes    = maxHelperBytes
	MaxDylibBytes     = maxDylibBytes
	AttachmentDirName = "guard-ort-v1"
	ResourceName      = "guard-ort-v1.json"
	PinsName          = "pins.json"
	MaxResourceBytes  = maxResource
)

// artifactPins is the complete build-time manifest embedded in Core. The
// release build signs the helper and dylib first, then records their
// signature-independent Mach-O code identity here before Core is signed. The
// same identity survives the later Developer ID re-signing of the nested
// files, so Core accepts exactly the executable bytes the build measured.
type artifactPins struct {
	schema     string
	target     string
	protocol   int
	helperName string
	helperCode string
	helperMax  int64
	dylibName  string
	dylibCode  string
	dylibMax   int64
}

// sealedMember is one file entry in the signed App resource and the copied
// pins.json. size is the final signed file size; the embedded pin keeps the
// bounded maximum instead so a signature replacement cannot invalidate it.
type sealedMember struct {
	Name       string `json:"name"`
	CodeSHA256 string `json:"code_sha256"`
	Size       int64  `json:"size"`
}

// sealedResource is the bounded Contents/Resources/guard-ort-v1.json
// document. The outer App signature authenticates it for staging; the running
// candidate checks the installed copy against its own embedded pins.
type sealedResource struct {
	Schema   string       `json:"schema"`
	Target   string       `json:"target"`
	Protocol int          `json:"protocol"`
	Helper   sealedMember `json:"helper"`
	Dylib    sealedMember `json:"dylib"`
}

var errCodesignFailed = errors.New("guardort: codesign failed")

// pins returns the embedded manifest and whether this Core was built with one.
// A plain go build has no generated release manifest and therefore no helper.
func pins() (artifactPins, bool) {
	value, ok := embeddedPins()
	if !ok {
		return artifactPins{}, false
	}
	if err := value.validate(); err != nil {
		return artifactPins{}, false
	}
	return value, true
}

// PinsAvailable reports whether this Core binary carries an embedded helper
// manifest. It is a build-mode property, never a caller preference.
func PinsAvailable() bool {
	_, ok := pins()
	return ok
}

// ManifestDigest is the digest of the embedded helper manifest, or "" when
// this build has none.
func ManifestDigest() string {
	value, ok := pins()
	if !ok {
		return ""
	}
	return value.digest()
}

func (p artifactPins) validate() error {
	if p.schema != artifactSchema || p.target != artifactTarget ||
		p.protocol != ProtocolVersion ||
		p.helperName != helperName || p.dylibName != dylibName ||
		p.helperMax < 1 || p.helperMax > maxHelperBytes ||
		p.dylibMax < 1 || p.dylibMax > maxDylibBytes ||
		!hex64(p.helperCode) || !hex64(p.dylibCode) {
		return ErrArtifactInvalid
	}
	return nil
}

func (p artifactPins) digest() string {
	h := sha256.New()
	writeField := func(value string) {
		_, _ = h.Write([]byte(strconv.Itoa(len(value))))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(value))
		_, _ = h.Write([]byte{0})
	}
	writeField(p.schema)
	writeField(p.target)
	writeField(strconv.Itoa(p.protocol))
	writeField(p.helperName)
	writeField(p.helperCode)
	writeField(strconv.FormatInt(p.helperMax, 10))
	writeField(p.dylibName)
	writeField(p.dylibCode)
	writeField(strconv.FormatInt(p.dylibMax, 10))
	return hex.EncodeToString(h.Sum(nil))
}

func hex64(value string) bool { return len(value) == 64 && lowerHex(value) }

func lowerHex(value string) bool {
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func decodeResource(raw []byte) (sealedResource, error) {
	if len(raw) == 0 || len(raw) > maxResource || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return sealedResource{}, ErrArtifactInvalid
	}
	// encoding/json otherwise accepts case-insensitive aliases for struct
	// fields, unlike the fixed resource schema used by the release verifier.
	var fields map[string]json.RawMessage
	if !exactResourceObject(raw, &fields, "schema", "target", "protocol", "helper", "dylib") {
		return sealedResource{}, ErrArtifactInvalid
	}
	for _, name := range []string{"helper", "dylib"} {
		var member map[string]json.RawMessage
		if !exactResourceObject(fields[name], &member, "name", "code_sha256", "size") {
			return sealedResource{}, ErrArtifactInvalid
		}
	}
	var value sealedResource
	if json.Unmarshal(raw, &value) != nil || value.validateBasic() != nil {
		return sealedResource{}, ErrArtifactInvalid
	}
	return value, nil
}

func exactResourceObject(raw []byte, fields *map[string]json.RawMessage, keys ...string) bool {
	if json.Unmarshal(raw, fields) != nil || len(*fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := (*fields)[key]; !ok {
			return false
		}
	}
	return true
}

func (r sealedResource) validateBasic() error {
	if r.Schema != artifactSchema || r.Target != artifactTarget || r.Protocol != ProtocolVersion ||
		r.Helper.Name != helperName || r.Dylib.Name != dylibName ||
		!hex64(r.Helper.CodeSHA256) || !hex64(r.Dylib.CodeSHA256) ||
		r.Helper.Size <= 0 || r.Helper.Size > maxHelperBytes ||
		r.Dylib.Size <= 0 || r.Dylib.Size > maxDylibBytes {
		return ErrArtifactInvalid
	}
	return nil
}

func (r sealedResource) validatePins(p artifactPins) error {
	if r.validateBasic() != nil || r.Protocol != p.protocol ||
		r.Helper.CodeSHA256 != p.helperCode || r.Dylib.CodeSHA256 != p.dylibCode ||
		r.Helper.Size > p.helperMax || r.Dylib.Size > p.dylibMax {
		return ErrArtifactInvalid
	}
	return nil
}

func readSourceResource(path string) ([]byte, error) {
	file, err := platform.OpenRegularNoFollow(path)
	if err != nil {
		return nil, ErrArtifactInvalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maxResource {
		return nil, ErrArtifactInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxResource+1))
	if err != nil || int64(len(raw)) > maxResource {
		return nil, ErrArtifactInvalid
	}
	return raw, nil
}

func appAttachmentResource(app string) ([]byte, error) {
	macOS := filepath.Join(app, "Contents", "MacOS")
	helperInfo, helperErr := os.Lstat(filepath.Join(macOS, helperName))
	dylibInfo, dylibErr := os.Lstat(filepath.Join(macOS, dylibName))
	resourcePath := filepath.Join(app, "Contents", "Resources", ResourceName)
	resourceInfo, resourceErr := os.Lstat(resourcePath)
	present := 0
	for _, err := range []error{helperErr, dylibErr, resourceErr} {
		if err == nil {
			present++
		} else if !os.IsNotExist(err) {
			return nil, ErrArtifactInvalid
		}
	}
	if present == 0 {
		return nil, nil
	}
	if present != 3 || helperInfo.Mode()&os.ModeSymlink != 0 || !helperInfo.Mode().IsRegular() ||
		dylibInfo.Mode()&os.ModeSymlink != 0 || !dylibInfo.Mode().IsRegular() ||
		resourceInfo.Mode()&os.ModeSymlink != 0 || !resourceInfo.Mode().IsRegular() ||
		helperInfo.Mode().Perm()&0o022 != 0 || dylibInfo.Mode().Perm()&0o022 != 0 ||
		resourceInfo.Mode().Perm()&0o022 != 0 {
		return nil, ErrArtifactInvalid
	}
	return readSourceResource(resourcePath)
}

// ReadAuthenticatedAppAttachment measures the fixed pair against the sealed
// resource in an already authenticated private App snapshot. It returns nil
// for a legacy App; it does not use the staging process's embedded pins.
func ReadAuthenticatedAppAttachment(app string) ([]byte, error) {
	raw, err := appAttachmentResource(app)
	if err != nil || raw == nil {
		return nil, err
	}
	resource, err := decodeResource(raw)
	if err != nil {
		return nil, ErrArtifactInvalid
	}
	if _, err := verifyAttachmentFiles(filepath.Join(app, "Contents", "MacOS"), resource, false); err != nil {
		return nil, err
	}
	return raw, nil
}

// VerifyCopiedAttachment binds the private copy to the exact sealed resource.
func VerifyCopiedAttachment(versionDir string, sealed []byte) error {
	if err := ValidateAttachmentLayout(versionDir); err != nil {
		return err
	}
	dir := filepath.Join(versionDir, AttachmentDirName)
	raw, err := platform.ReadPrivateFile(filepath.Join(dir, PinsName), maxResource)
	if err != nil || !bytes.Equal(raw, sealed) {
		return ErrArtifactInvalid
	}
	resource, err := decodeResource(raw)
	if err != nil {
		return err
	}
	_, err = verifyAttachmentFiles(dir, resource, true)
	return err
}

// ValidateAttachmentLayout checks the fixed, private layout when present.
// Core candidate verification is intentionally independent of this check.
func ValidateAttachmentLayout(versionDir string) error {
	dir := filepath.Join(versionDir, AttachmentDirName)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return ErrArtifactInvalid
	}
	if platform.VerifyRuntimeDir(dir) != nil {
		return ErrArtifactInvalid
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 3 {
		return ErrArtifactInvalid
	}
	names := map[string]os.FileMode{
		helperName: 0o700, dylibName: 0o600, PinsName: 0o600,
	}
	for _, entry := range entries {
		mode, ok := names[entry.Name()]
		if !ok {
			return ErrArtifactInvalid
		}
		delete(names, entry.Name())
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
			info.Mode().Perm() != mode || !noACLGrants(path) {
			return ErrArtifactInvalid
		}
	}
	if len(names) != 0 {
		return ErrArtifactInvalid
	}
	raw, err := platform.ReadPrivateFile(filepath.Join(dir, PinsName), maxResource)
	if err != nil {
		return ErrArtifactInvalid
	}
	if _, err := decodeResource(raw); err != nil {
		return ErrArtifactInvalid
	}
	return nil
}

// Resolve returns the verified helper pair installed beside the running Core.
// It accepts no path or identity: the executable's own private version
// directory is the only source. A plain go build, an old staged version, or a
// missing, symlinked, mis-owned, wrong-mode or mismatched pair is unavailable.
func Resolve() (Artifact, error) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return Artifact{}, ErrUnavailable
	}
	value, ok := pins()
	if !ok {
		return Artifact{}, ErrUnavailable
	}
	executable, err := os.Executable()
	if err != nil {
		return Artifact{}, ErrArtifactInvalid
	}
	paths, err := AuthorizedRuntimePaths()
	if err != nil {
		return Artifact{}, err
	}
	return resolveAt(filepath.Clean(executable), paths, value)
}

func resolveAt(executable string, paths platform.RuntimePaths, value artifactPins) (Artifact, error) {
	versionDir := filepath.Dir(executable)
	if filepath.Join(versionDir, filepath.Base(executable)) != executable ||
		!platform.IsCoreExecutableName(filepath.Base(executable)) ||
		VerifyRuntimeVersion(paths, versionDir) != nil || platform.VerifyRuntimeExecutable(executable) != nil || !noACLGrants(executable) {
		return Artifact{}, ErrArtifactInvalid
	}
	return verifyStagedAttachment(versionDir, value)
}

func verifyStagedAttachment(versionDir string, value artifactPins) (Artifact, error) {
	if err := ValidateAttachmentLayout(versionDir); err != nil {
		return Artifact{}, err
	}
	dir := filepath.Join(versionDir, AttachmentDirName)
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() ||
		platform.VerifyRuntimeDir(dir) != nil || !noACLGrants(dir) {
		return Artifact{}, ErrArtifactInvalid
	}
	raw, err := platform.ReadPrivateFile(filepath.Join(dir, PinsName), maxResource)
	if err != nil {
		return Artifact{}, ErrArtifactInvalid
	}
	resource, err := decodeResource(raw)
	if err != nil || resource.validatePins(value) != nil {
		return Artifact{}, ErrArtifactInvalid
	}
	artifact, err := verifyAttachmentFiles(dir, resource, true)
	if err != nil {
		return Artifact{}, err
	}
	artifact.digest = value.digest()
	artifact.protocol = value.protocol
	return artifact, nil
}

func verifyAttachmentFiles(dir string, resource sealedResource, private bool) (Artifact, error) {
	helper, err := verifyArtifactFile(filepath.Join(dir, resource.Helper.Name), resource.Helper, private, 2)
	if err != nil {
		return Artifact{}, err
	}
	dylib, err := verifyArtifactFile(filepath.Join(dir, resource.Dylib.Name), resource.Dylib, private, 6)
	if err != nil {
		return Artifact{}, err
	}
	return Artifact{helperPath: helper, dylibPath: dylib}, nil
}

func verifyArtifactFile(path string, member sealedMember, private bool, filetype uint32) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		info.Size() != member.Size {
		return "", ErrArtifactInvalid
	}
	if private {
		if filetype == 2 {
			if err := platform.VerifyPrivateExecutable(path); err != nil {
				return "", ErrArtifactInvalid
			}
		} else if err := platform.VerifyPrivateFile(path); err != nil {
			return "", ErrArtifactInvalid
		}
	} else if info.Mode().Perm()&0o022 != 0 {
		return "", ErrArtifactInvalid
	}
	if got, err := machoFiletype(path); err != nil || got != filetype {
		return "", ErrArtifactInvalid
	}
	got, err := codeSHA256(path)
	if err != nil || got != member.CodeSHA256 {
		return "", ErrArtifactInvalid
	}
	after, err := os.Lstat(path)
	if err != nil || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, after) {
		return "", ErrArtifactInvalid
	}
	return path, nil
}

const (
	machMagic64        = 0xfeedfacf
	lcSegment64        = 0x19
	lcCodeSignature    = 0x1d
	segmentCommandMin  = 72
	maxLoadCommandSize = 16 << 20
	maxMachOBytes      = 512 << 20
)

var errInvalidMachO = errors.New("guardort: invalid macho")

func machoFiletype(path string) (uint32, error) {
	file, err := platform.OpenRegularNoFollow(path)
	if err != nil {
		return 0, ErrArtifactInvalid
	}
	defer file.Close()
	header := make([]byte, 16)
	if _, err := io.ReadFull(io.NewSectionReader(file, 0, int64(len(header))), header); err != nil {
		return 0, ErrArtifactInvalid
	}
	if binary.LittleEndian.Uint32(header[0:4]) != machMagic64 || binary.LittleEndian.Uint32(header[4:8]) != 0x100000c {
		return 0, ErrArtifactInvalid
	}
	return binary.LittleEndian.Uint32(header[12:16]), nil
}

// codeSHA256 computes the same signature-independent Mach-O code identity as
// scripts/release/build_macos.py:code_sha256 and coreruntime.CodeSHA256. A
// signed input is copied and stripped with the platform codesign tool, then
// only __LINKEDIT.vmsize is normalized before hashing. The source file is
// never modified.
func codeSHA256(path string) (string, error) {
	f, err := platform.OpenRegularNoFollow(path)
	if err != nil {
		return "", errInvalidMachO
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maxMachOBytes {
		return "", errInvalidMachO
	}
	_, _, signed, err := machoCommands(f)
	if err != nil {
		return "", err
	}
	if !signed {
		return hashMachO(f)
	}
	dir, err := os.MkdirTemp("", "guardort-macho-")
	if err != nil {
		return "", errInvalidMachO
	}
	defer os.RemoveAll(dir)
	copyPath := filepath.Join(dir, "payload")
	payload, err := os.OpenFile(copyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", errInvalidMachO
	}
	copied, copyErr := io.Copy(payload, io.NewSectionReader(f, 0, maxMachOBytes+1))
	syncErr := payload.Sync()
	closeErr := payload.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil || copied > maxMachOBytes {
		return "", errInvalidMachO
	}
	if err := removeCodeSignature(copyPath); err != nil {
		return "", err
	}
	stripped, err := os.Open(copyPath)
	if err != nil {
		return "", errInvalidMachO
	}
	defer stripped.Close()
	return hashMachO(stripped)
}

func removeCodeSignature(path string) error {
	command := exec.Command("/usr/bin/codesign", "--remove-signature", path)
	command.Env = []string{}
	if out, err := command.CombinedOutput(); err != nil || len(out) > 64<<10 {
		return errCodesignFailed
	}
	return nil
}

func machoCommands(r io.ReaderAt) ([]byte, []byte, bool, error) {
	header := make([]byte, 32)
	if _, err := io.ReadFull(io.NewSectionReader(r, 0, int64(len(header))), header); err != nil {
		return nil, nil, false, errInvalidMachO
	}
	if binary.LittleEndian.Uint32(header[0:4]) != machMagic64 {
		return nil, nil, false, errInvalidMachO
	}
	ncmds := binary.LittleEndian.Uint32(header[16:20])
	sizeofcmds := binary.LittleEndian.Uint32(header[20:24])
	if uint64(sizeofcmds) > maxLoadCommandSize || uint64(sizeofcmds)+32 > maxMachOBytes {
		return nil, nil, false, errInvalidMachO
	}
	commands := make([]byte, int(sizeofcmds))
	if _, err := io.ReadFull(io.NewSectionReader(r, int64(len(header)), int64(len(commands))), commands); err != nil {
		return nil, nil, false, errInvalidMachO
	}
	signed := false
	offset := 0
	for i := uint32(0); i < ncmds; i++ {
		if offset+8 > len(commands) {
			return nil, nil, false, errInvalidMachO
		}
		command := binary.LittleEndian.Uint32(commands[offset : offset+4])
		length := binary.LittleEndian.Uint32(commands[offset+4 : offset+8])
		if length < 8 || uint64(offset)+uint64(length) > uint64(len(commands)) {
			return nil, nil, false, errInvalidMachO
		}
		if command == lcCodeSignature {
			signed = true
		}
		offset += int(length)
	}
	if offset != len(commands) {
		return nil, nil, false, errInvalidMachO
	}
	return header, commands, signed, nil
}

func normalizedCommands(commands []byte) []byte {
	out := append([]byte(nil), commands...)
	offset := 0
	for offset+8 <= len(out) {
		command := binary.LittleEndian.Uint32(out[offset : offset+4])
		length := int(binary.LittleEndian.Uint32(out[offset+4 : offset+8]))
		if length < 8 || offset+length > len(out) {
			break
		}
		if command == lcSegment64 && length >= segmentCommandMin &&
			bytes.Equal(bytes.TrimRight(out[offset+8:offset+24], "\x00"), []byte("__LINKEDIT")) {
			binary.LittleEndian.PutUint64(out[offset+32:offset+40], 0)
		}
		offset += length
	}
	return out
}

func hashMachO(r io.ReaderAt) (string, error) {
	header, commands, signed, err := machoCommands(r)
	if err != nil {
		return "", err
	}
	if signed {
		return "", errInvalidMachO
	}
	digest := sha256.New()
	_, _ = digest.Write(header)
	_, _ = digest.Write(normalizedCommands(commands))
	tailOffset := int64(len(header) + len(commands))
	if tailOffset < 0 || tailOffset > maxMachOBytes {
		return "", errInvalidMachO
	}
	remaining, err := io.Copy(digest, io.NewSectionReader(r, tailOffset, maxMachOBytes-tailOffset+1))
	if err != nil || tailOffset+remaining > maxMachOBytes {
		return "", errInvalidMachO
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
