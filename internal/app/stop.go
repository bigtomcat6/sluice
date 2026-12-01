package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"sluice/internal/control"
	"sluice/internal/platform"
)

// stopWaitTimeoutDefault bounds how long stop waits after the Core acknowledges
// shutdown. It is the product behavior shown in the CLI usage.
const stopWaitTimeoutDefault = 40 * time.Second

// stopWaitTimeoutKey carries a shorter wait for one CLI invocation so tests can
// observe the timeout path without a package-level switch. Production contexts
// never carry it, so every real invocation uses stopWaitTimeoutDefault.
type stopWaitTimeoutKey struct{}

func stopWaitTimeout(ctx context.Context) time.Duration {
	if wait, ok := ctx.Value(stopWaitTimeoutKey{}).(time.Duration); ok && wait > 0 {
		return wait
	}
	return stopWaitTimeoutDefault
}

var (
	errShutdownRequest        = errors.New("shutdown request unavailable")
	errShutdownFailed         = errors.New("shutdown request failed")
	errShutdownUnacknowledged = errors.New("shutdown was not acknowledged")
	errStopRootConflict       = errors.New("both application roots exist")
)

// postCoreShutdown asks the Core on this machine to drain normally. The
// control address is local-only, so this client never carries a router
// identity outward; it follows no redirects and never retries, because a lost
// response may already have committed the shutdown.
func postCoreShutdown(ctx context.Context, addr, token string, pid int, startedAt int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/api/v3/core/shutdown", nil)
	if err != nil {
		return errShutdownRequest
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-ModelRouter-Core-Identity", fmt.Sprintf("%d:%d", pid, startedAt))
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errShutdownFailed
	}
	var ack control.ShutdownResult
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&ack)
	resp.Body.Close()
	if decodeErr != nil || resp.StatusCode != http.StatusAccepted || ack.State != "draining" {
		return errShutdownUnacknowledged
	}
	return nil
}

func (e cliEnv) runStop(args []string) int {
	if len(args) != 0 {
		return e.fail(ExitInput, "usage: sluice stop")
	}
	test := os.Getenv("ROUTER_TEST_INSTANCE") == "1"
	var identity platform.Instance
	var instanceRoot string
	var locked func() (bool, error)
	if test {
		defaults, err := e.deps.defaultPaths()
		if err != nil {
			return e.fail(ExitInput, "test paths unavailable")
		}
		paths, err := platform.ResolveTestPaths(e.configFlag, e.stateFlag, defaults)
		if err != nil {
			return e.fail(ExitInput, "ROUTER_TEST_INSTANCE requires explicit config/state outside default directories")
		}
		e.configFlag, e.stateFlag = paths.ConfigPath, paths.StateDir
		cfg, err := loadRoutingConfig(e.configFlag)
		if err != nil {
			return e.failConfig(err)
		}
		identity = platform.Instance{ControlAddr: cfg.Server.ControlAddr, StateDir: e.stateFlag, Test: true}
		locked = func() (bool, error) {
			release, err := platform.AcquireLock(e.stateFlag)
			if err == nil {
				release()
				return false, nil
			}
			if p, ok := err.(*platform.Error); ok && p.Code == platform.CodeLocked {
				return true, nil
			}
			return false, err
		}
	} else {
		var err error
		instanceRoot, err = stopInstanceRoot()
		if err != nil {
			if errors.Is(err, errStopRootConflict) {
				return e.fail(ExitUnavailable, "legacy and current application directories both exist; resolve the migration conflict first; nothing stopped")
			}
			return e.fail(ExitUnavailable, "the default application directories could not be inspected safely; nothing stopped")
		}
		if instanceRoot == "" {
			fmt.Fprintln(e.stdout, "没有在运行的 Core")
			return ExitSuccess
		}
		// Stop only observes this existing root. It must never create a default
		// directory while a legacy-to-current migration is still pending.
		locked = func() (bool, error) { return platform.UserInstanceLockHeldAt(instanceRoot) }
	}
	held, err := locked()
	if err != nil {
		return e.fail(ExitUnavailable, "instance lock could not be inspected")
	}
	if !held {
		fmt.Fprintln(e.stdout, "没有在运行的 Core")
		return ExitSuccess
	}
	if !test {
		identity, err = platform.ReadInstanceAt(instanceRoot)
		if err != nil {
			return e.fail(ExitUnavailable, "Core identity unavailable; nothing stopped")
		}
	}
	if !canonicalDataAddr(identity.ControlAddr) || identity.StateDir == "" {
		return e.fail(ExitUnavailable, "Core identity invalid; nothing stopped")
	}
	token, err := platform.ReadSecret(identity.StateDir, platform.SecretControlToken)
	if err != nil {
		return e.fail(ExitUnavailable, "control credential unavailable")
	}
	raw, err := fetchSnapshot(e.ctx, identity.ControlAddr, string(token))
	if err != nil {
		return e.fail(ExitUnavailable, "Core identity could not be verified")
	}
	snapshot, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: Version, Commit: Commit})
	if err != nil || snapshot.Core == nil || snapshot.Core.Test != test || !test && (snapshot.Core.PID != identity.PID || snapshot.Core.StartedAt != identity.StartedAt) {
		return e.fail(ExitUnavailable, "Core identity changed; nothing stopped")
	}
	if !test {
		current, err := platform.ReadInstanceAt(instanceRoot)
		if err != nil || current != identity {
			return e.fail(ExitUnavailable, "Core identity changed; nothing stopped")
		}
	}
	if err := postCoreShutdown(e.ctx, identity.ControlAddr, string(token), snapshot.Core.PID, snapshot.Core.StartedAt); err != nil {
		return e.fail(ExitUnavailable, err.Error())
	}
	ctx, cancel := context.WithTimeout(e.ctx, stopWaitTimeout(e.ctx))
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		held, err := locked()
		if err != nil {
			return e.fail(ExitUnavailable, "instance lock could not be inspected")
		}
		conn, connectErr := net.DialTimeout("tcp4", identity.ControlAddr, 200*time.Millisecond)
		if conn != nil {
			conn.Close()
		}
		if !held && connectErr != nil {
			fmt.Fprintln(e.stdout, "已停止")
			return ExitSuccess
		}
		if !test && held {
			current, err := platform.ReadInstanceAt(instanceRoot)
			if err != nil && connectErr == nil || err == nil && current != identity {
				return e.fail(ExitUnavailable, "Core identity changed while waiting")
			}
		}
		select {
		case <-ctx.Done():
			fmt.Fprintln(e.stdout, "超时，Core 仍在运行")
			return ExitUnavailable
		case <-ticker.C:
		}
	}
}

// stopInstanceRoot selects the one existing default application root without
// creating either. A both-existing baseline is the migration conflict state:
// neither owner can be identified safely, so stop refuses instead of guessing.
func stopInstanceRoot() (string, error) {
	legacy, err := platform.LegacyDefaultPaths()
	if err != nil {
		return "", err
	}
	current, err := platform.DefaultPaths()
	if err != nil {
		return "", err
	}
	legacyLayout := platform.LayoutFor(legacy)
	currentLayout := platform.LayoutFor(current)
	legacyExists, err := migrationRootExists(legacyLayout.UserRoot)
	if err != nil {
		return "", err
	}
	currentExists, err := migrationRootExists(currentLayout.UserRoot)
	if err != nil {
		return "", err
	}
	switch {
	case legacyExists && currentExists:
		return "", errStopRootConflict
	case legacyExists:
		return legacyLayout.UserRoot, nil
	case currentExists:
		return currentLayout.UserRoot, nil
	default:
		return "", nil
	}
}
