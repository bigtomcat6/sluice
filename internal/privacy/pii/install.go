package pii

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"

	"sluice/internal/platform"
	"sluice/internal/privacy"
)

// CodeInvalid is the fixed code for a nil context or an unusable constructor
// argument.
const CodeInvalid = "privacy_invalid_request"

// Installer owns one private artifact cache below a Core state root. All
// mutation, verification and publication share mu so an artifact update can
// never be inserted between verification and the caller's start decision.
type Installer struct {
	ctx        context.Context
	root       string
	privacyDir string
	cacheDir   string
	manifest   Manifest
	deps       InstallDeps

	rootInfo    os.FileInfo
	privacyInfo os.FileInfo
	cacheInfo   os.FileInfo
	reuseEpoch  artifactEpoch

	mu         sync.Mutex
	op         *installOperation
	seq        uint64
	generation uint64
	installed  bool
	removing   bool
	lastErr    string
	doneBytes  int64
}

type installOperation struct {
	endMutation func()
	id          string
	cancel      context.CancelFunc
	done        chan struct{}
	running     bool
	doneBytes   atomic.Int64
}

// NewInstaller prepares the private cache and freezes a copy of the fixed
// manifest. ctx must be the Backend's Core lifetime context; no short-lived
// HTTP context is accepted here. An unsupported target still constructs an
// installer that reports unsupported and performs no network request.
func NewInstaller(ctx context.Context, root string, m Manifest, deps InstallDeps) (*Installer, error) {
	if ctx == nil || root == "" {
		return nil, codeError(CodeInvalid)
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, codeError(CodeInvalid)
	}
	if err := platform.EnsurePrivateDir(absolute); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	rootInfo, err := verifyDirectoryIdentity(absolute)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	privacy := privacyDirectory(absolute)
	if err := platform.EnsurePrivateDir(privacy); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	privacyInfo, err := verifyDirectoryIdentity(privacy)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	cache := cacheDirectory(absolute)
	if err := platform.EnsurePrivateDir(cache); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	cacheInfo, err := verifyDirectoryIdentity(cache)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	return &Installer{
		ctx:         ctx,
		root:        absolute,
		privacyDir:  privacy,
		cacheDir:    cache,
		manifest:    cloneManifest(m),
		deps:        deps,
		rootInfo:    rootInfo,
		privacyInfo: privacyInfo,
		cacheInfo:   cacheInfo,
	}, nil
}

func (i *Installer) currentOp() *installOperation {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.op
}

func cloneManifest(in Manifest) Manifest {
	out := Manifest{Model: in.Model, Helpers: make(map[string]Artifact, len(in.Helpers))}
	for target, helper := range in.Helpers {
		out.Helpers[target] = helper
	}
	return out
}

// Status is a path-free copy of the installer's current state. Installed is
// true only after this installer verified every artifact; a file that merely
// exists, or a different file of the same size, is not installed.
func (i *Installer) Status() privacy.ModelStatus {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.statusLocked()
}

// artifactEpoch is odd during an install's final file mutations or a removal.
// The installer operation mutex serializes writers. Readers never need to take
// that mutex (which can be held for a full hash or model start).
type artifactEpoch struct{ atomic.Uint64 }

func (e *artifactEpoch) current(epoch uint64) bool {
	return epoch%2 == 0 && e.Load() == epoch
}

// reuseGeneration returns the cache reuse epoch without waiting on installer work.
func (i *Installer) reuseGeneration() uint64 {
	if i == nil {
		return 0
	}
	return i.reuseEpoch.Load()
}

// InstalledPresenceAt reports the cheap private presence/mode/size layout and
// binds it to one install epoch. It is the cache-only reuse handoff check after
// a restart. The epoch brackets metadata I/O without locking out model work.
func (i *Installer) InstalledPresenceAt(epoch uint64) bool {
	return i != nil && i.reuseEpoch.current(epoch) && i.quickInstalled(runtimeTarget()) && i.reuseEpoch.current(epoch)
}

func (i *Installer) statusLocked() privacy.ModelStatus {
	target := runtimeTarget()
	status := privacy.ModelStatus{
		Supported: hasSupportedHelper(i.manifest, target),
		Size:      i.manifest.Model.Size,
		Total:     i.manifest.Model.Size,
		ModelID:   i.manifest.Model.ID,
		Device:    privacy.ModelDeviceUnknown,
		Done:      i.doneBytes,
		ErrorCode: i.lastErr,
	}
	if !status.Supported {
		return status
	}
	status.Installed = i.installed && i.quickInstalled(target)
	if i.op != nil {
		status.OperationID = i.op.id
		status.Downloading = i.op.running
		status.Done = i.op.doneBytes.Load()
	}
	return status
}

func hasSupportedHelper(m Manifest, target string) bool {
	_, ok := m.helperFor(target)
	return ok
}

// quickInstalled is only a presence/mode check. It uses immutable pins and never
// promotes presence to a verified install and never inspects a digest.
func (i *Installer) quickInstalled(target string) bool {
	if err := i.verifyRoots(); err != nil {
		return false
	}
	modelInfo, err := os.Lstat(filepath.Join(i.cacheDir, modelFilename()))
	if err != nil || modelInfo.Mode()&os.ModeSymlink != 0 || !modelInfo.Mode().IsRegular() ||
		modelInfo.Size() != i.manifest.Model.Size {
		return false
	}
	if _, err := privateFileIdentity(filepath.Join(i.cacheDir, archiveFilename(target)), false); err != nil {
		return false
	}
	layout := layoutFor(target)
	dir := filepath.Join(i.cacheDir, helperDirectoryName(target))
	if info, err := verifyDirectoryIdentity(dir); err != nil || info == nil {
		return false
	}
	for name := range layout.allowed {
		path := filepath.Join(dir, name)
		if layout.executables[name] {
			if _, err := privateFileIdentity(path, true); err != nil {
				return false
			}
			continue
		}
		if _, err := privateFileIdentity(path, false); err != nil {
			return false
		}
	}
	return true
}

// Start creates or returns the single installation operation. It never uses a
// short-lived HTTP context: the operation derives from the constructor's Core
// context, and long downloads are bounded by header/stall deadlines only.
func (i *Installer) Start() (privacy.DownloadReceipt, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	target := runtimeTarget()
	if !hasSupportedHelper(i.manifest, target) {
		return privacy.DownloadReceipt{}, codeError(CodeUnsupported)
	}
	if i.removing {
		return privacy.DownloadReceipt{}, codeError(CodeBusy)
	}
	if i.installed && i.quickInstalled(target) {
		receipt := privacy.DownloadReceipt{State: ReceiptInstalled}
		if i.op != nil {
			receipt.OperationID = i.op.id
		}
		return receipt, nil
	}
	if i.op != nil && i.op.running {
		return privacy.DownloadReceipt{OperationID: i.op.id, State: ReceiptDownloading}, nil
	}

	var endMutation func()
	if i.deps.AcquireMutation != nil {
		var err error
		endMutation, err = i.deps.AcquireMutation()
		if err != nil {
			return privacy.DownloadReceipt{}, codeError(CodeBusy)
		}
	}
	opCtx, cancel := context.WithCancel(i.ctx)
	i.seq++
	op := &installOperation{
		endMutation: endMutation,
		id:          strconv.FormatUint(i.seq, 10),
		cancel:      cancel,
		done:        make(chan struct{}),
		running:     true,
	}
	i.op = op
	i.lastErr = ""
	i.doneBytes = 0
	go i.run(op, opCtx)
	return privacy.DownloadReceipt{OperationID: op.id, State: ReceiptDownloading}, nil
}

// Cancel stops the current operation. A safe part is retained for a later
// resume and cancellation is not reported as an error.
func (i *Installer) Cancel() {
	i.mu.Lock()
	op := i.op
	if op != nil && op.running {
		op.cancel()
	}
	i.mu.Unlock()
}

// CancelAndWait stops the current operation and joins it, so a caller that
// reports completion owns no running download. A cancellation that cannot be
// joined within ctx is reported as a fixed failure rather than as success: the
// operation is still running and the caller must not claim otherwise.
func (i *Installer) CancelAndWait(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	i.mu.Lock()
	op := i.op
	var done chan struct{}
	if op != nil && op.running {
		op.cancel()
		done = op.done
	}
	i.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return processError(ctx.Err())
	}
}

func (i *Installer) run(op *installOperation, ctx context.Context) {
	err := i.install(ctx, op)

	i.mu.Lock()
	if i.op == op {
		op.running = false
		switch {
		case err == nil:
			if !i.removing {
				i.installed = true
				i.lastErr = ""
			}
		case errors.Is(err, errCanceled), errors.Is(err, context.Canceled):
			i.lastErr = ""
		default:
			i.installed = false
			i.lastErr = errorCode(err)
		}
	}
	i.mu.Unlock()
	// Terminal artifact work and state publication precede the idle-clock
	// reset. Never call back into the lifecycle Gate while holding mu here.
	if op.endMutation != nil {
		op.endMutation()
	}
	close(op.done)
}

func errorCode(err error) string {
	var fixed *Error
	if errors.As(err, &fixed) && fixed != nil && fixed.Code != "" {
		return fixed.Code
	}
	return CodeInstallFailed
}

// install downloads and validates both artifacts, then publishes them under
// the operation lock in one step. Nothing is published when any validation or
// write fails.
func (i *Installer) install(ctx context.Context, op *installOperation) error {
	target := runtimeTarget()
	helper, ok := i.manifest.helperFor(target)
	if !ok {
		return codeError(CodeUnsupported)
	}
	model := i.manifest.Model
	if model.URL == "" || model.SHA256 == "" || model.Size <= 0 {
		return codeError(CodeDownloadCorrupt)
	}
	if err := i.verifyRoots(); err != nil {
		return err
	}

	modelPath := filepath.Join(i.cacheDir, modelFilename())
	modelPart := partName(modelPath)
	if err := fetchArtifact(ctx, i.deps, model.URL, modelPart, model.Size, model.Size, model.SHA256, func(n int64) {
		op.doneBytes.Store(n)
	}); err != nil {
		return err
	}

	archivePath := filepath.Join(i.cacheDir, archiveFilename(target))
	archivePart := partName(archivePath)
	if err := fetchArtifact(ctx, i.deps, helper.URL, archivePart, -1, maxHelperArchiveBytes, helper.SHA256, nil); err != nil {
		return err
	}

	// The intermediate directory and cache identity were pinned at construction;
	// recheck them before this operation removes or creates anything below them.
	if err := i.verifyRoots(); err != nil {
		return err
	}
	stage := filepath.Join(i.cacheDir, stagingDirectoryName(target))
	if err := os.RemoveAll(stage); err != nil {
		return codeError(CodeInstallFailed)
	}
	if err := platform.EnsurePrivateDir(stage); err != nil {
		return codeError(CodeInstallFailed)
	}
	proof, err := i.extractHelper(ctx, archivePart, stage, target)
	if err != nil {
		_ = os.RemoveAll(stage)
		return err
	}
	if err := i.publish(ctx, op, modelPart, model.Size, archivePart, stage, proof); err != nil {
		_ = os.RemoveAll(stage)
		return err
	}
	op.doneBytes.Store(model.Size)
	return nil
}

func (i *Installer) verifyRoots() error {
	if err := verifyStoredDirectory(i.root, i.rootInfo); err != nil {
		return codeError(CodeVerificationFailed)
	}
	if err := verifyStoredDirectory(i.privacyDir, i.privacyInfo); err != nil {
		return codeError(CodeVerificationFailed)
	}
	if err := verifyStoredDirectory(i.cacheDir, i.cacheInfo); err != nil {
		return codeError(CodeVerificationFailed)
	}
	return nil
}

func verifyStoredDirectory(path string, stored os.FileInfo) error {
	if stored == nil {
		return codeError(CodeVerificationFailed)
	}
	current, err := verifyDirectoryIdentity(path)
	if err != nil {
		return err
	}
	if !os.SameFile(stored, current) {
		return codeError(CodeVerificationFailed)
	}
	return nil
}

// publish moves already validated parts and a staged helper into their final
// private names. It holds mu, so Verify, Start and Remove cannot observe a
// half-published directory.
func (i *Installer) publish(ctx context.Context, op *installOperation, modelPart string, modelSize int64, archivePart, stage string, proof *helperProof) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.removing || i.op != op {
		return errCanceled
	}
	if ctx.Err() != nil {
		return errCanceled
	}
	if err := i.verifyRoots(); err != nil {
		return err
	}
	target := runtimeTarget()
	modelFinal := filepath.Join(i.cacheDir, modelFilename())
	archiveFinal := filepath.Join(i.cacheDir, archiveFilename(target))
	helperFinal := filepath.Join(i.cacheDir, helperDirectoryName(target))

	modelInfo, err := privateFileIdentity(modelPart, false)
	if err != nil || modelInfo.Size() != modelSize {
		return codeError(CodeDownloadCorrupt)
	}
	archiveInfo, err := privateFileIdentity(archivePart, false)
	if err != nil {
		return codeError(CodeDownloadCorrupt)
	}
	stageInfo, err := verifyDirectoryIdentity(stage)
	if err != nil || !os.SameFile(stageInfo, proof.dirInfo) {
		return codeError(CodeVerificationFailed)
	}
	// Retire the old artifact scope before changing any final name, even
	// if publication later fails after changing only part of the layout.
	i.reuseEpoch.Add(1)
	defer i.reuseEpoch.Add(1)
	i.generation++
	if err := removeArtifactFile(modelFinal, false); err != nil {
		return err
	}
	if err := removeArtifactFile(archiveFinal, false); err != nil {
		return err
	}
	if err := removeHelperDirectory(helperFinal); err != nil {
		return err
	}

	cleanup := func() {
		_ = os.Remove(modelFinal)
		_ = os.Remove(archiveFinal)
		_ = os.RemoveAll(helperFinal)
	}
	if err := os.Rename(archivePart, archiveFinal); err != nil {
		return codeError(CodeInstallFailed)
	}
	if err := os.Rename(stage, helperFinal); err != nil {
		cleanup()
		return codeError(CodeInstallFailed)
	}
	if err := os.Rename(modelPart, modelFinal); err != nil {
		cleanup()
		return codeError(CodeInstallFailed)
	}

	if err := verifyPublishedPaths(modelInfo, archiveInfo, stageInfo, proof, modelFinal, archiveFinal, helperFinal); err != nil {
		cleanup()
		return err
	}
	if err := syncDirectory(i.cacheDir); err != nil {
		cleanup()
		return codeError(CodeInstallFailed)
	}
	return nil
}

func verifyPublishedPaths(modelInfo, archiveInfo, stageInfo os.FileInfo, proof *helperProof, modelFinal, archiveFinal, helperFinal string) error {
	currentModel, err := privateFileIdentity(modelFinal, false)
	if err != nil || !os.SameFile(modelInfo, currentModel) {
		return codeError(CodeVerificationFailed)
	}
	currentArchive, err := privateFileIdentity(archiveFinal, false)
	if err != nil || !os.SameFile(archiveInfo, currentArchive) {
		return codeError(CodeVerificationFailed)
	}
	currentDir, err := verifyDirectoryIdentity(helperFinal)
	if err != nil || !os.SameFile(stageInfo, currentDir) {
		return codeError(CodeVerificationFailed)
	}
	for name, file := range proof.files {
		current, err := privateFileIdentity(filepath.Join(helperFinal, name), proof.layout.executables[name])
		if err != nil || !os.SameFile(file.info, current) {
			return codeError(CodeVerificationFailed)
		}
	}
	return nil
}

func removeArtifactFile(path string, executable bool) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return codeError(CodeVerificationFailed)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return codeError(CodeVerificationFailed)
	}
	if executable {
		if err := platform.VerifyPrivateExecutable(path); err != nil {
			return codeError(CodeVerificationFailed)
		}
	} else if err := platform.VerifyPrivateFile(path); err != nil {
		return codeError(CodeVerificationFailed)
	}
	if err := os.Remove(path); err != nil {
		return codeError(CodeInstallFailed)
	}
	return nil
}

func removeHelperDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return codeError(CodeVerificationFailed)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return codeError(CodeVerificationFailed)
	}
	if err := platform.VerifyPrivateDir(path); err != nil {
		return codeError(CodeVerificationFailed)
	}
	if err := os.RemoveAll(path); err != nil {
		return codeError(CodeInstallFailed)
	}
	return nil
}

// helperProof is the verified private helper layout derived from the archive's
// own member bytes, never from a sidecar digest.
type helperProof struct {
	layout    helperLayout
	dirInfo   os.FileInfo
	files     map[string]fileProof
	exeSHA    string
	vulkan    string
	vulkanSHA string
}

type fileProof struct {
	info   os.FileInfo
	digest string
	size   int64
}

// extractHelper reads only whitelisted flat members and writes each with the
// pinned mode. Archive metadata is not trusted: names, duplicate entries,
// symlinks, path escapes, expanded size and entry count are checked from the
// archive and again from the written private files.
func (i *Installer) extractHelper(ctx context.Context, archivePath, stage, target string) (*helperProof, error) {
	layout := layoutFor(target)
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, codeError(CodeDownloadCorrupt)
	}
	defer zr.Close()
	if len(zr.File) == 0 || len(zr.File) > maxHelperEntries {
		return nil, codeError(CodeDownloadCorrupt)
	}
	proof := &helperProof{layout: layout, files: make(map[string]fileProof, len(layout.allowed))}
	var expanded uint64
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, errCanceled
		}
		name := entry.Name
		if !safeBaseName(name) {
			return nil, codeError(CodeDownloadCorrupt)
		}
		mode, allowed := layout.allowed[name]
		if !allowed {
			return nil, codeError(CodeDownloadCorrupt)
		}
		if _, seen := proof.files[name]; seen {
			return nil, codeError(CodeDownloadCorrupt)
		}
		if entry.FileInfo().IsDir() || entry.Mode()&os.ModeSymlink != 0 {
			return nil, codeError(CodeDownloadCorrupt)
		}
		if entry.UncompressedSize64 > uint64(maxHelperExpandedBytes)-expanded {
			return nil, codeError(CodeDownloadCorrupt)
		}
		written, err := writeZipMember(entry, stage, name, mode)
		if err != nil {
			return nil, err
		}
		if expanded+uint64(written) > uint64(maxHelperExpandedBytes) {
			return nil, codeError(CodeDownloadCorrupt)
		}
		expanded += uint64(written)

		path := filepath.Join(stage, name)
		digest, info, size, err := hashPrivateFile(ctx, path, maxHelperExpandedBytes, layout.executables[name])
		if err != nil || size != written {
			return nil, codeError(CodeVerificationFailed)
		}
		proof.files[name] = fileProof{info: info, digest: digest, size: size}
		switch name {
		case layout.exe:
			proof.exeSHA = digest
		case layout.vulkan:
			proof.vulkan = name
			proof.vulkanSHA = digest
		}
	}
	if _, ok := proof.files[layout.exe]; !ok {
		return nil, codeError(CodeDownloadCorrupt)
	}
	if layout.vulkan != "" {
		if _, ok := proof.files[layout.vulkan]; !ok {
			return nil, codeError(CodeDownloadCorrupt)
		}
	}
	for _, license := range layout.licenses {
		if _, ok := proof.files[license]; !ok {
			return nil, codeError(CodeDownloadCorrupt)
		}
	}
	dirInfo, err := verifyDirectoryIdentity(stage)
	if err != nil {
		return nil, err
	}
	proof.dirInfo = dirInfo
	return proof, nil
}

// writeZipMember creates one private member through a platform-created
// temporary file, so a zip header cannot choose a path or a looser mode.
func writeZipMember(entry *zip.File, stage, name string, mode os.FileMode) (int64, error) {
	rc, err := entry.Open()
	if err != nil {
		return 0, codeError(CodeDownloadCorrupt)
	}
	defer rc.Close()

	temp, err := platform.CreatePrivateTemp(stage, ".member-*")
	if err != nil {
		return 0, codeError(CodeInstallFailed)
	}
	tempName := temp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()
	written, err := io.Copy(temp, io.LimitReader(rc, maxHelperExpandedBytes+1))
	if err != nil {
		return 0, codeError(CodeDownloadCorrupt)
	}
	if written > maxHelperExpandedBytes {
		return 0, codeError(CodeDownloadCorrupt)
	}
	if mode == 0o700 {
		if err := temp.Chmod(0o700); err != nil {
			return 0, codeError(CodeInstallFailed)
		}
	} else if err := temp.Chmod(0o600); err != nil {
		return 0, codeError(CodeInstallFailed)
	}
	if err := temp.Sync(); err != nil {
		return 0, codeError(CodeInstallFailed)
	}
	if err := temp.Close(); err != nil {
		return 0, codeError(CodeInstallFailed)
	}
	if err := os.Rename(tempName, filepath.Join(stage, name)); err != nil {
		return 0, codeError(CodeInstallFailed)
	}
	cleanup = false
	return written, nil
}

// Verify revalidates every private artifact from its actual bytes and returns a
// single-use credential bound to this installer and generation. It never
// trusts a sidecar digest, file size alone, or a caller-provided path.
func (i *Installer) Verify(ctx context.Context) (*VerifiedArtifacts, error) {
	if ctx == nil {
		return nil, codeError(CodeInvalid)
	}
	target := runtimeTarget()
	if !hasSupportedHelper(i.manifest, target) {
		return nil, codeError(CodeUnsupported)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, codeError(CodeCanceled)
	}
	proof, err := i.verifyInstalledLocked(ctx, target)
	if err != nil {
		if errors.Is(err, errCanceled) || ctx.Err() != nil {
			return nil, codeError(CodeCanceled)
		}
		i.installed = false
		i.lastErr = errorCode(err)
		return nil, err
	}
	i.installed = true
	i.lastErr = ""
	return &VerifiedArtifacts{
		owner:      i,
		generation: i.generation,
		shared:     &credentialUse{},
		proof:      proof,
	}, nil
}

func (i *Installer) verifyInstalledLocked(ctx context.Context, target string) (*artifactProof, error) {
	if err := i.verifyRoots(); err != nil {
		return nil, err
	}
	helper, ok := i.manifest.helperFor(target)
	if !ok {
		return nil, codeError(CodeUnsupported)
	}
	layout := layoutFor(target)
	modelPath := filepath.Join(i.cacheDir, modelFilename())
	archivePath := filepath.Join(i.cacheDir, archiveFilename(target))
	helperDir := filepath.Join(i.cacheDir, helperDirectoryName(target))

	currentDir, err := verifyDirectoryIdentity(i.cacheDir)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	if !os.SameFile(i.cacheInfo, currentDir) {
		return nil, codeError(CodeVerificationFailed)
	}
	modelInfo, err := os.Lstat(modelPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, codeError(CodeNotInstalled)
	}
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	if _, err := privateFileIdentity(modelPath, false); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	modelSHA, modelInfo, modelSize, err := hashPrivateFile(ctx, modelPath, i.manifest.Model.Size, false)
	if err != nil {
		return nil, verificationError(err)
	}
	if modelInfo.Size() != i.manifest.Model.Size || modelSHA != i.manifest.Model.SHA256 {
		return nil, codeError(CodeVerificationFailed)
	}
	archiveSHA, archiveInfo, archiveSize, err := hashPrivateFile(ctx, archivePath, maxHelperArchiveBytes, false)
	if err != nil {
		return nil, verificationError(err)
	}
	if archiveSHA != helper.SHA256 {
		return nil, codeError(CodeVerificationFailed)
	}

	dirInfo, err := verifyDirectoryIdentity(helperDir)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	entries, err := os.ReadDir(helperDir)
	if err != nil || len(entries) != len(layout.allowed) {
		return nil, codeError(CodeVerificationFailed)
	}
	files := make(map[string]fileProof, len(layout.allowed))
	var exeSHA, vulkanSHA, vulkanName string
	for _, entry := range entries {
		name := entry.Name()
		mode, allowed := layout.allowed[name]
		if !allowed || entry.IsDir() {
			return nil, codeError(CodeVerificationFailed)
		}
		path := filepath.Join(helperDir, name)
		digest, info, size, err := hashPrivateFile(ctx, path, maxHelperExpandedBytes, layout.executables[name])
		if err != nil || info.Mode().Perm() != mode && runtime.GOOS != "windows" {
			return nil, verificationError(err)
		}
		files[name] = fileProof{info: info, digest: digest, size: size}
		switch name {
		case layout.exe:
			exeSHA = digest
		case layout.vulkan:
			vulkanName = name
			vulkanSHA = digest
		}
	}
	if exeSHA == "" {
		return nil, codeError(CodeVerificationFailed)
	}
	for _, license := range layout.licenses {
		if _, ok := files[license]; !ok {
			return nil, codeError(CodeVerificationFailed)
		}
	}
	// The archive is the pinned source of truth. Derive each member digest
	// from its actual bytes and require the installed bytes to match, so a
	// sidecar file or an in-place replacement can never define trust.
	members, err := archiveMemberDigests(ctx, archivePath, layout)
	if err != nil {
		return nil, err
	}
	if len(members) != len(files) {
		return nil, codeError(CodeVerificationFailed)
	}
	for name, want := range members {
		installed, ok := files[name]
		if !ok || installed.digest != want.digest || installed.size != want.size {
			return nil, codeError(CodeVerificationFailed)
		}
	}
	return &artifactProof{
		target:      target,
		cacheDir:    i.cacheDir,
		helperDir:   helperDir,
		modelPath:   modelPath,
		archivePath: archivePath,
		cacheInfo:   currentDir,
		helperInfo:  dirInfo,
		modelInfo:   modelInfo,
		archiveInfo: archiveInfo,
		files:       files,
		modelSHA:    modelSHA,
		modelSize:   modelSize,
		archiveSHA:  archiveSHA,
		archiveSize: archiveSize,
		exeSHA:      exeSHA,
		exeName:     layout.exe,
		vulkanName:  vulkanName,
		vulkanSHA:   vulkanSHA,
		layout:      layout,
	}, nil
}

// archiveMemberDigests reads only the whitelisted flat members of a verified
// private archive and returns their actual digests. The archive itself was
// checked against the pinned archive SHA before this call; these digests bind
// the extracted executable and licenses to that same pinned content.
func archiveMemberDigests(ctx context.Context, archivePath string, layout helperLayout) (map[string]fileProof, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, codeError(CodeDownloadCorrupt)
	}
	defer zr.Close()
	if len(zr.File) == 0 || len(zr.File) > maxHelperEntries {
		return nil, codeError(CodeDownloadCorrupt)
	}
	out := make(map[string]fileProof, len(layout.allowed))
	var expanded uint64
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, errCanceled
		}
		name := entry.Name
		if !safeBaseName(name) {
			return nil, codeError(CodeDownloadCorrupt)
		}
		if _, allowed := layout.allowed[name]; !allowed {
			return nil, codeError(CodeDownloadCorrupt)
		}
		if _, seen := out[name]; seen {
			return nil, codeError(CodeDownloadCorrupt)
		}
		if entry.FileInfo().IsDir() || entry.Mode()&os.ModeSymlink != 0 {
			return nil, codeError(CodeDownloadCorrupt)
		}
		remaining := uint64(maxHelperExpandedBytes) - expanded
		if entry.UncompressedSize64 > remaining {
			return nil, codeError(CodeDownloadCorrupt)
		}
		rc, err := entry.Open()
		if err != nil {
			return nil, codeError(CodeDownloadCorrupt)
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(rc, int64(remaining)+1))
		closeErr := rc.Close()
		if copyErr != nil || closeErr != nil || n < 0 || uint64(n) > remaining {
			return nil, codeError(CodeDownloadCorrupt)
		}
		expanded += uint64(n)
		out[name] = fileProof{digest: hex.EncodeToString(h.Sum(nil)), size: n}
	}
	if _, ok := out[layout.exe]; !ok {
		return nil, codeError(CodeDownloadCorrupt)
	}
	if layout.vulkan != "" {
		if _, ok := out[layout.vulkan]; !ok {
			return nil, codeError(CodeDownloadCorrupt)
		}
	}
	for _, license := range layout.licenses {
		if _, ok := out[license]; !ok {
			return nil, codeError(CodeDownloadCorrupt)
		}
	}
	return out, nil
}

func verificationError(err error) error {
	if err == nil || errors.Is(err, errCanceled) {
		if errors.Is(err, errCanceled) {
			return errCanceled
		}
		return codeError(CodeVerificationFailed)
	}
	if errors.Is(err, os.ErrNotExist) {
		return codeError(CodeNotInstalled)
	}
	return codeError(CodeVerificationFailed)
}

// VerifiedArtifacts is the installer's only startup credential. Every field is
// private: callers cannot construct one from paths or digests. A copy shares
// credentialUse, so copying the struct cannot bypass single use.
type VerifiedArtifacts struct {
	owner      *Installer
	generation uint64
	shared     *credentialUse
	proof      *artifactProof
}

type credentialUse struct {
	used atomic.Bool
}

// artifactProof binds the exact identities and full digests observed by
// Verify. consume rechecks them under the installer lock.
type artifactProof struct {
	target      string
	cacheDir    string
	helperDir   string
	modelPath   string
	archivePath string
	cacheInfo   os.FileInfo
	helperInfo  os.FileInfo
	modelInfo   os.FileInfo
	archiveInfo os.FileInfo
	files       map[string]fileProof
	modelSHA    string
	modelSize   int64
	archiveSHA  string
	archiveSize int64
	exeSHA      string
	exeName     string
	vulkanName  string
	vulkanSHA   string
	layout      helperLayout
}

// verifiedFiles is the package-private launch material Task 8 consumes. It is
// never exported, so a caller cannot obtain a path or digest without a
// successfully consumed credential.
type verifiedFiles struct {
	ModelPath        string
	ModelSHA         string
	HelperDir        string
	ArchivePath      string
	ArchiveSHA       string
	CPUExecutable    string
	CPUExecutableSHA string
	GPUExecutable    string
	GPUExecutableSHA string
}

// consume burns the credential and returns its launch material after a full
// re-verification under the installer lock. Task 8's process start must use
// withCredential instead so the same lock remains held through the start call.
func (a *VerifiedArtifacts) consume(ctx context.Context) (verifiedFiles, error) {
	var files verifiedFiles
	err := a.withCredential(ctx, func(verified verifiedFiles) error {
		files = verified
		return nil
	})
	return files, err
}

func (a *VerifiedArtifacts) withCredential(ctx context.Context, start func(verifiedFiles) error) error {
	if a == nil || a.owner == nil {
		return codeError(CodeCredentialInvalid)
	}
	return a.owner.withCredential(ctx, a, start)
}

// withCredential burns the credential, revalidates generation, roots,
// directory and file identities and full digests, and invokes start while
// holding the installer operation lock. A publish or Remove therefore cannot
// enter the verification-to-start window. The lock is released only when start
// returns, which is the point Task 8 has finished the process start call. start
// must not call back into this Installer while the lock is held.
func (i *Installer) withCredential(ctx context.Context, a *VerifiedArtifacts, start func(verifiedFiles) error) error {
	if i == nil || a == nil || a.owner != i || a.shared == nil || a.proof == nil {
		return codeError(CodeCredentialInvalid)
	}
	if !a.shared.used.CompareAndSwap(false, true) {
		return codeError(CodeCredentialInvalid)
	}
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	if ctx.Err() != nil {
		return codeError(CodeCanceled)
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if a.generation != i.generation || !i.installed {
		return codeError(CodeCredentialInvalid)
	}
	if ctx.Err() != nil {
		return codeError(CodeCanceled)
	}
	if err := i.verifyProofLocked(ctx, a.proof); err != nil {
		if errors.Is(err, errCanceled) || ctx.Err() != nil {
			i.installed = false
			i.lastErr = CodeCanceled
			return codeError(CodeCanceled)
		}
		i.installed = false
		i.lastErr = errorCode(err)
		return codeError(CodeCredentialInvalid)
	}
	if start == nil {
		return codeError(CodeInvalid)
	}
	return start(a.proof.launchFiles())
}

func (i *Installer) consume(ctx context.Context, a *VerifiedArtifacts) (verifiedFiles, error) {
	if i == nil || a == nil || a.owner != i {
		return verifiedFiles{}, codeError(CodeCredentialInvalid)
	}
	return a.consume(ctx)
}

func (i *Installer) verifyProofLocked(ctx context.Context, proof *artifactProof) error {
	if proof == nil || proof.layout.exe == "" {
		return codeError(CodeVerificationFailed)
	}
	if err := i.verifyRoots(); err != nil {
		return err
	}
	cacheInfo, err := verifyDirectoryIdentity(proof.cacheDir)
	if err != nil || !os.SameFile(proof.cacheInfo, cacheInfo) {
		return codeError(CodeVerificationFailed)
	}
	modelSHA, modelInfo, modelSize, err := hashPrivateFile(ctx, proof.modelPath, proof.modelSize, false)
	if err != nil || !os.SameFile(proof.modelInfo, modelInfo) ||
		modelSize != proof.modelSize || modelSHA != proof.modelSHA {
		return codeError(CodeVerificationFailed)
	}
	archiveSHA, archiveInfo, archiveSize, err := hashPrivateFile(ctx, proof.archivePath, maxHelperArchiveBytes, false)
	if err != nil || !os.SameFile(proof.archiveInfo, archiveInfo) ||
		archiveSize != proof.archiveSize || archiveSHA != proof.archiveSHA {
		return codeError(CodeVerificationFailed)
	}
	helperInfo, err := verifyDirectoryIdentity(proof.helperDir)
	if err != nil || !os.SameFile(proof.helperInfo, helperInfo) {
		return codeError(CodeVerificationFailed)
	}
	entries, err := os.ReadDir(proof.helperDir)
	if err != nil || len(entries) != len(proof.files) {
		return codeError(CodeVerificationFailed)
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		want, ok := proof.files[name]
		if !ok || entry.IsDir() || seen[name] {
			return codeError(CodeVerificationFailed)
		}
		seen[name] = true
		current, err := privateFileIdentity(filepath.Join(proof.helperDir, name), proof.layout.executables[name])
		if err != nil || !os.SameFile(want.info, current) {
			return codeError(CodeVerificationFailed)
		}
		digest, _, size, err := hashPrivateFile(ctx, filepath.Join(proof.helperDir, name), maxHelperExpandedBytes, proof.layout.executables[name])
		if err != nil || digest != want.digest || size != want.size {
			return codeError(CodeVerificationFailed)
		}
	}
	for name := range proof.files {
		if !seen[name] {
			return codeError(CodeVerificationFailed)
		}
	}
	return nil
}

func (p *artifactProof) launchFiles() verifiedFiles {
	cpu := filepath.Join(p.helperDir, p.exeName)
	gpu, gpuSHA := cpu, p.exeSHA
	if p.vulkanName != "" {
		gpu = filepath.Join(p.helperDir, p.vulkanName)
		gpuSHA = p.vulkanSHA
	}
	return verifiedFiles{
		ModelPath:        p.modelPath,
		ModelSHA:         p.modelSHA,
		HelperDir:        p.helperDir,
		ArchivePath:      p.archivePath,
		ArchiveSHA:       p.archiveSHA,
		CPUExecutable:    cpu,
		CPUExecutableSHA: p.exeSHA,
		GPUExecutable:    gpu,
		GPUExecutableSHA: gpuSHA,
	}
}

// Remove cancels the current operation, fences old credentials by advancing the
// generation, and deletes the private artifacts. It reports only the actual
// result; it never claims success after a failed removal.
func (i *Installer) Remove(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	i.mu.Lock()
	if i.removing {
		i.mu.Unlock()
		return codeError(CodeBusy)
	}
	i.removing = true
	i.reuseEpoch.Add(1)
	var done chan struct{}
	if i.op != nil && i.op.running {
		i.op.cancel()
		done = i.op.done
	}
	i.mu.Unlock()

	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			i.mu.Lock()
			i.reuseEpoch.Add(1)
			i.removing = false
			i.mu.Unlock()
			return codeError(CodeCanceled)
		}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	defer i.reuseEpoch.Add(1)
	if ctx.Err() != nil {
		i.removing = false
		return codeError(CodeCanceled)
	}
	i.installed = false
	i.generation++
	i.lastErr = ""
	if err := i.verifyRoots(); err != nil {
		i.removing = false
		return err
	}
	entries, err := os.ReadDir(i.cacheDir)
	if err != nil {
		i.removing = false
		return codeError(CodeInstallFailed)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(i.cacheDir, entry.Name())); err != nil {
			i.removing = false
			return codeError(CodeInstallFailed)
		}
	}
	if err := syncDirectory(i.cacheDir); err != nil {
		i.removing = false
		return codeError(CodeInstallFailed)
	}
	i.op = nil
	i.doneBytes = 0
	i.removing = false
	return nil
}

// privateFileIdentity validates a private regular file and returns the same
// object observed before and after the platform check. Unix executables use
// exactly 0700; licenses and models use 0600. Windows uses the DACL policy.
func privateFileIdentity(path string, executable bool) (os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, codeError(CodeVerificationFailed)
	}
	if executable {
		if err := platform.VerifyPrivateExecutable(path); err != nil {
			return nil, codeError(CodeVerificationFailed)
		}
	} else if err := platform.VerifyPrivateFile(path); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	after, err := os.Lstat(path)
	if err != nil || after.Mode()&os.ModeSymlink != 0 || !after.Mode().IsRegular() ||
		!os.SameFile(before, after) {
		return nil, codeError(CodeVerificationFailed)
	}
	return before, nil
}

// verifyDirectoryIdentity validates a private directory and returns the same
// object observed before and after the platform policy check.
func verifyDirectoryIdentity(path string) (os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.IsDir() {
		return nil, codeError(CodeVerificationFailed)
	}
	if err := platform.VerifyPrivateDir(path); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	after, err := os.Lstat(path)
	if err != nil || after.Mode()&os.ModeSymlink != 0 || !after.IsDir() ||
		!os.SameFile(before, after) {
		return nil, codeError(CodeVerificationFailed)
	}
	return before, nil
}

// hashPrivateFile streams a private regular file under a context and a hard
// size bound. Identity is checked before and after the read; the returned
// digest and size are from the same opened object.
func hashPrivateFile(ctx context.Context, path string, max int64, executable bool) (string, os.FileInfo, int64, error) {
	before, err := privateFileIdentity(path, executable)
	if err != nil {
		return "", nil, 0, err
	}
	if max >= 0 && before.Size() > max {
		return "", nil, 0, codeError(CodeVerificationFailed)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nil, 0, codeError(CodeVerificationFailed)
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		_ = f.Close()
		return "", nil, 0, codeError(CodeVerificationFailed)
	}
	h := sha256.New()
	buf := make([]byte, maxArtifactReadBytes)
	var n int64
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				_ = f.Close()
				return "", nil, 0, errCanceled
			}
		}
		k, readErr := f.Read(buf)
		if k > 0 {
			n += int64(k)
			if max >= 0 && n > max {
				_ = f.Close()
				return "", nil, 0, codeError(CodeVerificationFailed)
			}
			_, _ = h.Write(buf[:k])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = f.Close()
			return "", nil, 0, codeError(CodeVerificationFailed)
		}
	}
	if err := f.Close(); err != nil {
		return "", nil, 0, codeError(CodeVerificationFailed)
	}
	after, err := os.Lstat(path)
	if err != nil || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, after) ||
		after.Size() != before.Size() || n != before.Size() {
		return "", nil, 0, codeError(CodeVerificationFailed)
	}
	return hex.EncodeToString(h.Sum(nil)), before, n, nil
}

// syncDirectory makes publication durable where the OS supports a directory
// fsync. Windows has no equivalent through os.File, so the error is ignored
// only there.
func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if runtime.GOOS == "windows" {
		return nil
	}
	return f.Sync()
}
