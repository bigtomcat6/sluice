package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/platform"
	"sluice/internal/session"
)

// loadSelectionControlAddr projects only the explicit destination from a bounded
// TOML source. Unactivated routing edits are not authority over the running Core.
// This is not a Loaded graph, a fallback, or a config-check/serve parser.
func loadSelectionControlAddr(path string) (string, error) {
	raw, err := readBoundedFile(path, maxConfigReadBytes)
	if err != nil {
		return "", err
	}
	var tree map[string]any
	if !utf8.Valid(raw) || toml.Unmarshal(raw, &tree) != nil {
		return "", &config.Error{Code: config.CodeInvalidSyntax}
	}
	version, ok := tree["schema_version"].(int64)
	if !ok || version != 4 {
		return "", &config.Error{Code: config.CodeInvalidSchema}
	}
	server, ok := tree["server"].(map[string]any)
	if !ok {
		return "", &config.Error{Code: config.CodeInvalidSchema}
	}
	addr, ok := server["control_addr"].(string)
	host, portText, err := net.SplitHostPort(addr)
	port, portErr := strconv.Atoi(portText)
	if !ok || err != nil || portErr != nil || host != "127.0.0.1" || port < 1024 || port > 65535 || addr != net.JoinHostPort(host, strconv.Itoa(port)) {
		return "", &config.Error{Code: config.CodeInvalidSchema}
	}
	return addr, nil
}

type selectionPinnerFuncs struct {
	pin   func(context.Context, string, string, string) (control.SelectionResult, error)
	unpin func(context.Context, string) (control.SelectionResult, error)
}

func (p selectionPinnerFuncs) Pin(ctx context.Context, endpoint, provider, revision string) (control.SelectionResult, error) {
	return p.pin(ctx, endpoint, provider, revision)
}

func (p selectionPinnerFuncs) Unpin(ctx context.Context, endpoint string) (control.SelectionResult, error) {
	return p.unpin(ctx, endpoint)
}

func switchForControl(router *session.Router) control.SelectionPinner {
	return selectionPinnerFuncs{
		pin: func(ctx context.Context, endpoint, provider, revision string) (control.SelectionResult, error) {
			if router == nil {
				return control.SelectionResult{}, &control.SelectionError{Status: 503, Code: "store_unavailable", Message: "selection persistence is unavailable"}
			}
			result, err := router.Pin(ctx, endpoint, provider, revision)
			if err != nil {
				return control.SelectionResult{}, selectionErrorForControl(router, err, provider)
			}
			return selectionResultForControl(result, endpoint)
		},
		unpin: func(ctx context.Context, endpoint string) (control.SelectionResult, error) {
			if router == nil {
				return control.SelectionResult{}, &control.SelectionError{Status: 503, Code: "store_unavailable", Message: "selection persistence is unavailable"}
			}
			result, err := router.Unpin(ctx, endpoint)
			if err != nil {
				return control.SelectionResult{}, selectionErrorForControl(router, err, "")
			}
			return selectionResultForControl(result, endpoint)
		},
	}
}

func selectionErrorForControl(router *session.Router, err error, provider string) *control.SelectionError {
	e := &control.SelectionError{Status: 503, Code: "store_unavailable", Message: "selection persistence is unavailable"}
	if se, ok := err.(*session.Error); ok && se != nil {
		switch se.Code {
		case "endpoint_not_found":
			e = &control.SelectionError{Status: 404, Code: se.Code, Message: "endpoint is not configured"}
		case "provider_not_in_endpoint":
			e = &control.SelectionError{Status: 400, Code: se.Code, Message: "provider is not an endpoint upstream"}
		case session.CodeConfigConflict:
			e = &control.SelectionError{Status: 409, Code: se.Code, Message: "configuration revision has changed"}
		case session.CodePinUnsupported:
			e = &control.SelectionError{Status: 400, Code: "invalid_request", Message: "instance routes do not support pins; adjust the member order"}
		case session.CodeCredentialUnavailable:
			e = &control.SelectionError{Status: 422, Code: se.Code, Message: "credential is unavailable"}
			if ref, ok := router.CredentialReference(provider); ok {
				e.Message = credentialFailureMessage(provider, ref, se.Detail)
			}
		}
	}
	return e
}

func selectionResultForControl(result session.SwitchResult, endpoint string) (control.SelectionResult, error) {
	warnings, _ := selectionWarnings(result.Warnings)
	receipt := control.SelectionResult{Endpoint: result.Endpoint, Previous: result.Previous, Current: result.Current, Changed: result.Changed, Generation: result.Generation, SelectedAt: result.SelectedAt.UTC().Format(time.RFC3339Nano), FinishingSessions: result.FinishingSessions}
	if result.Pin != nil {
		pin := &control.SelectionPin{Provider: result.Pin.Provider, PinnedAt: result.Pin.PinnedAt.UTC().Format(time.RFC3339Nano)}
		if result.Pin.ExpiresAt != nil {
			expires := result.Pin.ExpiresAt.UTC().Format(time.RFC3339Nano)
			pin.ExpiresAt = &expires
		}
		receipt.Pin = pin
	}
	if len(warnings) != 0 {
		receipt.Warnings = warnings
	}
	return receipt, nil
}

func selectionWarnings(in []string) ([]string, bool) {
	out := make([]string, 0, len(in))
	valid := true
	for _, warning := range in {
		if warning == "" || len(warning) > 1024 || !utf8.ValidString(warning) {
			valid = false
			continue
		}
		unsafe := false
		for _, runeValue := range warning {
			if unicode.IsControl(runeValue) {
				unsafe = true
				break
			}
		}
		if unsafe {
			valid = false
			continue
		}
		duplicate := false
		for _, existing := range out {
			if existing == warning {
				duplicate = true
				break
			}
		}
		if !duplicate {
			out = append(out, warning)
		}
	}
	return out, valid
}

func printSelectionWarnings(w io.Writer, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "sluice: selection warning: %s\n", warning)
	}
}

// Parse interspersed options rather than silently ignoring flags after provider.
func (e cliEnv) runUse(args []string) int {
	var provider, endpoint string
	asJSON := false
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--json":
			asJSON = true
		case arg == "--endpoint":
			if endpoint != "" || i+1 == len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return e.fail(2, "usage: sluice use <account> [--endpoint ID] [--json]")
			}
			i++
			endpoint = args[i]
		case strings.HasPrefix(arg, "--endpoint="):
			if endpoint != "" {
				return e.fail(2, "only one endpoint may be specified")
			}
			endpoint = strings.TrimPrefix(arg, "--endpoint=")
			if endpoint == "" {
				return e.fail(2, "endpoint is required")
			}
		case strings.HasPrefix(arg, "-") || provider != "":
			return e.fail(2, "usage: sluice use <account> [--endpoint ID] [--json]")
		default:
			provider = arg
		}
	}
	if !selectionID(provider) || (endpoint != "" && !selectionID(endpoint)) {
		return e.fail(2, "a valid account and endpoint ID are required")
	}
	path, state, err := e.paths()
	if err != nil {
		return e.fail(2, "could not resolve the config path")
	}
	addr, err := loadSelectionControlAddr(path)
	if err != nil {
		return e.failConfig(err)
	}
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		return e.fail(3, "control token is unavailable; first run `sluice serve`")
	}
	defer clear(token)
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	raw, err := e.deps.controlFetch(ctx, addr, string(token))
	if err != nil {
		return e.fail(3, "control is unavailable; first run `sluice serve`")
	}
	ids, err := selectionSnapshotEndpoints(raw, e.currentBuild())
	if err != nil {
		var ce *controlReadError
		if errors.As(err, &ce) {
			return e.fail(controlErrorExit(ce), controlErrorMessage(ce))
		}
		return e.fail(3, "control snapshot is invalid or incompatible; use CLI and Core from the same release")
	}
	if endpoint == "" {
		if len(ids) != 1 {
			return e.fail(2, "multiple running endpoints; specify --endpoint")
		}
		endpoint = ids[0]
	}
	result, err := e.deps.controlPost(ctx, addr, string(token), endpoint, provider)
	if err != nil {
		if se, ok := err.(*control.SelectionError); ok && se != nil && validSelectionError(se) {
			exit := 3
			if se.Status == 400 || se.Status == 404 || se.Status == 422 {
				exit = 2
			}
			return e.fail(exit, se.Message)
		}
		return e.fail(3, "selection outcome is unknown; check `sluice status` before trying again; if offline, first run `sluice serve`")
	}
	if !validSelectionResult(result, endpoint, provider) {
		return e.fail(3, "control selection response is invalid; check `sluice status` before trying again")
	}
	printSelectionWarnings(e.stderr, result.Warnings)
	if asJSON {
		_ = json.NewEncoder(e.stdout).Encode(result)
		return 0
	}
	if result.Changed {
		fmt.Fprintf(e.stdout, "%s: %s → %s（代次 %d）\n", result.Endpoint, result.Previous, result.Current, result.Generation)
	} else {
		fmt.Fprintf(e.stdout, "%s: 已经是 %s（代次 %d，未改变）\n", result.Endpoint, result.Current, result.Generation)
	}
	keys := make([]string, 0, len(result.FinishingSessions))
	for provider := range result.FinishingSessions {
		keys = append(keys, provider)
	}
	sort.Strings(keys)
	for _, provider := range keys {
		fmt.Fprintf(e.stdout, "%s: %d 个会话正在跑完当前这一轮\n", provider, result.FinishingSessions[provider])
	}
	return 0
}
