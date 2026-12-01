package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/jsonstrict"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	coreLifecyclePath  = "/api/v3/core/lifecycle"
	coreStopIdlePath   = "/api/v3/core/stop-if-idle"
	coreActivatePath   = "/api/v3/core/activate"
	coreShutdownPath   = "/api/v3/core/shutdown"
	coreSnapshotPath   = "/api/v3/snapshot"
	coreLifecycleBytes = 64 << 10
	// coreSnapshotBytes is the independent whole-snapshot response bound for
	// the authenticated legacy adoption read. It matches the approved control
	// bound and never widens the lifecycle or manager frame bounds.
	coreSnapshotBytes = control.MaxSnapshotBytes
	coreClientTimeout = 3 * time.Second
	coreProbeTimeout  = coreClientTimeout
)

// coreProbeTotalLimit is the ordinary budget for a serving Core to publish
// verified lifecycle facts. coreStartMigrationLimit bounds an explicit start
// whose owned child is still alive with its control listener closed, as on the
// first start of a new build that migrates state and the usage database before
// it serves. Both are variables only so tests can scale time.
var (
	coreProbeTotalLimit     = 15 * time.Second
	coreStartMigrationLimit = 10 * time.Minute
)

var (
	// ErrCoreFactsUnavailable reports that no verified Core lifecycle identity
	// could be read. It never authorizes treating the Core as absent.
	ErrCoreFactsUnavailable = errors.New("supervisor core facts unavailable")
	// ErrCoreIdentityMismatch reports lifecycle facts for another process.
	ErrCoreIdentityMismatch = errors.New("supervisor core identity mismatch")
	// ErrCoreNotIdle reports the Core's typed 409 core_not_idle outcome.
	ErrCoreNotIdle = errors.New("supervisor core not idle")
	// ErrCoreRedirect reports a lifecycle control redirect, which is never
	// followed.
	ErrCoreRedirect = errors.New("supervisor core redirect rejected")
)

// CoreControlError is a typed non-success lifecycle control response.
type CoreControlError struct {
	StatusCode int
	Code       string
}

func (e *CoreControlError) Error() string {
	if e.Code != "" {
		return "supervisor core control: " + e.Code
	}
	return "supervisor core control status"
}

// CoreFacts is the protected, verified Core identity read from the lifecycle
// control endpoint. It is separate from the manager's retained Child handle.
type CoreFacts struct {
	Identity          lifecycle.Identity
	Build             lifecycle.Build
	Formats           lifecycle.FormatSet
	ControlContract   lifecycle.ControlContract
	LaunchFingerprint string
	Phase             lifecycle.Phase
	Capabilities      []string
	Gate              lifecycle.GateView
}

// CoreShutdownResult is the typed manual shutdown acknowledgement. It is never
// an automatic-update exit proof.
type CoreShutdownResult struct {
	State    string
	Inflight int64
}

// CoreClient is the bounded private Core HTTP client. Every method performs at
// most one loopback request with no proxy and no redirect following.
type CoreClient struct {
	controlAddr string
	dataAddr    string
	configPath  string
	stateDir    string
	token       []byte
	identity    lifecycle.Identity
	http        *http.Client
}

// NewCoreClient reads the private config/token and fixes the loopback control
// endpoint. A zero expected identity is allowed only for read-only lifecycle
// calls; mutating calls require one.
func NewCoreClient(configPath, stateDir string, expected lifecycle.Identity) (*CoreClient, error) {
	if configPath == "" || !isAbsolutePath(configPath) || stateDir == "" || !isAbsolutePath(stateDir) {
		return nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	configRaw, err := platform.ReadPrivateFile(configPath, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	loaded, err := config.ParseLoaded(configRaw)
	if err != nil {
		return nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	control := loaded.Server.ControlAddr
	data := loaded.Server.DataAddr
	if !loopbackAddr(control) || !loopbackAddr(data) {
		return nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	if expected.PID != 0 && expected.Validate() != nil {
		return nil, fmt.Errorf("%w", ErrCoreIdentityMismatch)
	}
	token, err := platform.ReadSecret(stateDir, platform.SecretControlToken)
	if err != nil || len(token) == 0 {
		return nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return &CoreClient{
		controlAddr: control,
		dataAddr:    data,
		configPath:  configPath,
		stateDir:    stateDir,
		token:       token,
		identity:    expected,
		http: &http.Client{
			Timeout: coreClientTimeout,
			Transport: &http.Transport{
				Proxy:             nil,
				DisableKeepAlives: true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// DataAddr is the configured loopback data listener used only for a local
// health probe. It is never treated as process identity.
func (c *CoreClient) DataAddr() string { return c.dataAddr }

func isAbsolutePath(value string) bool {
	return len(value) > 0 && value[0] == '/'
}

// ReadCoreFacts is the reusable bounded lifecycle read. It validates the
// complete frozen contract and never guesses identity.
func ReadCoreFacts(ctx context.Context, configPath, stateDir string) (CoreFacts, error) {
	client, err := NewCoreClient(configPath, stateDir, lifecycle.Identity{})
	if err != nil {
		return CoreFacts{}, err
	}
	core, err := client.Lifecycle(ctx)
	if err != nil {
		return CoreFacts{}, err
	}
	return coreFactsFrom(core)
}

// CoreSnapshotFacts is the authenticated legacy Core snapshot projection used
// only to bind process identity and captured config/listener paths. It never
// carries lifecycle, idle-stop, or force capability.
type CoreSnapshotFacts struct {
	Identity    lifecycle.Identity
	Build       lifecycle.Build
	ConfigPath  string
	ControlAddr string
	DataAddr    string
	State       string
}

// ReadCoreSnapshotFacts authenticates a registered Core that may not expose the
// independent lifecycle endpoint. It performs exactly one bounded authenticated
// snapshot read and returns identity/path evidence only. The caller must still
// decide whether that evidence authorizes a manual adoption.
func ReadCoreSnapshotFacts(ctx context.Context, configPath, stateDir string, expected lifecycle.Identity) (CoreSnapshotFacts, error) {
	if expected.Validate() != nil {
		return CoreSnapshotFacts{}, fmt.Errorf("%w", ErrCoreIdentityMismatch)
	}
	client, err := NewCoreClient(configPath, stateDir, expected)
	if err != nil {
		return CoreSnapshotFacts{}, err
	}
	resp, raw, err := client.do(ctx, http.MethodGet, coreSnapshotPath, nil, true, coreSnapshotBytes)
	if err != nil {
		return CoreSnapshotFacts{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return CoreSnapshotFacts{}, coreResponseError(resp.StatusCode, raw)
	}
	if len(raw) == 0 || !json.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return CoreSnapshotFacts{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	var head struct {
		CoreBuild control.CoreBuild `json:"core_build"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return CoreSnapshotFacts{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	snapshot, err := control.DecodeSnapshot(raw, head.CoreBuild)
	if err != nil || snapshot.Core == nil || snapshot.Core.PID <= 0 ||
		snapshot.Core.StartedAt <= 0 || uint64(snapshot.Core.PID) > uint64(^uint32(0)) ||
		!isAbsolutePath(snapshot.Settings.ConfigPath) {
		return CoreSnapshotFacts{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	identity := lifecycle.Identity{PID: uint32(snapshot.Core.PID), StartedAt: snapshot.Core.StartedAt}
	if identity.Validate() != nil {
		return CoreSnapshotFacts{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	if identity != expected {
		return CoreSnapshotFacts{}, fmt.Errorf("%w", ErrCoreIdentityMismatch)
	}
	return CoreSnapshotFacts{
		Identity:    identity,
		Build:       lifecycle.Build{Version: snapshot.CoreBuild.Version, Commit: snapshot.CoreBuild.Commit},
		ConfigPath:  snapshot.Settings.ConfigPath,
		ControlAddr: snapshot.Settings.ControlAddr,
		DataAddr:    snapshot.Settings.DataAddr,
		State:       snapshot.Core.State,
	}, nil
}

func coreFactsFrom(core lifecycle.CoreLifecycle) (CoreFacts, error) {
	if core.Protocol != lifecycle.CoreProtocolVersion || core.Identity.Validate() != nil ||
		core.Build.Validate() != nil || core.Formats.Validate() != nil ||
		core.ControlContract.Validate() != nil || core.LaunchFingerprint == "" ||
		!validPhase(core.Phase) || !hasCapability(core.Capabilities, lifecycle.CapabilityIdleStop) {
		return CoreFacts{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return CoreFacts{
		Identity:          core.Identity,
		Build:             core.Build,
		Formats:           core.Formats,
		ControlContract:   core.ControlContract,
		LaunchFingerprint: core.LaunchFingerprint,
		Phase:             core.Phase,
		Capabilities:      append([]string(nil), core.Capabilities...),
		Gate:              core.GateView,
	}, nil
}

// Lifecycle performs exactly one bounded GET and strictly decodes the frozen
// lifecycle projection.
func (c *CoreClient) Lifecycle(ctx context.Context) (lifecycle.CoreLifecycle, error) {
	resp, raw, err := c.do(ctx, http.MethodGet, coreLifecyclePath, nil, true, coreLifecycleBytes)
	if err != nil {
		return lifecycle.CoreLifecycle{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return lifecycle.CoreLifecycle{}, coreResponseError(resp.StatusCode, raw)
	}
	if len(raw) == 0 || !json.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return lifecycle.CoreLifecycle{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var core lifecycle.CoreLifecycle
	if err := decoder.Decode(&core); err != nil {
		return lifecycle.CoreLifecycle{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return lifecycle.CoreLifecycle{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	if err := validateLifecycleWire(raw); err != nil {
		return lifecycle.CoreLifecycle{}, err
	}
	if _, err := coreFactsFrom(core); err != nil {
		return lifecycle.CoreLifecycle{}, err
	}
	return core, nil
}

// validateLifecycleWire enforces the frozen lifecycle projection's required
// non-null fields and non-negative counters. encoding/json cannot distinguish
// an omitted bool/counter from an explicit zero value.
func validateLifecycleWire(raw []byte) error {
	var wire struct {
		Protocol             *int                       `json:"protocol"`
		Identity             *lifecycle.Identity        `json:"identity"`
		Build                *lifecycle.Build           `json:"build"`
		Formats              *lifecycle.FormatSet       `json:"formats"`
		ControlContract      *lifecycle.ControlContract `json:"control_contract"`
		LaunchFingerprint    *string                    `json:"launch_fingerprint"`
		Phase                *lifecycle.Phase           `json:"phase"`
		Ready                *bool                      `json:"ready"`
		ActiveRequests       *int64                     `json:"active_requests"`
		ActiveMutations      *int64                     `json:"active_mutations"`
		PendingCompletions   *int64                     `json:"pending_completions"`
		IdleMS               *int64                     `json:"idle_ms"`
		OperationID          json.RawMessage            `json:"operation_id"`
		ActivatedOperationID json.RawMessage            `json:"activated_operation_id"`
		Capabilities         *[]string                  `json:"capabilities"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	if wire.Protocol == nil || wire.Identity == nil || wire.Build == nil || wire.Formats == nil ||
		wire.ControlContract == nil || wire.LaunchFingerprint == nil || wire.Phase == nil ||
		wire.Ready == nil || wire.ActiveRequests == nil || wire.ActiveMutations == nil ||
		wire.PendingCompletions == nil || wire.IdleMS == nil || wire.Capabilities == nil ||
		wire.OperationID == nil || wire.ActivatedOperationID == nil {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	if *wire.ActiveRequests < 0 || *wire.ActiveMutations < 0 || *wire.PendingCompletions < 0 || *wire.IdleMS < 0 {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return nil
}

// StopIfIdle performs exactly one bounded POST. The Core remains authoritative
// for the idle decision; a 409 is mapped to ErrCoreNotIdle without retry.
func (c *CoreClient) StopIfIdle(ctx context.Context, request lifecycle.StopIfIdleRequest) (lifecycle.StopResult, error) {
	if c.identity.Validate() != nil {
		return lifecycle.StopResult{}, fmt.Errorf("%w", ErrCoreIdentityMismatch)
	}
	if request.MinIdleSeconds != lifecycle.MinimumIdleSeconds || request.LaunchFingerprint == "" {
		return lifecycle.StopResult{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	body, err := json.Marshal(request)
	if err != nil {
		return lifecycle.StopResult{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	resp, raw, err := c.do(ctx, http.MethodPost, coreStopIdlePath, body, true, coreLifecycleBytes)
	if err != nil {
		return lifecycle.StopResult{}, err
	}
	if resp.StatusCode != http.StatusAccepted {
		controlErr := coreResponseError(resp.StatusCode, raw)
		var typed *CoreControlError
		if errors.As(controlErr, &typed) && typed.Code == "core_not_idle" {
			return lifecycle.StopResult{}, ErrCoreNotIdle
		}
		return lifecycle.StopResult{}, controlErr
	}
	if !requiredJSONFields(raw, "state", "operation_id") {
		return lifecycle.StopResult{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	var result lifecycle.StopResult
	if err := strictDecode(raw, &result); err != nil || result.OperationID != request.OperationID ||
		result.State != lifecycle.StopStateSubmitted {
		return lifecycle.StopResult{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return result, nil
}

// Activate performs exactly one bounded POST for the startup-bound operation.
func (c *CoreClient) Activate(ctx context.Context, operation lifecycle.OperationID) error {
	if c.identity.Validate() != nil {
		return fmt.Errorf("%w", ErrCoreIdentityMismatch)
	}
	if _, err := lifecycle.ParseOperationID(operation.String()); err != nil {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	body, err := json.Marshal(struct {
		OperationID lifecycle.OperationID `json:"operation_id"`
	}{OperationID: operation})
	if err != nil {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	resp, raw, err := c.do(ctx, http.MethodPost, coreActivatePath, body, true, coreLifecycleBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusAccepted {
		return coreResponseError(resp.StatusCode, raw)
	}
	if !requiredJSONFields(raw, "state", "operation_id") {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	var result struct {
		State       string                `json:"state"`
		OperationID lifecycle.OperationID `json:"operation_id"`
	}
	if err := strictDecode(raw, &result); err != nil || result.State != "activated" || result.OperationID != operation {
		return fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return nil
}

// Shutdown performs the existing bounded manual shutdown request with typed
// ownership. It is never used by the automatic engine.
func (c *CoreClient) Shutdown(ctx context.Context, operation *lifecycle.OperationID) (CoreShutdownResult, error) {
	if c.identity.Validate() != nil {
		return CoreShutdownResult{}, fmt.Errorf("%w", ErrCoreIdentityMismatch)
	}
	var operationID lifecycle.OperationID
	if operation != nil {
		if _, err := lifecycle.ParseOperationID(operation.String()); err != nil {
			return CoreShutdownResult{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
		}
		operationID = *operation
	}
	resp, raw, err := c.doWithOperation(ctx, coreShutdownPath, operationID)
	if err != nil {
		return CoreShutdownResult{}, err
	}
	if resp.StatusCode != http.StatusAccepted {
		return CoreShutdownResult{}, coreResponseError(resp.StatusCode, raw)
	}
	if !requiredJSONFields(raw, "state", "inflight") {
		return CoreShutdownResult{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	var result struct {
		State    string `json:"state"`
		Inflight int64  `json:"inflight"`
	}
	if err := strictDecode(raw, &result); err != nil || result.State == "" || result.Inflight < 0 {
		return CoreShutdownResult{}, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return CoreShutdownResult{State: result.State, Inflight: result.Inflight}, nil
}

// do performs one bounded loopback request. maxBytes is chosen by the caller so
// the lifecycle control/maintenance read stays at 64 KiB while the legacy
// snapshot adoption read uses its own independent 512 KiB bound.
func (c *CoreClient) do(ctx context.Context, method, path string, body []byte, identity bool, maxBytes int) (*http.Response, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+c.controlAddr+path, reader)
	if err != nil {
		return nil, nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	req.Host = c.controlAddr
	req.Header.Set("Authorization", "Bearer "+string(c.token))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if identity && c.identity.Validate() == nil {
		req.Header.Set("X-ModelRouter-Core-Identity", fmt.Sprintf("%d:%d", c.identity.PID, c.identity.StartedAt))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if strings.Contains(err.Error(), "redirect") {
			return nil, nil, fmt.Errorf("%w", ErrCoreRedirect)
		}
		return nil, nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, nil, fmt.Errorf("%w", ErrCoreRedirect)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil || len(raw) > maxBytes {
		return nil, nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return resp, raw, nil
}

func (c *CoreClient) doWithOperation(ctx context.Context, path string, operation lifecycle.OperationID) (*http.Response, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+c.controlAddr+path, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	req.Host = c.controlAddr
	req.Header.Set("Authorization", "Bearer "+string(c.token))
	req.Header.Set("X-ModelRouter-Core-Identity", fmt.Sprintf("%d:%d", c.identity.PID, c.identity.StartedAt))
	if operation != "" {
		req.Header.Set("X-ModelRouter-Operation-ID", operation.String())
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, nil, fmt.Errorf("%w", ErrCoreRedirect)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, coreLifecycleBytes+1))
	if err != nil || len(raw) > coreLifecycleBytes {
		return nil, nil, fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return resp, raw, nil
}

// requiredJSONFields reports whether every named field is present and not JSON
// null. It is used before strictDecode because zero values are indistinguishable
// from omitted fields after decoding.
func requiredJSONFields(raw []byte, names ...string) bool {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return false
	}
	for _, name := range names {
		value, present := object[name]
		if !present || string(bytes.TrimSpace(value)) == "null" {
			return false
		}
	}
	return true
}

func strictDecode(raw []byte, value any) error {
	if len(raw) == 0 || !json.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return ErrCoreFactsUnavailable
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return ErrCoreFactsUnavailable
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ErrCoreFactsUnavailable
	}
	return nil
}

func coreResponseError(status int, raw []byte) error {
	code := ""
	var body struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Valid(raw) && jsonstrict.CheckNoDuplicateKeys(raw) == nil {
		_ = json.Unmarshal(raw, &body)
		if body.Error != nil && body.Error.Code != "" && len(body.Error.Code) <= 128 {
			code = body.Error.Code
		}
	}
	return &CoreControlError{StatusCode: status, Code: code}
}

// ReadCoreConfigAddrs returns the configured loopback listeners without
// contacting them. It is used only as an uncertainty fact, never as identity.
func ReadCoreConfigAddrs(configPath string) (controlAddr, dataAddr string, err error) {
	if configPath == "" {
		return "", "", ErrCoreFactsUnavailable
	}
	configRaw, err := platform.ReadPrivateFile(configPath, 1<<20)
	if err != nil {
		return "", "", fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	loaded, err := config.ParseLoaded(configRaw)
	if err != nil || !loopbackAddr(loaded.Server.ControlAddr) || !loopbackAddr(loaded.Server.DataAddr) {
		return "", "", fmt.Errorf("%w", ErrCoreFactsUnavailable)
	}
	return loaded.Server.ControlAddr, loaded.Server.DataAddr, nil
}

// ProbeCoreFacts retries until the lifecycle identity names the expected owned
// PID, the child exits, or the bounded total budget expires.
func ProbeCoreFacts(ctx context.Context, configPath, stateDir string, pid uint32) (CoreFacts, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(coreProbeTotalLimit)
	var last error
	for {
		facts, err := ReadCoreFacts(ctx, configPath, stateDir)
		if err == nil {
			if facts.Identity.PID != pid {
				return CoreFacts{}, fmt.Errorf("%w", ErrCoreIdentityMismatch)
			}
			return facts, nil
		}
		last = err
		if time.Now().After(deadline) {
			return CoreFacts{}, fmt.Errorf("%w: %v", ErrCoreFactsUnavailable, last)
		}
		select {
		case <-ctx.Done():
			return CoreFacts{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func loopbackAddr(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host != "127.0.0.1" || port == "" {
		return false
	}
	number, err := strconv.Atoi(port)
	return err == nil && number > 0 && number <= 65535 && strconv.Itoa(number) == port
}

func validPhase(phase lifecycle.Phase) bool {
	return phase == lifecycle.PhaseRunning || phase == lifecycle.PhaseDraining || phase == lifecycle.PhaseAwaitingActivation
}

func hasCapability(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
