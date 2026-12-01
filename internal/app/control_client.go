package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/jsonstrict"
	"sluice/internal/platform"
)

type controlReadError struct {
	ExitCode int
	Code     string
	CLI      control.CoreBuild
	Core     control.CoreBuild
	HasCore  bool
}

// controlHTTPError is a non-200 control response. Only the fixed status and a
// validated public error code survive; the response body is never echoed.
type controlHTTPError struct {
	Status int
	Code   string
}

func (e *controlHTTPError) Error() string { return publicControlCode(e.Code, e.Status) }

// publicControlCodes is the explicit error-code allowlist the CLI may print.
// The Core response is untrusted text: an unknown code falls back to a fixed
// status code instead of being echoed.
var publicControlCodes = map[string]bool{
	"catalog_unavailable":              true,
	"catalog_unsupported":              true,
	"client_activity_unavailable":      true,
	"client_activity_unsupported":      true,
	"core_identity_changed":            true,
	"failover_unsupported":             true,
	"health_unavailable":               true,
	"history_unavailable":              true,
	"history_unsupported":              true,
	"history_not_found":                true,
	"invalid_cursor":                   true,
	"history_cursor_expired":           true,
	"invalid_request":                  true,
	"method_not_allowed":               true,
	"not_found":                        true,
	"quota_unavailable":                true,
	"quota_unsupported":                true,
	"request_too_large":                true,
	"config_changed":                   true,
	"config_invalid":                   true,
	"config_mutation_unavailable":      true,
	"config_revision_conflict":         true,
	"config_upgrade_required":          true,
	"control_api_incompatible":         true,
	"control_legacy_core_incompatible": true,
	"control_release_incompatible":     true,
	"control_snapshot_invalid":         true,
	"credential_unavailable":           true,
	"forbidden":                        true,
	"internal_error":                   true,
	"provider_not_found":               true,
	"quota_auth_unavailable":           true,
	"quota_auth_unsupported":           true,
	"store_unavailable":                true,
	"unauthorized":                     true,
	"unsupported_media_type":           true,
	"usage_generation_expired":         true,
	"managed_allocation_unsupported":   true,
	"scope_conflict":                   true,
	"scope_capacity":                   true,
	"scope_invalid":                    true,
	"selection_conflict":               true,
	"selection_invalid":                true,
	"catalog_invalid":                  true,
	"catalog_conflict":                 true,
	"scope_not_found":                  true,
	"scope_revoked":                    true,
	"scope_expired":                    true,
	"capability_invalid":               true,
	"claim_conflict":                   true,
	"binding_not_found":                true,
	"binding_capacity":                 true,
	"binding_terminal":                 true,
	"binding_expired":                  true,
	"binding_scope_mismatch":           true,
	"permit_conflict":                  true,
	"permit_consumed":                  true,
	"permit_expired":                   true,
	"history_incompatible":             true,
	"target_unsupported":               true,
	"target_unavailable":               true,
	"endpoint_not_found":               true,
	"provider_not_in_endpoint":         true,
	"control_unavailable":              true,
	"control_selection_invalid":        true,
	"conflict":                         true,
	"control_http_error":               true,
}

// errorCodePattern validates a caller-supplied --error filter. Unlike the
// display allowlist, a filter may name a row code the CLI has never seen.
var errorCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func controlErrorCode(raw []byte, status int) string {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	code := ""
	if json.Unmarshal(raw, &body) == nil {
		code = body.Error.Code
	}
	return publicControlCode(code, status)
}

// publicControlCode keeps the response body untrusted all the way to output.
// An unknown code falls back to the fixed status code instead of being echoed.
func publicControlCode(code string, status int) string {
	if publicControlCodes[code] {
		return code
	}
	switch status {
	case 400:
		return "invalid_request"
	case 401:
		return "unauthorized"
	case 403:
		return "forbidden"
	case 404:
		return "not_found"
	case 405:
		return "method_not_allowed"
	case 409:
		return "conflict"
	case 413:
		return "request_too_large"
	case 415:
		return "unsupported_media_type"
	case 422:
		return "invalid_request"
	default:
		return "control_http_error"
	}
}

var selectionIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var configRevisionPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func selectionID(s string) bool     { return selectionIDPattern.MatchString(s) }
func selectionContractError() error { return &control.DecodeError{Code: "control_selection_invalid"} }

// strictControlObject requires exact case-sensitive known keys and non-null
// values. Additive fields are discarded before any typed decoding or display.
func strictSelectionReceipt(raw []byte) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return nil, selectionContractError()
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, selectionContractError()
	}
	for _, key := range strings.Fields("endpoint previous current changed generation selected_at finishing_sessions") {
		if value, ok := obj[key]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, selectionContractError()
		}
	}
	if _, ok := obj["pin"]; !ok {
		return nil, selectionContractError()
	}
	for _, key := range strings.Fields("config_revision warnings") {
		if value, ok := obj[key]; ok && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, selectionContractError()
		}
	}
	return obj, nil
}

func strictControlObject(raw []byte, keys string, nullable string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return nil, selectionContractError()
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, selectionContractError()
	}
	known := make(map[string]json.RawMessage)
	for _, key := range strings.Fields(keys) {
		v, ok := obj[key]
		if !ok || (bytes.Equal(bytes.TrimSpace(v), []byte("null")) && !strings.Contains(" "+nullable+" ", " "+key+" ")) {
			return nil, selectionContractError()
		}
		known[key] = v
	}
	return known, nil
}

// use and status consume the same final, exact-key contract as the TUI.
func selectionSnapshotEndpoints(raw []byte, expected control.CoreBuild) ([]string, error) {
	if jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return nil, selectionContractError()
	}
	s, err := decodeControlSnapshot(raw, expected)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(s.Endpoints))
	for _, ep := range s.Endpoints {
		ids = append(ids, ep.ID)
	}
	return ids, nil
}

func validSelectionTime(s string) bool {
	if len(s) > 35 || !strings.HasSuffix(s, "Z") {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, s)
	return err == nil
}
func validSelectionResult(r control.SelectionResult, endpoint, provider string) bool {
	// Recovery can start from no usable selection with a durable generation.
	absent := r.Previous == "" && r.Changed && (r.Generation > 1 || r.Generation == 1 && len(r.FinishingSessions) == 0)
	if r.Endpoint != endpoint || r.Current != provider || !absent && !selectionID(r.Previous) || r.Generation < 1 || !validSelectionTime(r.SelectedAt) || r.FinishingSessions == nil || r.Changed == (r.Previous == r.Current) {
		return false
	}
	if r.Pin != nil {
		if r.Pin.Provider != r.Current || !validSelectionTime(r.Pin.PinnedAt) || r.Pin.ExpiresAt != nil && !validSelectionTime(*r.Pin.ExpiresAt) {
			return false
		}
	}
	if r.ConfigRevision != "" && !configRevisionPattern.MatchString(r.ConfigRevision) {
		return false
	}
	for _, warning := range r.Warnings {
		if warning == "" || len(warning) > 1024 || !utf8.ValidString(warning) {
			return false
		}
		for _, runeValue := range warning {
			if unicode.IsControl(runeValue) {
				return false
			}
		}
	}
	for id, count := range r.FinishingSessions {
		if !selectionID(id) || count < 0 || id == r.Current {
			return false
		}
	}
	return true
}

// validSelectionError accepts only a known code/status pair and one bounded,
// control-free message. A pin or unpin failure never carries receipt metadata.
func validSelectionError(e *control.SelectionError) bool {
	want := map[string]int{"endpoint_not_found": 404, "provider_not_in_endpoint": 400, "credential_unavailable": 422, "store_unavailable": 503, "invalid_request": 400, "request_too_large": 413, "unsupported_media_type": 415, "unauthorized": 401, "forbidden": 403, "method_not_allowed": 405, "control_unavailable": 500}
	if want[e.Code] != e.Status || e.Message == "" || len(e.Message) > 8192 || !utf8.ValidString(e.Message) {
		return false
	}
	for _, r := range e.Message {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func parseSelectionError(raw []byte, status int) (*control.SelectionError, error) {
	fail := selectionContractError
	if !control.ValidJSONUnicodeEscapes(raw) {
		return nil, fail()
	}
	top, err := strictControlObject(raw, "error", "")
	if err != nil {
		return nil, fail()
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(top["error"], &inner) != nil || inner == nil {
		return nil, fail()
	}
	for _, key := range []string{"code", "message"} {
		value, ok := inner[key]
		if !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, fail()
		}
	}
	var e control.SelectionError
	if json.Unmarshal(inner["code"], &e.Code) != nil || json.Unmarshal(inner["message"], &e.Message) != nil {
		return nil, fail()
	}
	e.Status = status
	for _, key := range []string{"current", "generation", "selected_at", "changed", "previous", "finishing_sessions"} {
		if _, ok := inner[key]; ok {
			return nil, fail()
		}
	}
	if !validSelectionError(&e) {
		return nil, fail()
	}
	return &e, nil
}

// postSelection has no retry path, follows no redirects, and never opens state
// or resolves upstream credentials. Even a lost response may have committed.
func postSelection(ctx context.Context, addr, token, endpoint, provider string) (control.SelectionResult, error) {
	fail := func() (control.SelectionResult, error) { return control.SelectionResult{}, selectionContractError() }
	if !canonicalDataAddr(addr) || token == "" || !selectionID(endpoint) || !selectionID(provider) {
		return fail()
	}
	body, _ := json.Marshal(map[string]string{"provider": provider})
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/api/v3/endpoints/"+endpoint+"/selection", bytes.NewReader(body))
	if err != nil {
		return fail()
	}
	req.Host = addr
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return control.SelectionResult{}, &controlReadError{ExitCode: 3, Code: "control_unavailable"}
	}
	defer resp.Body.Close()
	media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		return fail()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, control.MaxSnapshotBytes+1))
	if err != nil || len(raw) > control.MaxSnapshotBytes {
		return fail()
	}
	if resp.StatusCode != 200 {
		e, err := parseSelectionError(raw, resp.StatusCode)
		if err != nil {
			return fail()
		}
		return control.SelectionResult{}, e
	}
	obj, err := strictSelectionReceipt(raw)
	if err != nil {
		return fail()
	}
	var counts map[string]json.RawMessage
	if json.Unmarshal(obj["finishing_sessions"], &counts) != nil || counts == nil {
		return fail()
	}
	for _, value := range counts {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fail()
		}
	}
	var result control.SelectionResult
	known, err := json.Marshal(obj)
	if err != nil || json.Unmarshal(known, &result) != nil || !validSelectionResult(result, endpoint, provider) {
		return fail()
	}
	return result, nil
}

func (e *controlReadError) Error() string { return e.Code }

type controlAuth struct {
	Addr  string
	Token []byte
}

// controlAuth resolves only the configured loopback destination and the
// Router-owned control token. It opens no database and no upstream connection.
func (e cliEnv) controlAuth() (controlAuth, error) {
	path, state, err := e.paths()
	if err != nil {
		return controlAuth{}, &controlReadError{ExitCode: ExitInput, Code: "config_paths_failed"}
	}
	addr, err := loadSelectionControlAddr(path)
	if err != nil {
		var ce *config.Error
		if errors.As(err, &ce) {
			return controlAuth{}, &controlReadError{ExitCode: ExitInput, Code: ce.Code}
		}
		return controlAuth{}, &controlReadError{ExitCode: ExitInput, Code: "config_read_failed"}
	}
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		return controlAuth{}, &controlReadError{ExitCode: ExitUnavailable, Code: "control_unavailable"}
	}
	return controlAuth{Addr: addr, Token: token}, nil
}

func (e cliEnv) callControl(ctx context.Context, auth controlAuth, in controlRequest) ([]byte, error) {
	call := e.deps.controlCall
	if call == nil {
		call = requestControl
	}
	return call(ctx, auth.Addr, string(auth.Token), in)
}

// decodeControlSnapshot attaches the observed Core build to a release mismatch
// so the CLI can name both sides without putting versions into the contract.
func decodeControlSnapshot(raw []byte, expected control.CoreBuild) (control.Snapshot, error) {
	snapshot, err := control.DecodeSnapshot(raw, expected)
	if err == nil {
		return snapshot, nil
	}
	failure := &controlReadError{ExitCode: ExitUnavailable, Code: "control_snapshot_invalid"}
	var de *control.DecodeError
	if errors.As(err, &de) {
		failure.Code = de.Code
	}
	if failure.Code == "control_release_incompatible" {
		failure.CLI = expected
		failure.Core, failure.HasCore = observedCoreBuild(raw)
	}
	return control.Snapshot{}, failure
}

func observedCoreBuild(raw []byte) (control.CoreBuild, bool) {
	var probe struct {
		CoreBuild struct {
			Version string `json:"version"`
			Commit  string `json:"commit"`
		} `json:"core_build"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return control.CoreBuild{}, false
	}
	if probe.CoreBuild.Version == "" || probe.CoreBuild.Commit == "" {
		return control.CoreBuild{}, false
	}
	return control.CoreBuild{Version: probe.CoreBuild.Version, Commit: probe.CoreBuild.Commit}, true
}

func displayBuild(build control.CoreBuild, known bool) string {
	if !known {
		return "version=未知 commit=未知"
	}
	return "version=" + boundedBuildText(build.Version) + " commit=" + boundedBuildText(build.Commit)
}

func boundedBuildText(value string) string {
	value = sanitizeDisplay(value)
	if value == "" {
		return "未知"
	}
	if len(value) > 128 {
		value = value[:128]
		for len(value) > 0 && !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
	}
	return value
}

func controlErrorMessage(err error) string {
	var ce *controlReadError
	if !errors.As(err, &ce) {
		var he *controlHTTPError
		if errors.As(err, &he) {
			return publicControlCode(he.Code, he.Status)
		}
		var de *control.DecodeError
		if errors.As(err, &de) {
			return de.Code
		}
		return "control_unavailable"
	}
	if ce.Code == "control_release_incompatible" {
		return ce.Code + ": CLI " + displayBuild(ce.CLI, true) + "; Core " + displayBuild(ce.Core, ce.HasCore) + "; use CLI and Core from the same release"
	}
	message := ce.Code
	if strings.HasSuffix(ce.Code, "_incompatible") {
		message += "; use CLI and Core from the same release"
	}
	return message
}

func controlErrorExit(err error) int {
	var ce *controlReadError
	if errors.As(err, &ce) {
		return ce.ExitCode
	}
	var he *controlHTTPError
	if errors.As(err, &he) {
		switch he.Status {
		case 400, 404, 413, 415, 422:
			return ExitInput
		}
		return ExitUnavailable
	}
	return ExitUnavailable
}

func (e cliEnv) readControlSnapshot() (control.Snapshot, error) {
	auth, err := e.controlAuth()
	if err != nil {
		return control.Snapshot{}, err
	}
	defer clear(auth.Token)
	return e.readSnapshotWithAuth(auth)
}

func (e cliEnv) readSnapshotWithAuth(auth controlAuth) (control.Snapshot, error) {
	fetch := e.deps.controlFetch
	if fetch == nil {
		fetch = fetchSnapshot
	}
	raw, err := fetch(e.ctx, auth.Addr, string(auth.Token))
	if err != nil {
		var de *control.DecodeError
		if errors.As(err, &de) {
			return control.Snapshot{}, &controlReadError{ExitCode: ExitUnavailable, Code: de.Code}
		}
		var ce *controlReadError
		if errors.As(err, &ce) {
			return control.Snapshot{}, ce
		}
		var he *controlHTTPError
		if errors.As(err, &he) {
			// Legacy status reported every snapshot HTTP failure as transport
			// unavailable. Keep that output and exit code.
			return control.Snapshot{}, &controlReadError{ExitCode: ExitUnavailable, Code: "control_unavailable"}
		}
		return control.Snapshot{}, &controlReadError{ExitCode: ExitUnavailable, Code: "control_unavailable"}
	}
	return decodeControlSnapshot(raw, e.currentBuild())
}

func (e cliEnv) failControlRead(err error) int {
	var ce *controlReadError
	var he *controlHTTPError
	if !errors.As(err, &ce) && !errors.As(err, &he) {
		var de *control.DecodeError
		if errors.As(err, &de) {
			return e.fail(ExitUnavailable, controlErrorMessage(err))
		}
		return e.fail(ExitUnavailable, "control_unavailable")
	}
	return e.fail(controlErrorExit(err), controlErrorMessage(err))
}
