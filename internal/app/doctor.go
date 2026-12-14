package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/imagecapability"
	"sluice/internal/mistralkey"
	"sluice/internal/outbound"
	"sluice/internal/platform"
	"sluice/internal/quota"
	"sluice/internal/upstream"
)

// Fixed doctor probe bounds. The probe is explicitly opt-in; nothing here runs
// during a normal test or a default `sluice doctor`.
const (
	doctorProbeTimeout   = 30 * time.Second
	doctorProbeBodyLimit = 64 << 10
)

// liveProbeSession satisfies a configured {session} placeholder without
// touching real identity. The derived session header is dropped before egress.
const liveProbeSession = "0000000000000000000000000000000000000000000000000000000000000000"

// doctorReport is the stable, content-free diagnostics projection.
type doctorReport struct {
	Version        string               `json:"version"`
	ConfigPath     string               `json:"config_path"`
	StateDir       string               `json:"state_dir"`
	ConfigState    string               `json:"config_state"`
	ConfigRevision string               `json:"config_revision,omitempty"`
	StateState     string               `json:"state_state"`
	DataAddr       string               `json:"data_addr,omitempty"`
	ControlAddr    string               `json:"control_addr,omitempty"`
	DataAddrOK     bool                 `json:"data_addr_ok"`
	ControlAddrOK  bool                 `json:"control_addr_ok"`
	Live           bool                 `json:"live"`
	Targets        []doctorTargetReport `json:"targets"`
}

// doctorTargetReport is one target's local credential observation and, only
// with --live, its single probe outcome. It never carries a key or a raw error.
type doctorTargetReport struct {
	TargetID         string `json:"target_id"`
	ModelID          string `json:"model_id"`
	CredentialSource string `json:"credential_source"`
	CredentialState  string `json:"credential_state"`
	CredentialError  string `json:"credential_error,omitempty"`
	LiveState        string `json:"live_state,omitempty"`
	LiveError        string `json:"live_error,omitempty"`
}

const doctorUsage = "usage: sluice doctor [--live [--provider ID]] [--json]\n--provider is a compatibility account filter; ID is an account ID"

func (e cliEnv) runDoctor(args []string) int {
	providerCount := 0
	for _, arg := range args {
		if arg == "--provider" || arg == "-provider" || strings.HasPrefix(arg, "--provider=") || strings.HasPrefix(arg, "-provider=") {
			providerCount++
		}
	}
	if providerCount > 1 {
		return e.fail(ExitInput, "doctor accepts only one --provider")
	}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	live := fs.Bool("live", false, "explicitly send one small probe to each requested account")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	provider := fs.String("provider", "", "compatibility account filter; requires --live and an account ID")
	if err := fs.Parse(args); err != nil {
		return e.fail(ExitInput, doctorUsage)
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, doctorUsage)
		return ExitInput
	}
	providerFlag := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "provider" {
			providerFlag = true
		}
	})
	if providerFlag && (!*live || !selectionID(*provider)) {
		return e.fail(ExitInput, "doctor --provider requires --live and a valid account ID")
	}
	configPath, stateDir, err := e.paths()
	if err != nil {
		return e.fail(ExitInput, "could not resolve the config path")
	}
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		return e.failConfig(err)
	}
	// Load the key-free, account-backed View exactly once for both the
	// --provider filter and the diagnostics projection. A legitimately missing
	// or empty accounts document is a valid zero-account view; a malformed,
	// insecure or unknown-template accounts document propagates a safe failure
	// (nonzero, no targets, no probe, no secret) instead of being conflated with
	// the empty case.
	view, viewErr := e.doctorView(cfg, stateDir)
	if viewErr != nil {
		return e.fail(ExitUnavailable, "the provider accounts are invalid")
	}
	if providerFlag {
		found := false
		for _, p := range view.Graph().Providers() {
			found = found || p.ID == *provider
		}
		if !found {
			return e.fail(ExitInput, "doctor --provider is not a configured account")
		}
	}
	if *live {
		fmt.Fprintln(e.stderr, "sluice doctor --live will send one small request to each requested account and may incur provider cost")
		// A standalone doctor has no running Core. Give this command its own
		// ordinary quota service so Mistral key-kind whoami uses the same
		// direct client, timeout and proxy rule as the Core's readers.
		quotaService := quota.New()
		restoreMistralLookup := mistralkey.SetLookup(quotaService.MistralKeyKind)
		defer func() { mistralkey.SetLookup(restoreMistralLookup) }()
	}
	report := e.diagnoseRouting(cfg, configPath, stateDir, view, *live, *provider)
	if *asJSON {
		blob, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return e.fail(ExitUnavailable, "the doctor report could not be encoded")
		}
		fmt.Fprintln(e.stdout, string(blob))
	} else {
		printDoctorReport(e.stdout, report)
	}
	if *live && liveFailure(report) {
		return ExitLiveFailed
	}
	return ExitSuccess
}

// doctorView reads the same strict schema-4 router document as serve, without
// resolving credentials or opening a database/socket. Invalid or missing router
// documents are errors, not an empty configuration or a fallback legacy store.
func (e cliEnv) doctorView(cfg config.Loaded, stateDir string) (*configured.View, error) {
	return e.doctorViewWithStore(cfg, stateDir, nil)
}

// doctorViewWithStore lets an offline caller supply the same verified image
// overlay the live Core uses. A nil store leaves upstream image answers
// unknown and keeps ordinary config/doctor checks evidence-free.
func (e cliEnv) doctorViewWithStore(cfg config.Loaded, stateDir string, store *imagecapability.Store) (*configured.View, error) {
	if cfg.SchemaVersion != 4 || cfg.Graph == nil {
		return nil, errors.New("doctor requires schema 4")
	}
	loadCatalog := e.deps.loadCatalog
	if loadCatalog == nil {
		loadCatalog = catalog.Load
	}
	templates, err := loadCatalog()
	if err != nil {
		return nil, err
	}
	if store == nil {
		return routerViewWithStore(cfg, stateDir, templates, nil)
	}
	return routerViewWithStore(cfg, stateDir, templates, store)
}

// Offline diagnostics alone may resolve credential sources. Neither mode opens
// the database, switches selection, writes bindings or records a probe result.
// The already-loaded view is reused so the accounts document is read once.
func (e cliEnv) diagnoseRouting(cfg config.Loaded, configPath, stateDir string, view *configured.View, live bool, filter string) doctorReport {
	report := doctorReport{Version: Version, ConfigPath: configPath, StateDir: stateDir, ConfigState: "ok", ConfigRevision: view.Graph().PublicRevision(), StateState: diagnoseState(stateDir), DataAddr: cfg.Server.DataAddr, ControlAddr: cfg.Server.ControlAddr, DataAddrOK: canonicalDataAddr(cfg.Server.DataAddr), ControlAddrOK: canonicalDataAddr(cfg.Server.ControlAddr), Live: live, Targets: []doctorTargetReport{}}
	for _, p := range view.Graph().Providers() {
		if filter != "" && p.ID != filter {
			continue
		}
		ids := make([]string, 0, len(p.Models))
		for id := range p.Models {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		model := ids[0]
		spec := p.Models[model]
		entry := doctorTargetReport{TargetID: p.ID, ModelID: model, CredentialSource: p.Credential.Kind, CredentialState: "unavailable"}
		key, err := credentials.Resolve(e.ctx, p.Credential)
		if err == nil {
			entry.CredentialState = "locally_available"
		} else {
			entry.CredentialError = credentialFailureMessage(p.ID, p.Credential, credentials.SafeReason(err))
		}
		if live {
			entry.LiveState = "failed"
			if err != nil {
				entry.LiveError = entry.CredentialError
			} else {
				route := configured.Route{ProviderID: p.ID, TemplateID: p.TemplateID, UpstreamModel: spec.WireModel, API: p.API, BaseURL: p.BaseURL, ReasoningField: p.ReasoningField, Credential: p.Credential, Headers: p.Headers, ProviderBody: p.Body, ModelBody: spec.Body, Limit: spec.Limit}
				if probeErr := probeRoute(e.ctx, e.deps, route, key); probeErr != nil {
					entry.LiveError = probeErr.Error()
				} else {
					entry.LiveState = "ok"
				}
			}
		}
		report.Targets = append(report.Targets, entry)
	}
	return report
}

// One application attempt, same assembly/preparation as dispatch, fixed bounds.
func probeRoute(ctx context.Context, deps cliDeps, route configured.Route, key string) error {
	assembled, err := upstream.AssembleBody(route, liveProbeBody("router"))
	if err != nil {
		return errors.New("invalid_probe_request")
	}
	// Config overlays keep their normal priority; refuse an unsafe effective
	// budget rather than rewriting it. PrepareRequest consumes this frozen body.
	var body map[string]json.RawMessage
	if json.Unmarshal(assembled, &body) != nil {
		return errors.New("invalid_probe_request")
	}
	maxTokens, hasMaxTokens := body["max_tokens"]
	maxCompletion, hasMaxCompletion := body["max_completion_tokens"]
	if hasMaxTokens == hasMaxCompletion ||
		(hasMaxTokens && string(bytes.TrimSpace(maxTokens)) != "1") ||
		(hasMaxCompletion && string(bytes.TrimSpace(maxCompletion)) != "1") {
		return errors.New("unsafe_probe_budget: configuration must leave exactly one output cap (max_tokens or max_completion_tokens) as JSON integer 1")
	}
	if upstream.IsMistralChat(route) {
		// Resolve the key kind before preparation. A failed or timed-out lookup
		// leaves the probe body exactly as assembled.
		mistralkey.Ensure(ctx, key)
	}
	prepared, err := upstream.PrepareRequest(route, assembled, key, liveProbeSession)
	if err != nil {
		return errors.New("invalid_probe_request")
	}
	// The probe is an inference egress edge too: rebuild the same trusted header
	// allowlist rather than trusting any header preparation happened to retain.
	header, err := upstream.TrustedInferenceHeaders(route, key, prepared.ExpectedStream, liveProbeSession)
	if err != nil {
		return errors.New("invalid_probe_request")
	}
	prepared.Header = header
	ctx, cancel := context.WithTimeout(ctx, doctorProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, prepared.URL, bytes.NewReader(prepared.Body))
	if err != nil {
		return errors.New("invalid_probe_request")
	}
	req.Header = prepared.Header
	req.GetBody = nil
	transport := deps.probeTransport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client := &http.Client{Transport: outbound.Transport(transport), Timeout: doctorProbeTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("probe_unreachable")
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, doctorProbeBodyLimit))
	if err != nil {
		return errors.New("probe_read_failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("probe_http_error")
	}
	return nil
}

// diagnoseState reports the read-only state of the private directory without
// creating, repairing or writing anything.
func diagnoseState(stateDir string) string {
	if _, err := os.Lstat(stateDir); err != nil {
		return "missing"
	}
	for _, name := range []string{platform.SecretDataToken, platform.SecretControlToken, platform.SecretSessionHMACKey} {
		if _, err := platform.ReadSecret(stateDir, name); err != nil {
			return "incomplete"
		}
	}
	return "ok"
}

// liveProbeBody is the fixed, non-sensitive probe payload. It contains no user
// data and cannot be configured.
func liveProbeBody(model string) json.RawMessage {
	payload := struct {
		Model     string           `json:"model"`
		Messages  []map[string]any `json:"messages"`
		MaxTokens int              `json:"max_tokens"`
		Stream    bool             `json:"stream"`
	}{
		Model:     model,
		Messages:  []map[string]any{{"role": "user", "content": "Reply with OK."}},
		MaxTokens: 1,
		Stream:    false,
	}
	blob, _ := json.Marshal(payload)
	return blob
}

func liveFailure(report doctorReport) bool {
	for _, target := range report.Targets {
		if target.LiveState != "ok" {
			return true
		}
	}
	return false
}

func printDoctorReport(w io.Writer, report doctorReport) {
	fmt.Fprintf(w, "version: %s\n", report.Version)
	fmt.Fprintf(w, "config_path: %s\n", report.ConfigPath)
	fmt.Fprintf(w, "config_state: %s\n", report.ConfigState)
	fmt.Fprintf(w, "config_revision: %s\n", report.ConfigRevision)
	fmt.Fprintf(w, "state_dir: %s\n", report.StateDir)
	fmt.Fprintf(w, "state_state: %s\n", report.StateState)
	fmt.Fprintf(w, "data_addr: %s (ok=%t)\n", report.DataAddr, report.DataAddrOK)
	fmt.Fprintf(w, "control_addr: %s (ok=%t)\n", report.ControlAddr, report.ControlAddrOK)
	for _, target := range report.Targets {
		fmt.Fprintf(w, "provider %s: credential_source=%s credential=%s", target.TargetID, target.CredentialSource, target.CredentialState)
		if target.CredentialError != "" {
			fmt.Fprintf(w, " (%s)", target.CredentialError)
		}
		if report.Live {
			fmt.Fprintf(w, " live=%s", target.LiveState)
			if target.LiveError != "" {
				fmt.Fprintf(w, " (%s)", target.LiveError)
			}
		}
		fmt.Fprintln(w)
	}
}
