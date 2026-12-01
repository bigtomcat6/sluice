package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	migrationStopJournalName = "migration-stop.json"
	migrationStopJournalV    = 1
	maxLifecycleBytes        = 64 << 10
	maxStopRecordBytes       = 64 << 10
	maxStopReplyBytes        = 4 << 10
)

// migrationStopJournal records the authenticated legacy lifecycle binding
// before the first stop request. It is the only way a run interrupted after
// the Core exited can distinguish "never stopped by migration" from "stopped
// but missing proof". It is removed only after the clean maintenance receipt
// has been verified in the renamed state root.
type migrationStopJournal struct {
	Version           int                   `json:"version"`
	OperationID       lifecycle.OperationID `json:"operation_id"`
	Identity          lifecycle.Identity    `json:"identity"`
	Build             lifecycle.Build       `json:"build"`
	LaunchFingerprint string                `json:"launch_fingerprint"`
}

func validLaunchFingerprint(fingerprint string) bool {
	if len(fingerprint) != len("sha256:")+64 || !strings.HasPrefix(fingerprint, "sha256:") {
		return false
	}
	for _, c := range fingerprint[len("sha256:"):] {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func readMigrationStopJournal(pin *platform.PinnedDir) (migrationStopJournal, bool, error) {
	var journal migrationStopJournal
	if pin == nil {
		return journal, false, nil
	}
	raw, err := pin.ReadFile(migrationStopJournalName, maxStopRecordBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return journal, false, nil
		}
		return journal, false, migrationFailure(platform.CodeMigrationFailed,
			"the interrupted migration stop record could not be read")
	}
	if err := json.Unmarshal(raw, &journal); err != nil {
		return journal, false, migrationFailure(platform.CodeMigrationFailed,
			"the interrupted migration stop record is invalid")
	}
	if err := validateMigrationStopJournal(journal); err != nil {
		return journal, false, err
	}
	return journal, true, nil
}

func validateMigrationStopJournal(journal migrationStopJournal) error {
	if journal.Version != migrationStopJournalV ||
		journal.Identity.Validate() != nil ||
		journal.Build.Validate() != nil ||
		!validLaunchFingerprint(journal.LaunchFingerprint) {
		return migrationFailure(platform.CodeMigrationFailed,
			"the interrupted migration stop record is invalid")
	}
	if _, err := lifecycle.ParseOperationID(journal.OperationID.String()); err != nil {
		return migrationFailure(platform.CodeMigrationFailed,
			"the interrupted migration stop record is invalid")
	}
	return nil
}

func writeMigrationStopJournal(pin *platform.PinnedDir, journal migrationStopJournal) error {
	raw, err := json.Marshal(journal)
	if err != nil {
		return migrationFailure(platform.CodeMigrationFailed,
			"the migration stop record could not be encoded")
	}
	if pin == nil {
		return migrationFailure(platform.CodeMigrationFailed,
			"the legacy state directory disappeared; nothing was stopped")
	}
	if err := pin.ReplaceFile(migrationStopJournalName, raw); err != nil {
		return migrationFailure(platform.CodeMigrationFailed,
			"the migration stop record could not be written; nothing was stopped")
	}
	if err := pin.Sync(); err != nil {
		return migrationFailure(platform.CodeMigrationFailed,
			"the migration stop record could not be synced; nothing was stopped")
	}
	return nil
}

func removeMigrationStopJournal(pin *platform.PinnedDir) error {
	if err := pin.Remove(migrationStopJournalName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return pin.Sync()
}

// verifyMigrationStopProof enforces a pending recorded stop before any root is
// renamed. A missing journal means this migration never attempted a stop.
func verifyMigrationStopProof(state *platform.PinnedDir) error {
	journal, ok, err := readMigrationStopJournal(state)
	if err != nil || !ok {
		return err
	}
	return verifyMigrationStopReceipt(state, journal)
}

func verifyMigrationStopReceipt(state *platform.PinnedDir, journal migrationStopJournal) error {
	pin, ok, err := pinOptionalChildDir(state, maintenanceDirName)
	if err != nil {
		return err
	}
	if !ok {
		return migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core exited without a clean maintenance receipt; nothing was changed")
	}
	defer pin.Close()
	name := journal.OperationID.String() + ".json"
	raw, err := pin.ReadFile(name, maxReceiptBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return migrationFailure(platform.CodeMigrationFailed,
				"the legacy Core exited without a clean maintenance receipt; nothing was changed")
		}
		return migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core maintenance receipt could not be read; nothing was changed")
	}
	var receipt lifecycle.ExitReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core maintenance receipt is invalid; nothing was changed")
	}
	if receipt.Version != maintenanceReceiptV || !receipt.Clean ||
		receipt.Mode != lifecycle.ExitModeMaintenance ||
		receipt.OperationID != journal.OperationID {
		return migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core did not exit through a clean maintenance stop; nothing was changed")
	}
	if receipt.Identity.Validate() != nil || receipt.Build.Validate() != nil ||
		!validLaunchFingerprint(receipt.LaunchFingerprint) {
		return migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core maintenance receipt is invalid; nothing was changed")
	}
	if receipt.Identity != journal.Identity ||
		receipt.Build != journal.Build ||
		receipt.LaunchFingerprint != journal.LaunchFingerprint {
		return migrationFailure(platform.CodeMigrationIdentity,
			"the legacy Core maintenance receipt does not match the stopped instance; nothing was changed")
	}
	return nil
}

// finalizeMigrationStopJournal removes the record only after the receipt is
// verified in the renamed state root. An interrupted correction therefore
// repeats the proof instead of skipping it.
func finalizeMigrationStopJournal(state *platform.PinnedDir) error {
	journal, ok, err := readMigrationStopJournal(state)
	if err != nil || !ok {
		return err
	}
	if err := verifyMigrationStopReceipt(state, journal); err != nil {
		return err
	}
	if err := removeMigrationStopJournal(state); err != nil {
		return migrationFailure(platform.CodeMigrationFailed,
			"the completed migration stop record could not be removed")
	}
	return nil
}

// stopLegacyCore binds the registered instance to its authenticated lifecycle
// projection, commits the atomic idle stop, waits for both old locks and both
// listeners to exit, and then requires the clean maintenance receipt. A 202 is
// only an accepted request, never exit proof.
func stopLegacyCore(ctx context.Context, stateDir string, tree *migrationTree, check func() error) error {
	if tree.user == nil || tree.state == nil {
		return migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity could not be verified; nothing was changed")
	}
	readInstance := func() (platform.Instance, error) {
		var instance platform.Instance
		raw, err := tree.user.ReadFile(platform.InstanceName, maxInstanceBytes)
		if err != nil {
			return instance, err
		}
		err = json.Unmarshal(raw, &instance)
		return instance, err
	}
	identity, err := readInstance()
	if err != nil || !validLegacyInstance(identity, stateDir) {
		return migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity could not be verified; nothing was changed")
	}
	token, err := tree.state.ReadSecret(platform.SecretControlToken)
	if err != nil {
		return migrationFailure(platform.CodeMigrationIdentity,
			"the legacy control credential is unavailable; nothing was changed")
	}
	view, err := fetchLegacyLifecycle(ctx, identity.ControlAddr, string(token))
	if err != nil || !legacyLifecycleMatches(view, identity) {
		return migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity could not be verified; nothing was changed")
	}
	current, err := readInstance()
	if err != nil || current != identity {
		return migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity changed; nothing was stopped")
	}

	journal, hasJournal, err := readMigrationStopJournal(tree.state)
	if err != nil {
		return err
	}
	operation := lifecycle.OperationID("")
	created := false
	if hasJournal {
		if journal.Identity == view.Identity &&
			journal.Build == view.Build &&
			journal.LaunchFingerprint == view.LaunchFingerprint {
			// Reuse the operation from an interrupted attempt so the same
			// atomic idle decision is confirmed instead of creating a second
			// stop intent.
			operation = journal.OperationID
		} else if err := verifyMigrationStopReceipt(tree.state, journal); err != nil {
			// A record for another process is only superseded after its own
			// clean exit proof exists.
			return err
		}
	}

	switch view.Phase {
	case lifecycle.PhaseRunning:
		if !legacyCoreIdleForStop(view) {
			return migrationFailure(platform.CodeMigrationInflight,
				"the legacy Core is not idle enough for a maintenance stop; retry after it has been idle for at least %d seconds; nothing was changed",
				lifecycle.MinimumIdleSeconds)
		}
		if operation == "" {
			operation, err = lifecycle.NewOperationID()
			if err != nil {
				return migrationFailure(platform.CodeMigrationFailed,
					"the migration stop operation could not be created")
			}
			created = !hasJournal
		}
	case lifecycle.PhaseDraining:
		if view.OperationID == nil {
			return migrationFailure(platform.CodeMigrationFailed,
				"the legacy Core is draining without a recorded operation; nothing was changed")
		}
		if operation != "" && operation != *view.OperationID {
			if err := verifyMigrationStopReceipt(tree.state, journal); err != nil {
				return err
			}
		}
		operation = *view.OperationID
	default:
		return migrationFailure(platform.CodeMigrationInflight,
			"the legacy Core is not ready to stop; retry after it is running; nothing was changed")
	}

	intent := migrationStopJournal{
		Version:           migrationStopJournalV,
		OperationID:       operation,
		Identity:          view.Identity,
		Build:             view.Build,
		LaunchFingerprint: view.LaunchFingerprint,
	}
	if err := check(); err != nil {
		return err
	}
	if !hasJournal || intent != journal {
		if err := writeMigrationStopJournal(tree.state, intent); err != nil {
			return err
		}
	}
	definiteRefusal, err := postLegacyStopIfIdle(ctx, identity.ControlAddr, string(token), intent)
	if err != nil {
		// A definite refusal did not commit a stop, so its record must not
		// outlive the process. A transport or server failure may have done so,
		// so that record is retained for recovery.
		if created && definiteRefusal {
			if current, ok, readErr := readMigrationStopJournal(tree.state); readErr == nil && ok && current == intent {
				_ = removeMigrationStopJournal(tree.state)
			}
		}
		return err
	}
	if err := waitForLegacyExit(ctx, tree, identity); err != nil {
		return err
	}
	return verifyMigrationStopReceipt(tree.state, intent)
}

// legacyCoreIdleForStop mirrors the Core's atomic stop-if-idle gate: running,
// ready, no active or pending work, and at least the fixed continuous-idle
// policy. IdleMS is truncated milliseconds, so a value at or above the
// threshold proves the gate's own comparison at snapshot time; later activity
// still makes the real request refuse. Eligibility is always re-checked, never
// inferred from an earlier projection.
func legacyCoreIdleForStop(view lifecycle.CoreLifecycle) bool {
	return view.Phase == lifecycle.PhaseRunning && view.Ready &&
		view.ActiveRequests == 0 && view.ActiveMutations == 0 &&
		view.PendingCompletions == 0 &&
		view.IdleMS >= lifecycle.MinimumIdleSeconds*1000
}

func legacyLifecycleMatches(view lifecycle.CoreLifecycle, identity platform.Instance) bool {
	version := identity.Version
	if version == "" {
		version = "dev"
	}
	return view.Protocol == lifecycle.CoreProtocolVersion &&
		view.Identity.Validate() == nil &&
		uint64(view.Identity.PID) == uint64(identity.PID) &&
		view.Identity.StartedAt == identity.StartedAt &&
		view.Build.Validate() == nil &&
		view.Build.Version == version &&
		view.Formats.Validate() == nil &&
		view.ControlContract.Validate() == nil &&
		validLaunchFingerprint(view.LaunchFingerprint)
}

func fetchLegacyLifecycle(ctx context.Context, addr, token string) (lifecycle.CoreLifecycle, error) {
	var view lifecycle.CoreLifecycle
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/api/v3/core/lifecycle", nil)
	if err != nil {
		return view, err
	}
	req.Host = addr
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return view, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return view, fmt.Errorf("legacy lifecycle status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxLifecycleBytes+1))
	if err != nil || len(raw) > maxLifecycleBytes {
		return view, errors.New("legacy lifecycle response is unavailable")
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		return view, err
	}
	return view, nil
}

// postLegacyStopIfIdle returns definiteRefusal=true only when the reply proves
// the Core did not commit an idle stop. Transport failures, server errors and an
// unreadable 202 reply stay ambiguous so their journal is retained for recovery.
func postLegacyStopIfIdle(ctx context.Context, addr, token string, journal migrationStopJournal) (bool, error) {
	body, err := json.Marshal(lifecycle.StopIfIdleRequest{
		OperationID:       journal.OperationID,
		MinIdleSeconds:    lifecycle.MinimumIdleSeconds,
		LaunchFingerprint: journal.LaunchFingerprint,
	})
	if err != nil {
		return true, migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core stop request could not be encoded; nothing was stopped")
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/api/v3/core/stop-if-idle", bytes.NewReader(body))
	if err != nil {
		return true, migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core stop request is invalid; nothing was stopped")
	}
	req.Host = addr
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ModelRouter-Core-Identity",
		fmt.Sprintf("%d:%d", journal.Identity.PID, journal.Identity.StartedAt))
	resp, err := client.Do(req)
	if err != nil {
		return false, migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core did not acknowledge the stop request; nothing was forced")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxStopReplyBytes+1))
	if readErr != nil || len(raw) > maxStopReplyBytes {
		return false, migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core stop reply is unavailable; nothing was forced")
	}
	if resp.StatusCode == http.StatusAccepted {
		var result lifecycle.StopResult
		if err := json.Unmarshal(raw, &result); err != nil ||
			result.State != lifecycle.StopStateSubmitted ||
			result.OperationID != journal.OperationID {
			return false, migrationFailure(platform.CodeMigrationFailed,
				"the legacy Core accepted an unexpected idle-stop request; nothing was forced")
		}
		return false, nil
	}
	// Only the gate's explicit no-commit decisions can roll back a new
	// intent. Other conflicts can mean an operation is already accepted.
	var errorBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &errorBody)
	code := errorBody.Error.Code
	switch {
	case resp.StatusCode == http.StatusConflict && code == "core_not_idle":
		return true, migrationFailure(platform.CodeMigrationInflight,
			"the legacy Core is not idle; retry after it has been idle long enough; nothing was changed")
	case resp.StatusCode == http.StatusConflict && code == "core_not_ready":
		return true, migrationFailure(platform.CodeMigrationInflight,
			"the legacy Core is not ready to stop; retry after it is running; nothing was changed")
	case resp.StatusCode == http.StatusConflict:
		return false, migrationFailure(platform.CodeMigrationIdentity,
			"the running legacy Core identity changed; nothing was stopped")
	default:
		return false, migrationFailure(platform.CodeMigrationFailed,
			"the legacy Core did not acknowledge a normal idle stop; nothing was forced")
	}
}

func waitForLegacyExit(ctx context.Context, tree *migrationTree, identity platform.Instance) error {
	deadline := time.Now().Add(stopWaitTimeout(ctx))
	ticker := time.NewTicker(migrationPollInterval)
	defer ticker.Stop()
	addrs := []string{identity.ControlAddr}
	if identity.DataAddr != identity.ControlAddr {
		addrs = append(addrs, identity.DataAddr)
	}
	for {
		coreHeld, err := tree.coreLocksHeld()
		if err != nil {
			return migrationFailure(platform.CodeMigrationFailed, "the legacy Core lock could not be checked")
		}
		listening := false
		for _, addr := range addrs {
			open, err := platform.TCPAddrListening(addr)
			if err != nil {
				return migrationFailure(platform.CodeMigrationFailed,
					"the legacy Core listener could not be checked")
			}
			listening = listening || open
		}
		if !coreHeld && !listening {
			return nil
		}
		if !time.Now().Before(deadline) {
			return migrationFailure(platform.CodeMigrationStopTimeout,
				"the legacy Core did not finish its normal shutdown in time; nothing was forced")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
