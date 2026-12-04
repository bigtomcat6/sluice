package app

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/privacy/pii"
	"sluice/internal/privacy/pii/guard"
)

type privacyRuntime struct {
	repo    *privacy.Repository
	backend *pii.Backend
	guard   *pii.GuardBackend
	service *privacy.Service
	journal *journal.Journal
	cancel  context.CancelFunc
	// setCoreMode applies the persisted managed-core mode to the guard package.
	// It is a field so a test can observe the startup/publication call without
	// loading the detector; nil uses guard.SetCoreMode.
	setCoreMode func(string)
}

func (r *privacyRuntime) applyCoreMode(settings privacy.Settings) {
	set := r.setCoreMode
	if set == nil {
		set = guard.SetCoreMode
	}
	set(settings.EffectiveModelCores())
}

func newPrivacyRuntime(ctx context.Context, stateDir string) (*privacyRuntime, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, &privacy.Error{Code: privacy.CodeCanceled}
	}
	anchor, _ := provisionPrivacyAncestor(stateDir)
	if anchor != nil {
		defer anchor.Close()
	}
	return assemblePrivacyRuntime(ctx, stateDir, anchor)
}

func assemblePrivacyRuntime(ctx context.Context, stateDir string, anchor *os.Root) (result *privacyRuntime, err error) {
	return assemblePrivacyRuntimeWithDeps(ctx, stateDir, anchor, privacyAssemblyDeps{})
}

// Instance-local assembly seams. Neither supplies or replaces anchor authority.
type privacyAssemblyDeps struct {
	repository  privacy.RepositoryOptions
	backend     pii.BackendDeps
	guard       pii.GuardDeps
	setCoreMode func(string) // test observation; nil uses guard.SetCoreMode
}

// defaultPrivacyAssemblyDeps wires both installable detectors to the Core's
// lifecycle mutation admission. One successful installation holds exactly one
// lease until its asynchronous terminal state, so idle stop cannot overtake it.
func defaultPrivacyAssemblyDeps(acquireMutation func() (func(), error)) privacyAssemblyDeps {
	return privacyAssemblyDeps{
		backend: pii.BackendDeps{AcquireInstallMutation: acquireMutation},
		guard:   pii.GuardDeps{Install: pii.InstallDeps{AcquireMutation: acquireMutation}},
	}
}

func assemblePrivacyRuntimeWithDeps(ctx context.Context, stateDir string, anchor *os.Root, deps privacyAssemblyDeps) (result *privacyRuntime, err error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, &privacy.Error{Code: privacy.CodeCanceled}
	}
	life, cancel := context.WithCancel(context.Background())
	r := &privacyRuntime{cancel: cancel, setCoreMode: deps.setCoreMode}
	defer func() {
		if err != nil {
			_ = r.Close(context.Background())
		}
	}()
	opts := deps.repository
	opts.DurableAncestor = anchor
	// The detector switch is announced exactly at the durable policy publication:
	// a normal save and the disable-before-delete save both commit through the
	// repository, so both release the old detector's queue. The closure reads the
	// runtime's backends, which are assigned below before any request can run.
	opts.OnPolicyPublished = r.publishPolicy
	r.repo, err = privacy.OpenRepository(stateDir, opts)
	if err != nil || r.repo == nil {
		return nil, privacyAssemblyError(err)
	}
	backendDeps := deps.backend
	backendDeps.CacheKey = func() ([]byte, error) { return r.repo.DeriveKey("cache") }
	backendDeps.PolicyEpoch = r.repo.DetectorEpoch
	r.backend, err = pii.NewBackend(life, stateDir, backendDeps)
	if err != nil || r.backend == nil {
		return nil, privacyAssemblyError(err)
	}
	guardDeps := deps.guard
	guardDeps.CacheKey = backendDeps.CacheKey
	guardDeps.PolicyEpoch = r.repo.DetectorEpoch
	if guardDeps.ExperimentalFP16Model == "" {
		// Explicit startup opt-in only. A relative, missing or invalid value
		// disables the trial inside the detector; it never fails Core startup.
		guardDeps.ExperimentalFP16Model = os.Getenv("SLUICE_EXPERIMENTAL_GUARD_FP16_MODEL")
	}
	r.guard, err = pii.NewGuardBackend(life, stateDir, guardDeps)
	if err != nil || r.guard == nil {
		return nil, privacyAssemblyError(err)
	}
	r.service, err = privacy.NewService(ctx, r.repo, privacy.ServiceDeps{Model: r.backend, Guard: r.guard})
	if err != nil || r.service == nil {
		return nil, privacyAssemblyError(err)
	}
	r.journal, err = journal.Open(ctx, filepath.Join(stateDir, "privacy", "masking"), journal.Options{})
	if err != nil || r.journal == nil {
		return nil, privacyAssemblyError(err)
	}
	// Publish the detector selection this process starts with, exactly as a
	// later durable save does. Nothing is queued yet, so this only fixes the
	// frozen identity and epoch every real request compares itself against.
	snapshot := r.repo.Inspect()
	initial := privacy.Settings{}
	if snapshot.Available {
		initial = snapshot.Settings
	}
	r.publishPolicy(initial, r.repo.DetectorEpoch())
	if ctx.Err() != nil {
		return nil, &privacy.Error{Code: privacy.CodeCanceled}
	}
	return r, nil
}

// publishPolicy announces one durable settings publication to both detectors.
// The snapshot and its selection epoch are already visible to Freeze, so each
// backend adopts that epoch before releasing older waiting real requests. A
// preview is never revoked: its draft policy names its own detector. The zero
// identity means no detector is selected (the model is disabled).
func (r *privacyRuntime) publishPolicy(settings privacy.Settings, epoch uint64) {
	if r == nil {
		return
	}
	selection := privacy.ModelIdentity{}
	if settings.ModelEnabled {
		switch settings.ModelID {
		case privacy.ModelAstrLinkGuard:
			if r.guard != nil {
				selection = r.guard.ArtifactIdentity()
			}
		case privacy.ModelPrivacyFilter:
			if r.backend != nil {
				selection = r.backend.ArtifactIdentity()
			}
		}
	}
	if r.backend != nil {
		r.backend.AdoptPolicy(selection, epoch)
	}
	if r.guard != nil {
		r.guard.AdoptPolicy(selection, epoch)
		r.guard.AdoptEngine(settings.ModelEngine, settings.ModelEngineThreads)
	}
	// The managed-core mode is a speed-only preference: it never changes
	// detection results, the detector epoch, caches or queued work. Apply it
	// exactly at startup and on every durable settings publication so later
	// windows use the new budget while in-flight windows keep theirs. Drafts,
	// previews and policy-freeze paths never touch it.
	r.applyCoreMode(settings)
}

func privacyAssemblyError(err error) error {
	if err != nil {
		return err
	}
	return &privacy.Error{Code: privacy.CodeInvalidAssembly}
}

// Called after data requests settle: journal drain precedes detector cancellation.
func (r *privacyRuntime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	var errs []error
	if r.journal != nil {
		errs = append(errs, r.journal.Close(ctx))
	}
	if r.cancel != nil {
		r.cancel()
	}
	if r.service != nil {
		errs = append(errs, r.service.Close(ctx))
	} else {
		// Partial assembly: the service did not take ownership of the backends.
		if r.guard != nil {
			errs = append(errs, r.guard.Close(ctx))
		}
		if r.backend != nil {
			errs = append(errs, r.backend.Close(ctx))
		}
	}
	if r.repo != nil {
		errs = append(errs, r.repo.Close())
	}
	return errors.Join(errs...)
}

// The supported host premise is an OS-provisioned user data container, not
// an environment-selected or nearest existing parent. No system ancestor is
// modified or flushed. Custom state is admitted only inside this same container.
func provisionPrivacyAncestor(stateDir string) (*os.Root, error) {
	account, err := user.Current()
	if err != nil || account.HomeDir == "" || !filepath.IsAbs(account.HomeDir) {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	return provisionPrivacyAncestorAt(account.HomeDir, stateDir)
}

// provisionPrivacyAncestorAt is the account-home seam behind
// provisionPrivacyAncestor. Tests supply a synthetic OS-provisioned home so the
// directory-name policy is observable without touching the developer account.
func provisionPrivacyAncestorAt(homeDir, stateDir string) (*os.Root, error) {
	if homeDir == "" || !filepath.IsAbs(homeDir) {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	var container string
	applicationName := platform.ApplicationDirName()
	if applicationName == "" {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	switch runtime.GOOS {
	case "darwin":
		container = filepath.Join(homeDir, "Library", "Application Support")
	case "linux":
		container = filepath.Join(homeDir, ".local", "state")
	case "windows":
		container = filepath.Join(homeDir, "AppData", "Local")
	default:
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	within, relErr := filepath.Rel(container, filepath.Clean(stateDir))
	if relErr != nil || within == "." || within == ".." || filepath.IsAbs(within) || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	if strings.Split(within, string(filepath.Separator))[0] != applicationName {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	// Resolve through a pinned OS user home, refusing links in the container chain.
	home, err := os.OpenRoot(homeDir)
	if err != nil {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	defer home.Close()
	rel, _ := filepath.Rel(homeDir, container)
	current := "."
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := home.Lstat(current)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
		}
	}
	pinned, err := openAbsolutePrivacyRoot(home, rel)
	if err != nil {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	defer pinned.Close()
	info, pinErr := pinned.Stat(".")
	named, nameErr := home.Lstat(rel)
	if pinErr != nil || nameErr != nil || !os.SameFile(info, named) || named.Mode()&os.ModeSymlink != 0 {
		return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	}
	return provisionPrivacyInContainer(pinned, stateDir)
}

// OpenRoot keeps a relative Name. Reopen its absolute name for downstream
// identity checks, but accept only the directory reached by the confined open.
func openAbsolutePrivacyRoot(parent *os.Root, rel string) (*os.Root, error) {
	unavailable := &privacy.Error{Code: privacy.CodeConfigurationUnavailable}
	if parent == nil || !filepath.IsAbs(parent.Name()) {
		return nil, unavailable
	}
	confined, err := parent.OpenRoot(rel)
	if err != nil {
		return nil, unavailable
	}
	defer confined.Close()
	before, err := confined.Stat(".")
	if err != nil {
		return nil, unavailable
	}
	named, err := os.OpenRoot(filepath.Join(parent.Name(), rel))
	if err != nil {
		return nil, unavailable
	}
	after, err := named.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = named.Close()
		return nil, unavailable
	}
	return named, nil
}

// container carries the host provisioning premise; tests supply only synthetic
// containers. Every application-owned link, even an existing one, is confirmed.
func provisionPrivacyInContainer(container *os.Root, stateDir string) (*os.Root, error) {
	return provisionPrivacyInContainerWithOptions(container, stateDir, privacy.RepositoryOptions{})
}

func provisionPrivacyInContainerWithOptions(container *os.Root, stateDir string, opts privacy.RepositoryOptions) (*os.Root, error) {
	unavailable := func() (*os.Root, error) { return nil, &privacy.Error{Code: privacy.CodeConfigurationUnavailable} }
	if container == nil || !filepath.IsAbs(stateDir) {
		return unavailable()
	}
	// A borrowed pin must still name the provisioned container. A renamed pin
	// cannot authorize a replacement directory at its former absolute path.
	pinned, pinErr := container.Stat(".")
	named, nameErr := os.Lstat(container.Name())
	if pinErr != nil || nameErr != nil || named.Mode()&os.ModeSymlink != 0 || !os.SameFile(pinned, named) {
		return unavailable()
	}
	rel, err := filepath.Rel(container.Name(), filepath.Clean(stateDir))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return unavailable()
	}
	first := strings.Split(rel, string(filepath.Separator))[0]
	info, err := container.Lstat(first)
	if errors.Is(err, os.ErrNotExist) {
		if platform.CreatePrivateDirAt(container, first) != nil {
			return unavailable()
		}
		info, err = container.Lstat(first)
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return unavailable()
	}
	app, err := openAbsolutePrivacyRoot(container, first)
	if err != nil {
		return unavailable()
	}
	valid := false
	defer func() {
		if !valid {
			_ = app.Close()
		}
	}()
	before, err := app.Stat(".")
	if err != nil || !os.SameFile(info, before) || platform.VerifyPrivateDir(app.Name()) != nil {
		return unavailable()
	}
	if privacy.ConfirmDurableAncestorLink(container, app, opts) != nil {
		return unavailable()
	}
	after, err := container.Lstat(first)
	if err != nil || !os.SameFile(before, after) || after.Mode()&os.ModeSymlink != 0 {
		return unavailable()
	}
	valid = true
	return app, nil
}
