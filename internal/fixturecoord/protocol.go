// Package fixturecoord owns only the private compiled-fixture coordination
// protocol. It imports no lifecycle/runtime owner and grants no production trust.
package fixturecoord

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"sluice/internal/jsonstrict"
)

const Limit = 64 << 10
const Budget = 2 * time.Second // never extends an earlier caller deadline
var ErrUnsupported = errors.New("fixture coordination unsupported")
var ErrAbort = errors.New("fixture instrumentation aborted")

// ErrDropReply is permitted only at the fixed accepted-reply emission owner.
var ErrDropReply = errors.New("fixture accepted reply deliberately dropped")
var ErrStartedUntracked = errors.New("fixture child started but untracked")

// StartedUntracked is irrevocable successful creation, even if tracking failed.
// It never authorizes a second launch, restoration or a signal by numeric PID.
type StartedUntracked struct{ Cause error }

func (e *StartedUntracked) Error() string        { return ErrStartedUntracked.Error() }
func (e *StartedUntracked) Unwrap() error        { return e.Cause }
func (e *StartedUntracked) Is(target error) bool { return target == ErrStartedUntracked }

type Identity struct {
	PID        int      `json:"pid"`
	Birth      [2]int64 `json:"birth"`
	UID        int      `json:"uid"`
	PPID       int      `json:"ppid"`
	PGID       int      `json:"pgid"`
	Executable string   `json:"executable"`
	RawSHA256  string   `json:"raw_sha256"`
}
type Plan struct {
	Role          string `json:"role"`
	Executable    string `json:"executable"`
	RawSHA256     string `json:"raw_sha256"`
	SourceSHA256  string `json:"source_tree_sha256"`
	BindingSHA256 string `json:"binding_sha256"`
	ArgvSHA256    string `json:"argv_sha256"`
	EnvSHA256     string `json:"env_sha256"`
	PolicySHA256  string `json:"policy_sha256"`
	OperationID   string `json:"operation_id"`
	Revision      uint64 `json:"revision"`
	Ordinal       uint64 `json:"ordinal"`
	FDPlanSHA256  string `json:"fd_plan_sha256"`
}
type Frame struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	Nonce         string `json:"nonce"`
	Sender        string `json:"sender"`
	LaunchID      string `json:"launch_id"`
	Body          any    `json:"body"`
}
type Reply struct {
	SchemaVersion int             `json:"schema_version"`
	Nonce         string          `json:"nonce"`
	LaunchID      string          `json:"launch_id"`
	Status        string          `json:"status"`
	Body          json.RawMessage `json:"body"`
}

func Hex(s string, n int) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(s) == n && hex.EncodeToString(b) == s
}

// StrictJSON rejects unknown, duplicate, missing and null fields at every
// object level. A schema exemplar gives the exact mandatory field set.
func StrictJSON(raw []byte, out any) error {
	if len(raw) == 0 || len(raw) > Limit || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return ErrAbort
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return ErrAbort
	}
	var actual any
	if json.Unmarshal(raw, &actual) != nil {
		return ErrAbort
	}
	exemplar, _ := json.Marshal(out)
	var expected any
	_ = json.Unmarshal(exemplar, &expected)
	var shape func(any, any) bool
	shape = func(a, b any) bool {
		if a == nil {
			return false
		}
		if aa, ok := a.([]any); ok {
			bb, ok := b.([]any)
			if !ok || len(aa) != len(bb) {
				return false
			}
			for i, v := range aa {
				if !shape(v, bb[i]) {
					return false
				}
			}
			return true
		}
		am, ok := a.(map[string]any)
		if !ok {
			return true
		}
		bm, ok := b.(map[string]any)
		if !ok || len(am) != len(bm) {
			return false
		}
		for k, v := range am {
			e, ok := bm[k]
			if !ok || !shape(v, e) {
				return false
			}
		}
		return true
	}
	if !shape(actual, expected) {
		return ErrAbort
	}
	return nil
}

type roundTrip func(context.Context, Frame) (Reply, error)
type Client struct {
	nonce, sender string
	exchange      roundTrip
	observe       func(int, string) (Identity, error) // private nil-default test boundary
	snapshot      func(string, []byte) (*os.File, error)
	inspectWire   func(context.Context, Frame, *os.File) (Reply, *os.File, error)
	mu            sync.Mutex
	aborted       bool
}

func (c *Client) admission() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.aborted {
		return ErrAbort
	}
	return nil
}

// Roles are the closed protocol purposes. Core ordinal1 is target/manual-start,
// ordinal2 is the same operation's one restore; successor ordinal1 is handoff.
// Helper ordinals are explicit invocations, never randomized retry operations.
func validLaunchCorrelation(role, operation string, revision, ordinal uint64) bool {
	switch role {
	case "core":
		return Hex(operation, 32) && revision > 0 && (ordinal == 1 || ordinal == 2)
	case "successor":
		return Hex(operation, 32) && revision > 0 && ordinal == 1
	case "manager":
		return (operation == "" || Hex(operation, 32)) && ordinal == 1
	case "bootstrap_describe", "bootstrap_prepare", "bootstrap_selection":
		return (operation == "" || Hex(operation, 32)) && ordinal > 0
	default:
		return false
	}
}

func (c *Client) request(ctx context.Context, kind, id string, body any) (Reply, error) {
	if err := c.admission(); err != nil {
		return Reply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, Budget)
	defer cancel()
	r, err := c.exchange(ctx, Frame{1, kind, c.nonce, c.sender, id, body})
	if err != nil || r.SchemaVersion != 1 || r.Nonce != c.nonce || !Hex(r.LaunchID, 32) {
		c.mu.Lock()
		c.aborted = true
		c.mu.Unlock()
		return Reply{}, ErrAbort
	}
	return r, nil
}
func (c *Client) await(ctx context.Context, id, kind string, body any) error {
	deadline, cancel := context.WithTimeout(ctx, Budget)
	defer cancel()
	for {
		r, e := c.request(deadline, kind, id, body)
		if e != nil {
			return e
		}
		if r.LaunchID != id {
			return c.abort()
		}
		if r.Status == "ack" {
			return nil
		}
		if r.Status != "pending" {
			return c.abort()
		}
		select {
		case <-deadline.Done():
			return c.abort()
		case <-time.After(5 * time.Millisecond):
		}
		kind = "wait_ack"
		body = struct{}{}
	}
}
func (c *Client) abort() error { c.mu.Lock(); c.aborted = true; c.mu.Unlock(); return ErrAbort }
func (c *Client) prearm(ctx context.Context, p Plan) (string, error) {
	if err := c.admission(); err != nil {
		return "", err
	}
	if !validLaunchCorrelation(p.Role, p.OperationID, p.Revision, p.Ordinal) {
		return "", c.abort()
	}
	r, e := c.request(ctx, "prearm", "00000000000000000000000000000000", p)
	if e != nil {
		return "", e
	}
	if r.Status != "allocated" {
		return "", c.abort()
	}
	return r.LaunchID, nil
}

// Admission is supplied only after the owning compiled-fixture verifier has
// validated the unchanged strict root binding and same-byte static self facts.
type Admission struct{ Root, BindingSHA256, SourceSHA256, Executable, RawSHA256 string }
type Attempt struct {
	client   *Client
	id       string
	env      []string
	fixed    *FixedStdio
	original *Identity
	joined   sync.Once
}
type CheckpointFact struct {
	Name             string `json:"name"`
	Purpose          string `json:"purpose"`
	OperationID      string `json:"operation_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	NextRevision     uint64 `json:"next_revision"`
	ContentSHA256    string `json:"content_sha256"`
	Ordinal          uint64 `json:"ordinal"`
	RequestDigest    string `json:"request_digest"`
}

// InspectedSnapshot is an immutable in-memory copy of the exact returned raw
// bytes, so normalization cannot race another read of an underlying pathname.
type InspectedSnapshot struct {
	*bytes.Reader
	DeclaredCodeSHA256 string
}

func (a *Attempt) Environment(fallback []string) []string {
	if a == nil {
		return fallback
	}
	return append([]string(nil), a.env...)
}

// ValidateCheckpoint is the fixed private schema shared by transport and owners.
func ValidateCheckpoint(f CheckpointFact) bool {
	phases := map[string]struct {
		purpose string
		ordinal uint64
	}{
		"journal.main.before_fsync": {"main", 1}, "journal.main.after_fsync": {"main", 2},
		"journal.main.before_rename": {"main", 3}, "journal.main.after_rename_before_dirsync": {"main", 4},
		"journal.main.after_dirsync_before_marker_clear": {"main", 5}, "journal.main.after_marker_clear": {"main", 6},
		"manager.reply.before_send": {"accepted_reply", 1},
	}
	for _, purpose := range []string{"stop_if_idle", "target_launch", "restore_launch", "target_activation", "restore_activation", "manual_launch"} {
		phases["engine."+purpose+".before_call"] = struct {
			purpose string
			ordinal uint64
		}{purpose, 1}
		phases["engine."+purpose+".after_call"] = struct {
			purpose string
			ordinal uint64
		}{purpose, 2}
	}
	phase, ok := phases[f.Name]
	if !ok || f.Purpose != phase.purpose || f.Ordinal != phase.ordinal || !Hex(f.ContentSHA256, 64) {
		return false
	}
	if f.OperationID != "" && !Hex(f.OperationID, 32) {
		return false
	}
	if f.RequestDigest != "" && !Hex(f.RequestDigest, 64) {
		return false
	}
	if f.Purpose == "main" {
		return f.ExpectedRevision < ^uint64(0) && f.NextRevision == f.ExpectedRevision+1
	}
	return Hex(f.OperationID, 32) && f.ExpectedRevision > 0 && f.ExpectedRevision == f.NextRevision && (f.Purpose != "accepted_reply" || Hex(f.RequestDigest, 64))
}
func (c *Client) checkpoint(ctx context.Context, fact CheckpointFact) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Retain the actual exchange deadline for admission after transport returns.
	ctx, cancel := context.WithTimeout(ctx, Budget)
	defer cancel()
	if ctx.Err() != nil || !ValidateCheckpoint(fact) {
		return c.abort()
	}
	r, err := c.request(ctx, "checkpoint", c.sender, fact)
	if ctx.Err() != nil {
		return c.abort()
	}
	if err != nil {
		return err
	}
	if r.LaunchID != c.sender || string(r.Body) != "{}" {
		return c.abort()
	}
	if r.Status == "drop_reply" && fact.Purpose == "accepted_reply" {
		return ErrDropReply
	}
	if r.Status != "continue" {
		return c.abort()
	}
	return nil
}
