package pii

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"

	"sluice/internal/platform"
	"sluice/internal/privacy"
)

// guardInstaller owns AstrLink Guard's three pinned files below the guard's own
// private directory. It shares the operation, resume and verification idioms of
// Installer, but its file set, sizes and digests are compile-time constants and
// it never starts a helper process or accepts a caller URL.
//
// Each file is downloaded into its resumable .part path and verified from its
// actual bytes there; the verified parts are then renamed over their final
// names. The detector loads the file set only through a generation-bound
// credential that re-verifies every digest, so a set left mixed by an
// interrupted publish is refused rather than parsed.
type guardInstaller struct {
	ctx      context.Context
	stateDir string
	dir      string
	manifest guardManifest
	deps     InstallDeps

	rootInfo   os.FileInfo
	privInfo   os.FileInfo
	dirInfo    os.FileInfo
	reuseEpoch artifactEpoch

	mu         sync.Mutex
	op         *guardOperation
	seq        uint64
	generation uint64
	installed  bool
	removing   bool
	lastErr    string
	doneBytes  int64
}

type guardOperation struct {
	endMutation func()
	id          string
	cancel      context.CancelFunc
	done        chan struct{}
	running     bool
	doneBytes   atomic.Int64
}

// newGuardInstaller prepares the guard's private directory and pins the fixed
// manifest. ctx must be the Backend's Core lifetime context.
func newGuardInstaller(ctx context.Context, stateDir string, manifest guardManifest, deps InstallDeps) (*guardInstaller, error) {
	if ctx == nil || stateDir == "" {
		return nil, codeError(CodeInvalid)
	}
	absolute, err := filepath.Abs(stateDir)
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
	privacyDir := privacyDirectory(absolute)
	if err := platform.EnsurePrivateDir(privacyDir); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	privInfo, err := verifyDirectoryIdentity(privacyDir)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	dir := guardDirectory(absolute)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	dirInfo, err := verifyDirectoryIdentity(dir)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	return &guardInstaller{
		ctx:      ctx,
		stateDir: absolute,
		dir:      dir,
		manifest: manifest,
		deps:     deps,
		rootInfo: rootInfo,
		privInfo: privInfo,
		dirInfo:  dirInfo,
	}, nil
}

func (g *guardInstaller) verifyRoots() error {
	if err := verifyStoredDirectory(g.stateDir, g.rootInfo); err != nil {
		return err
	}
	if err := verifyStoredDirectory(privacyDirectory(g.stateDir), g.privInfo); err != nil {
		return err
	}
	if err := verifyStoredDirectory(g.dir, g.dirInfo); err != nil {
		return err
	}
	return nil
}

// Status is the path-free artifact state. Installed is true only after this
// installer verified every byte; quickInstalled is only a presence/size
// check, matching the parent installer's status contract.
func (g *guardInstaller) Status() privacy.ModelStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.statusLocked()
}

// reuseGeneration returns the cache reuse epoch without waiting on installer work.
func (g *guardInstaller) reuseGeneration() uint64 {
	if g == nil {
		return 0
	}
	return g.reuseEpoch.Load()
}

// InstalledPresenceAt reports the cheap private presence/size layout and binds
// it to one install epoch. A cache-only reuse handoff uses it after a restart
// without loading the model or starting a helper. The epoch brackets metadata
// I/O, relying on immutable directory pins.
func (g *guardInstaller) InstalledPresenceAt(epoch uint64) bool {
	return g != nil && g.reuseEpoch.current(epoch) && g.quickInstalled() && g.reuseEpoch.current(epoch)
}

func (g *guardInstaller) statusLocked() privacy.ModelStatus {
	status := privacy.ModelStatus{
		Supported: guardSupportedTarget(),
		Size:      g.manifest.Size(),
		Total:     g.manifest.Size(),
		ModelID:   guardModelID,
		Device:    privacy.ModelDeviceUnknown,
		Done:      g.doneBytes,
		ErrorCode: g.lastErr,
	}
	if !status.Supported {
		return status
	}
	status.Installed = g.installed && g.quickInstalled()
	if g.op != nil {
		status.OperationID = g.op.id
		status.Downloading = g.op.running
		status.Done = g.op.doneBytes.Load()
	}
	return status
}

// quickInstalled only proves that every fixed name exists as a private
// regular file of the pinned size. It never promotes presence to a verified
// install and never reads a digest.
func (g *guardInstaller) quickInstalled() bool {
	if err := g.verifyRoots(); err != nil {
		return false
	}
	for _, asset := range g.manifest.Files {
		path := guardAssetPath(g.dir, asset)
		if info, err := privateFileIdentity(path, false); err != nil || info.Size() != asset.Size {
			return false
		}
	}
	return true
}

// Start creates or returns the single installation operation. It derives from
// the constructor's Core lifetime context, so a long download is bounded by the
// header and stall deadlines rather than by a caller's short HTTP context.
func (g *guardInstaller) Start() (privacy.DownloadReceipt, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !guardSupportedTarget() {
		return privacy.DownloadReceipt{}, codeError(CodeUnsupported)
	}
	if g.ctx.Err() != nil {
		return privacy.DownloadReceipt{}, codeError(CodeCanceled)
	}
	if g.removing {
		return privacy.DownloadReceipt{}, codeError(CodeBusy)
	}
	if g.installed && g.quickInstalled() {
		receipt := privacy.DownloadReceipt{State: ReceiptInstalled}
		if g.op != nil {
			receipt.OperationID = g.op.id
		}
		return receipt, nil
	}
	if g.op != nil && g.op.running {
		return privacy.DownloadReceipt{OperationID: g.op.id, State: ReceiptDownloading}, nil
	}
	var endMutation func()
	if g.deps.AcquireMutation != nil {
		var err error
		endMutation, err = g.deps.AcquireMutation()
		if err != nil {
			return privacy.DownloadReceipt{}, codeError(CodeBusy)
		}
	}
	opCtx, cancel := context.WithCancel(g.ctx)
	g.seq++
	op := &guardOperation{
		endMutation: endMutation,
		id:          strconv.FormatUint(g.seq, 10),
		cancel:      cancel,
		done:        make(chan struct{}),
		running:     true,
	}
	g.op = op
	g.lastErr = ""
	g.doneBytes = 0
	go g.run(op, opCtx)
	return privacy.DownloadReceipt{OperationID: op.id, State: ReceiptDownloading}, nil
}

// Cancel stops the current operation. A verified part is retained for a later
// resume, and cancellation is not reported as an error.
func (g *guardInstaller) Cancel() {
	g.mu.Lock()
	if g.op != nil && g.op.running {
		g.op.cancel()
	}
	g.mu.Unlock()
}

// CancelAndWait stops the current operation and joins it. A cancellation that
// cannot be joined within ctx is reported as a fixed failure rather than as
// success.
func (g *guardInstaller) CancelAndWait(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	g.mu.Lock()
	op := g.op
	var done chan struct{}
	if op != nil {
		op.cancel()
		done = op.done
	}
	g.mu.Unlock()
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

func (g *guardInstaller) run(op *guardOperation, ctx context.Context) {
	err := g.install(ctx, op)
	op.cancel()
	g.mu.Lock()
	if g.op == op {
		op.running = false
		switch {
		case err == nil:
			// publish already committed the artifact state under mu.
		case errors.Is(err, errCanceled), errors.Is(err, context.Canceled):
			g.lastErr = ""
		default:
			g.installed = false
			g.lastErr = errorCode(err)
		}
	}
	g.mu.Unlock()
	if op.endMutation != nil {
		op.endMutation()
	}
	close(op.done)
}

// install fetches every pinned file into its resumable part, verifies it from
// its actual bytes, and only then renames the verified parts over their final
// names. Nothing is published when any fetch or verification fails.
func (g *guardInstaller) install(ctx context.Context, op *guardOperation) error {
	if err := g.verifyRoots(); err != nil {
		return err
	}
	var total int64
	for _, asset := range g.manifest.Files {
		if err := ctx.Err(); err != nil {
			return errCanceled
		}
		base := total
		if err := fetchArtifact(ctx, g.deps, g.manifest.URL(asset), guardPartPath(g.dir, asset), asset.Size, asset.Size, asset.SHA, func(n int64) {
			op.doneBytes.Store(base + n)
		}); err != nil {
			return err
		}
		total += asset.Size
		op.doneBytes.Store(total)
	}
	if err := ctx.Err(); err != nil {
		return errCanceled
	}
	if err := g.verifyRoots(); err != nil {
		return err
	}
	return g.publish(ctx, op)
}

// publish renames the verified parts over their final names under mu, so
// Verify, Start and Remove cannot observe the directory mid-publish. Every
// final file is then checked as a private regular file of the pinned size; the
// full digests are checked again before the model is loaded.
func (g *guardInstaller) publish(ctx context.Context, op *guardOperation) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.removing || g.op != op {
		return errCanceled
	}
	if ctx.Err() != nil {
		return errCanceled
	}
	if err := g.verifyRoots(); err != nil {
		return err
	}
	// Every part was digest-verified as it was fetched. Re-digest the full set
	// here while mu is held, so a part replaced after its check can never be
	// published, and the loaded set is provable before installed is claimed.
	for _, asset := range g.manifest.Files {
		digest, _, size, err := hashPrivateFile(ctx, guardPartPath(g.dir, asset), asset.Size, false)
		if errors.Is(err, errCanceled) {
			return errCanceled
		}
		if err != nil || size != asset.Size || digest != asset.SHA {
			return codeError(CodeDownloadCorrupt)
		}
	}
	if ctx.Err() != nil {
		return errCanceled
	}
	g.reuseEpoch.Add(1)
	defer g.reuseEpoch.Add(1)
	for _, asset := range g.manifest.Files {
		final := guardAssetPath(g.dir, asset)
		if err := removeArtifactFile(final, false); err != nil {
			return err
		}
		if err := os.Rename(guardPartPath(g.dir, asset), final); err != nil {
			return codeError(CodeInstallFailed)
		}
	}
	if err := syncDirectory(g.dir); err != nil {
		return codeError(CodeInstallFailed)
	}
	for _, asset := range g.manifest.Files {
		info, err := privateFileIdentity(guardAssetPath(g.dir, asset), false)
		if err != nil || info.Size() != asset.Size {
			return codeError(CodeVerificationFailed)
		}
	}
	if err := verifyStoredDirectory(g.dir, g.dirInfo); err != nil {
		return codeError(CodeVerificationFailed)
	}
	// Verify must see the new generation as soon as it can see the new files.
	g.generation++
	g.installed = true
	g.lastErr = ""
	op.doneBytes.Store(g.manifest.Size())
	return nil
}

// Verify revalidates every pinned file from its actual bytes and returns a
// generation-bound single-use credential. The credential must be consumed to
// obtain the bytes the model parses, so the bytes loaded are the bytes checked.
func (g *guardInstaller) Verify(ctx context.Context) (*guardCredential, error) {
	if ctx == nil {
		return nil, codeError(CodeInvalid)
	}
	if !guardSupportedTarget() {
		return nil, codeError(CodeUnsupported)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, codeError(CodeCanceled)
	}
	if g.removing {
		return nil, codeError(CodeBusy)
	}
	proof, err := g.verifyLocked(ctx)
	if err != nil {
		if errors.Is(err, errCanceled) || ctx.Err() != nil {
			return nil, codeError(CodeCanceled)
		}
		g.installed = false
		g.lastErr = errorCode(err)
		return nil, err
	}
	g.installed = true
	g.lastErr = ""
	return &guardCredential{owner: g, generation: g.generation, proof: proof, shared: &credentialUse{}}, nil
}

func (g *guardInstaller) verifyLocked(ctx context.Context) (*guardProof, error) {
	if err := g.verifyRoots(); err != nil {
		return nil, err
	}
	dirInfo, err := verifyDirectoryIdentity(g.dir)
	if err != nil {
		return nil, codeError(CodeVerificationFailed)
	}
	if !os.SameFile(g.dirInfo, dirInfo) {
		return nil, codeError(CodeVerificationFailed)
	}
	files := make([]os.FileInfo, 0, len(g.manifest.Files))
	for _, asset := range g.manifest.Files {
		path := guardAssetPath(g.dir, asset)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, codeError(CodeNotInstalled)
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, codeError(CodeVerificationFailed)
		}
		digest, identity, size, err := hashPrivateFile(ctx, path, asset.Size, false)
		if err != nil {
			if errors.Is(err, errCanceled) {
				return nil, errCanceled
			}
			return nil, codeError(CodeVerificationFailed)
		}
		if size != asset.Size || digest != asset.SHA {
			return nil, codeError(CodeVerificationFailed)
		}
		files = append(files, identity)
	}
	return &guardProof{dirInfo: dirInfo, files: files}, nil
}

// Remove cancels the current operation, fences old credentials by advancing the
// generation, and removes the private files and any resumable parts.
func (g *guardInstaller) Remove(ctx context.Context) error {
	if ctx == nil {
		return codeError(CodeInvalid)
	}
	g.mu.Lock()
	if g.removing {
		g.mu.Unlock()
		return codeError(CodeBusy)
	}
	g.removing = true
	g.reuseEpoch.Add(1)
	var done chan struct{}
	if g.op != nil {
		g.op.cancel()
		done = g.op.done
	}
	g.mu.Unlock()

	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			g.mu.Lock()
			g.reuseEpoch.Add(1)
			g.removing = false
			g.mu.Unlock()
			return codeError(CodeCanceled)
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.reuseEpoch.Add(1)
	if ctx.Err() != nil {
		g.removing = false
		return codeError(CodeCanceled)
	}
	g.installed = false
	g.generation++
	g.lastErr = ""
	g.op = nil
	g.doneBytes = 0
	if err := g.verifyRoots(); err != nil {
		g.removing = false
		return err
	}
	entries, err := os.ReadDir(g.dir)
	if err != nil {
		g.removing = false
		return codeError(CodeInstallFailed)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(g.dir, entry.Name())); err != nil {
			g.removing = false
			return codeError(CodeInstallFailed)
		}
	}
	if err := syncDirectory(g.dir); err != nil {
		g.removing = false
		return codeError(CodeInstallFailed)
	}
	if err := verifyStoredDirectory(g.dir, g.dirInfo); err != nil {
		g.removing = false
		return codeError(CodeVerificationFailed)
	}
	g.removing = false
	return nil
}

// guardCredential is the installer's only load authority. Its fields are
// private, so a caller cannot construct one from a path or an asserted digest.
type guardCredential struct {
	owner      *guardInstaller
	generation uint64
	proof      *guardProof
	shared     *credentialUse
}

type guardProof struct {
	dirInfo os.FileInfo
	files   []os.FileInfo
}

// consume burns the credential and returns the verified bytes for the model
// loader. It hashes the actual bytes it returns, not a separate file read.
func (g *guardInstaller) consume(ctx context.Context, c *guardCredential) ([][]byte, error) {
	if g == nil || c == nil || c.owner != g || c.shared == nil || c.proof == nil {
		return nil, codeError(CodeCredentialInvalid)
	}
	if !c.shared.used.CompareAndSwap(false, true) {
		return nil, codeError(CodeCredentialInvalid)
	}
	if ctx == nil {
		return nil, codeError(CodeInvalid)
	}
	if ctx.Err() != nil {
		return nil, codeError(CodeCanceled)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c.generation != g.generation || !g.installed || g.removing {
		return nil, codeError(CodeCredentialInvalid)
	}
	invalid := func() ([][]byte, error) {
		g.installed = false
		g.lastErr = CodeVerificationFailed
		return nil, codeError(CodeCredentialInvalid)
	}
	proof := c.proof
	if g.verifyRoots() != nil || !os.SameFile(proof.dirInfo, g.dirInfo) || len(proof.files) != len(g.manifest.Files) {
		return invalid()
	}
	data := make([][]byte, 0, len(proof.files))
	for index, asset := range g.manifest.Files {
		if ctx.Err() != nil {
			return nil, codeError(CodeCanceled)
		}
		path := guardAssetPath(g.dir, asset)
		raw, err := platform.ReadPrivateFile(path, asset.Size)
		if err != nil || int64(len(raw)) != asset.Size {
			return invalid()
		}
		info, err := privateFileIdentity(path, false)
		sum := sha256.Sum256(raw)
		if err != nil || !os.SameFile(proof.files[index], info) || hex.EncodeToString(sum[:]) != asset.SHA {
			return invalid()
		}
		data = append(data, raw)
	}
	if ctx.Err() != nil {
		return nil, codeError(CodeCanceled)
	}
	return data, nil
}
