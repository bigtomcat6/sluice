//go:build lifecyclefixture && darwin

package fixturecoord

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type configuration struct {
	SchemaVersion int            `json:"schema_version"`
	Test          bool           `json:"test"`
	Kind          string         `json:"kind"`
	Nonce         string         `json:"nonce"`
	Root          string         `json:"root"`
	Device        uint64         `json:"device"`
	Inode         uint64         `json:"inode"`
	UID           int            `json:"uid"`
	Socket        string         `json:"socket"`
	Guardian      Identity       `json:"guardian"`
	LaunchID      string         `json:"launch_id"`
	Role          string         `json:"role"`
	Executable    string         `json:"executable"`
	RawSHA256     string         `json:"raw_sha256"`
	SourceSHA256  string         `json:"source_tree_sha256"`
	BindingSHA256 string         `json:"binding_sha256"`
	PolicySHA256  string         `json:"policy_sha256"`
	FDPlanSHA256  string         `json:"fd_plan_sha256"`
	OuterRoot     DescriptorRoot `json:"outer_root"`
}

var processState struct {
	sync.Mutex
	c        *Client
	cfg      configuration
	retained []*os.Process
}

func privateRead(path string, limit int64) ([]byte, error) {
	fd, e := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, ErrUnsupported
	}
	f := os.NewFile(uintptr(fd), "fixture context")
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > limit {
		return nil, ErrUnsupported
	}
	var s unix.Stat_t
	if unix.Fstat(fd, &s) != nil || s.Uid != uint32(os.Getuid()) || s.Nlink != 1 {
		return nil, ErrUnsupported
	}
	raw, e := io.ReadAll(io.LimitReader(f, limit+1))
	var after unix.Stat_t
	if e != nil || len(raw) > int(limit) || unix.Fstat(fd, &after) != nil {
		return nil, ErrUnsupported
	}
	// This read itself advances atime on a freshly written file.
	s.Atim = after.Atim
	if s != after {
		return nil, ErrUnsupported
	}
	return raw, nil
}
func rawHash(reader io.ReaderAt) (string, []byte, error) {
	raw, e := io.ReadAll(io.NewSectionReader(reader, 0, (256<<20)+1))
	if e != nil || len(raw) < 32 || len(raw) > 256<<20 {
		return "", nil, ErrAbort
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:]), raw, nil
}
func hashJSON(v any) string {
	b, _ := json.Marshal(v)
	b = append(b, '\n')
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func canonicalEnv(env []string) []string {
	out := append([]string(nil), env...)
	sort.Strings(out)
	return out
}
func processIdentity(pid int, path string) (Identity, error) {
	if !identityAdapterAvailable() {
		return Identity{}, ErrUnsupported
	}
	return observeIdentity(pid, path, systemIdentityBoundary())
}
func authenticatePeer(pid, uid int, cfg configuration, observe func(int, string) (Identity, error)) bool {
	if pid != cfg.Guardian.PID || uid != cfg.UID {
		return false
	}
	actual, err := observe(pid, cfg.Guardian.Executable)
	return err == nil && identityEqual(actual, cfg.Guardian)
}
func identityEqual(a, b Identity) bool { return a == b }
func roleFromArgs(args []string) string {
	// The owning CLI still parses the full grammar before effects. This selects
	// only the fixed instrumentation role, never business arguments or trust.
	for i, arg := range args {
		if arg == "serve" {
			return "core"
		}
		if arg == "supervise" && i+1 < len(args) {
			switch args[i+1] {
			case "describe":
				return "bootstrap_describe"
			case "bootstrap":
				for _, value := range args[i+2:] {
					if value == "--resolve-manager" {
						return "bootstrap_selection"
					}
				}
				return "bootstrap_prepare"
			case "selection":
				return "bootstrap_selection"
			case "run":
				for _, a := range args {
					if a == "--handoff-operation-id" {
						return "successor"
					}
				}
				return "manager"
			}
		}
	}
	return ""
}
func Admit(expected Admission) error {
	if !identityAdapterAvailable() {
		return ErrUnsupported
	}
	processState.Lock()
	if processState.c != nil {
		if processState.cfg.Root != expected.Root || processState.cfg.RawSHA256 != expected.RawSHA256 || processState.cfg.SourceSHA256 != expected.SourceSHA256 || processState.cfg.BindingSHA256 != expected.BindingSHA256 || processState.cfg.Executable != expected.Executable {
			processState.Unlock()
			return ErrAbort
		}
		processState.Unlock()
		return nil
	}
	processState.Unlock()
	id := os.Getenv("ROUTER_FIXTURE_LAUNCH_ID")
	if !Hex(id, 32) || !filepath.IsAbs(expected.Root) {
		return ErrUnsupported
	}
	raw, e := privateRead(filepath.Join(expected.Root, ".fixture-coordinator-"+id+".json"), Limit)
	if e != nil {
		return e
	}
	var cfg configuration
	if StrictJSON(raw, &cfg) != nil || cfg.SchemaVersion != 1 || !cfg.Test || cfg.Kind != "fixture_coordination" || !Hex(cfg.Nonce, 32) || cfg.LaunchID != id || cfg.Root != expected.Root || cfg.UID != os.Getuid() || cfg.BindingSHA256 != expected.BindingSHA256 || cfg.SourceSHA256 != expected.SourceSHA256 || cfg.Executable != expected.Executable || cfg.RawSHA256 != expected.RawSHA256 || cfg.Role != roleFromArgs(os.Args) || !Hex(cfg.PolicySHA256, 64) || !Hex(cfg.FDPlanSHA256, 64) {
		return ErrUnsupported
	}
	var st unix.Stat_t
	if unix.Lstat(expected.Root, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0777 != 0700 || st.Uid != uint32(cfg.UID) || uint64(st.Dev) != cfg.Device || st.Ino != cfg.Inode {
		return ErrUnsupported
	}
	if !filepath.IsAbs(cfg.Socket) || filepath.Clean(cfg.Socket) != cfg.Socket || filepath.Base(cfg.Socket) != "guardian.sock" || strings.HasPrefix(cfg.Socket, expected.Root+string(os.PathSeparator)) {
		return ErrUnsupported
	}
	var outer unix.Stat_t
	if cfg.OuterRoot.Path != filepath.Dir(filepath.Dir(cfg.Socket)) || cfg.OuterRoot.UID != cfg.UID || unix.Lstat(cfg.OuterRoot.Path, &outer) != nil || outer.Mode&unix.S_IFMT != unix.S_IFDIR || outer.Mode&0777 != 0700 || int(outer.Uid) != cfg.UID || uint64(outer.Dev) != cfg.OuterRoot.Device || outer.Ino != cfg.OuterRoot.Inode {
		return ErrUnsupported
	}
	client := &Client{nonce: cfg.Nonce, sender: id}
	client.exchange = func(ctx context.Context, f Frame) (Reply, error) {
		r, out, e := exchange(ctx, cfg, f, nil)
		if out != nil {
			out.Close()
			return Reply{}, ErrAbort
		}
		return r, e
	}
	localFixed, e := localDescriptorEntry(cfg)
	if e != nil {
		return e
	}
	body := map[string]any{"role": cfg.Role, "executable": cfg.Executable, "raw_sha256": cfg.RawSHA256, "source_tree_sha256": cfg.SourceSHA256, "binding_sha256": cfg.BindingSHA256, "policy_sha256": cfg.PolicySHA256, "argv_sha256": hashJSON(os.Args), "env_sha256": hashJSON(canonicalEnv(os.Environ())), "fd_plan_sha256": cfg.FDPlanSHA256, "local_fixed": localFixed}
	if e := client.await(context.Background(), id, "child_entry", body); e != nil {
		return e
	}
	processState.Lock()
	defer processState.Unlock()
	if processState.c != nil {
		return ErrAbort
	}
	processState.c = client
	processState.cfg = cfg
	return nil
}
func current() (*Client, configuration) {
	processState.Lock()
	defer processState.Unlock()
	return processState.c, processState.cfg
}
func Fence() error {
	c, _ := current()
	if c == nil {
		return ErrUnsupported
	}
	return c.admission()
}
func Prearm(ctx context.Context, p Plan) (*Attempt, error) {
	c, cfg := current()
	if !identityAdapterAvailable() {
		return nil, ErrUnsupported
	}
	if c == nil {
		return nil, ErrUnsupported
	}
	if !validLaunchCorrelation(p.Role, p.OperationID, p.Revision, p.Ordinal) {
		return nil, c.abort()
	}
	if e := Fence(); e != nil {
		return nil, e
	}
	if p.SourceSHA256 != cfg.SourceSHA256 || p.BindingSHA256 != cfg.BindingSHA256 || p.PolicySHA256 != cfg.PolicySHA256 {
		return nil, c.abort()
	}
	id, e := c.prearm(ctx, p)
	if e != nil {
		return nil, e
	}
	return &Attempt{client: c, id: id}, nil
}
func (a *Attempt) Started(ctx context.Context, child *os.Process, path string) error {
	if a == nil || a.client == nil || child == nil {
		return &StartedUntracked{ErrAbort}
	}
	c := a.client
	if err := c.admission(); err != nil {
		processState.Lock()
		processState.retained = append(processState.retained, child)
		processState.Unlock()
		return &StartedUntracked{err}
	}
	// Retain the actual creator's handle on any failure. A wire record cannot
	// transfer it to Python or turn successful creation into not-created.
	observe := a.client.observe
	if observe == nil {
		observe = processIdentity
	}
	identity, e := observeAfterExec(ctx, observe, child.Pid, path)
	if e == nil && identity.PPID != os.Getpid() {
		e = ErrAbort
	}
	if e == nil {
		e = a.client.await(ctx, a.id, "register_started", map[string]any{"child": identity})
	}
	if e != nil {
		_ = c.abort()
		processState.Lock()
		processState.retained = append(processState.retained, child)
		processState.Unlock()
		return &StartedUntracked{e}
	}
	a.original = &identity
	return nil
}

// StartProcess returns while the kernel can still be finishing the child's exec,
// when its path is briefly unreadable. Only the wait is bounded here: each attempt
// is the full comparison, and an identity that never settles still fails.
func observeAfterExec(ctx context.Context, observe func(int, string) (Identity, error), pid int, path string) (Identity, error) {
	deadline, cancel := context.WithTimeout(ctx, Budget)
	defer cancel()
	for {
		identity, e := observe(pid, path)
		if e == nil {
			return identity, nil
		}
		select {
		case <-deadline.Done():
			return Identity{}, e
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Joined is called only by the actual creator after its retained child's Wait4.
// Queue the immutable observation; never perform socket I/O under Host locks.
// This is a report of that wait, not a transfer of the process handle.
func (a *Attempt) Joined(exitCode int) {
	if a == nil || a.client == nil {
		return
	}
	a.joined.Do(func() {
		if a.original == nil {
			_ = a.client.abort()
			return
		}
		original := *a.original
		go func() {
			reply, err := a.client.request(context.Background(), "creator_joined", a.id,
				map[string]any{"child": original, "exit_code": exitCode, "wait_kind": "creator_wait4"})
			if err != nil || reply.Status != "joined" || reply.LaunchID != a.id {
				_ = a.client.abort()
			}
		}()
	})
}
func Checkpoint(ctx context.Context, fact CheckpointFact) error {
	c, _ := current()
	if c == nil {
		return ErrUnsupported
	}
	return c.checkpoint(ctx, fact)
}
func Inspect(reader io.ReaderAt) (result io.ReaderAt, closeResult func(), returnedErr error) {
	if !identityAdapterAvailable() {
		return nil, func() {}, ErrUnsupported
	}
	c, cfg := current()
	if c == nil {
		return nil, func() {}, ErrUnsupported
	}
	defer func() {
		if returnedErr != nil {
			_ = c.abort()
		}
	}()
	if err := c.admission(); err != nil {
		return nil, func() {}, err
	}
	input, raw, e := rawHash(reader)
	if e != nil {
		return nil, func() {}, c.abort()
	}
	if err := c.admission(); err != nil {
		return nil, func() {}, err
	}
	setup := c.snapshot
	if setup == nil {
		setup = createInspectionSnapshot
	}
	snapshot, e := setup(cfg.Root, raw)
	if e != nil || snapshot == nil {
		return nil, func() {}, c.abort()
	}
	defer snapshot.Close()
	ctx, cancel := context.WithTimeout(context.Background(), Budget)
	defer cancel()
	wire := c.inspectWire
	if wire == nil {
		wire = func(ctx context.Context, f Frame, input *os.File) (Reply, *os.File, error) {
			return exchange(ctx, cfg, f, input)
		}
	}
	if err := c.admission(); err != nil {
		return nil, func() {}, err
	}
	response, out, e := wire(ctx, Frame{1, "inspect", c.nonce, c.sender, c.sender, map[string]any{"size": len(raw), "raw_sha256": input}}, snapshot)
	if e != nil || out == nil {
		if out != nil {
			_ = out.Close()
		}
		return nil, func() {}, c.abort()
	}
	reject := func() (io.ReaderAt, func(), error) { out.Close(); return nil, func() {}, c.abort() }
	var facts struct {
		Input  string `json:"input_sha256"`
		Output string `json:"output_sha256"`
		Code   string `json:"code_sha256"`
		Size   int64  `json:"size"`
	}
	if StrictJSON(response.Body, &facts) != nil || response.Status != "inspected" || response.Nonce != cfg.Nonce || response.LaunchID != cfg.LaunchID || facts.Input != input || !Hex(facts.Code, 64) {
		return reject()
	}
	before, e := out.Stat()
	if e != nil {
		return reject()
	}
	actual, rawOutput, e := rawHash(out)
	after, statErr := out.Stat()
	if e != nil || actual != facts.Output || int64(len(rawOutput)) != facts.Size || statErr != nil || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
		return reject()
	}
	_ = out.Close()
	return &InspectedSnapshot{Reader: bytes.NewReader(rawOutput), DeclaredCodeSHA256: facts.Code}, func() {}, nil
}

func exchange(ctx context.Context, cfg configuration, frame Frame, input *os.File) (Reply, *os.File, error) {
	var reply Reply
	conn, e := (&net.Dialer{}).DialContext(ctx, "unix", cfg.Socket)
	if e != nil {
		return reply, nil, e
	}
	defer conn.Close()
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return reply, nil, ErrAbort
	}
	deadline := time.Now().Add(Budget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if e = conn.SetDeadline(deadline); e != nil {
		return reply, nil, e
	}
	rawConn, e := unixConn.SyscallConn()
	if e != nil {
		return reply, nil, e
	}
	peerOK := false
	e = rawConn.Control(func(fd uintptr) {
		pid, pe := unix.GetsockoptInt(int(fd), 0, unix.LOCAL_PEERPID)
		cred, ce := unix.GetsockoptXucred(int(fd), 0, unix.LOCAL_PEERCRED)
		if pe != nil || ce != nil || cred.Uid != uint32(cfg.UID) || pid != cfg.Guardian.PID {
			return
		}
		peerOK = authenticatePeer(pid, int(cred.Uid), cfg, processIdentity)
	})
	if e != nil || !peerOK {
		return reply, nil, ErrAbort
	}
	raw, e := json.Marshal(frame)
	if e != nil || len(raw) > Limit {
		return reply, nil, ErrAbort
	}
	header := make([]byte, 4)
	binary.BigEndian.PutUint32(header, uint32(len(raw)))
	var rights []byte
	if input != nil {
		rights = unix.UnixRights(int(input.Fd()))
	}
	n, _, e := unixConn.WriteMsgUnix(header, rights, nil)
	if e != nil {
		return reply, nil, e
	}
	if _, e = unixConn.Write(append(header[n:], raw...)); e != nil {
		return reply, nil, e
	}
	if e = unixConn.CloseWrite(); e != nil {
		return reply, nil, e
	}
	var received []int
	good := false
	defer func() {
		if !good {
			for _, fd := range received {
				unix.Close(fd)
			}
		}
	}()
	take := func(b []byte) (int, error) {
		ancillary := make([]byte, unix.CmsgSpace(8*4))
		n, oob, flags, _, err := unixConn.ReadMsgUnix(b, ancillary)
		messages, parseErr := unix.ParseSocketControlMessage(ancillary[:oob])
		bad := parseErr != nil
		for _, m := range messages {
			fds, fe := unix.ParseUnixRights(&m)
			if fe != nil {
				bad = true
				continue
			}
			received = append(received, fds...)
			for _, fd := range fds {
				unix.CloseOnExec(fd)
			}
		}
		if bad || flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) != 0 || len(received) > 1 {
			return n, ErrAbort
		}
		return n, err
	}
	read := func(b []byte) error {
		for len(b) > 0 {
			n, err := take(b)
			// A failed ReadMsgUnix reports n == -1 along with its error.
			if n < 0 {
				n = 0
			}
			if n == 0 && err == nil {
				return io.ErrUnexpectedEOF
			}
			b = b[n:]
			if err != nil {
				return err
			}
		}
		return nil
	}
	if e = read(header); e != nil {
		return reply, nil, e
	}
	size := binary.BigEndian.Uint32(header)
	if size == 0 || size > Limit {
		return reply, nil, ErrAbort
	}
	raw = make([]byte, size)
	if e = read(raw); e != nil {
		return reply, nil, e
	}
	tail := make([]byte, 1)
	n, e = take(tail)
	if n != 0 || e != io.EOF {
		return reply, nil, ErrAbort
	}
	if StrictJSON(raw, &reply) != nil {
		return reply, nil, ErrAbort
	}
	if input == nil {
		if len(received) != 0 {
			return reply, nil, ErrAbort
		}
		good = true
		return reply, nil, nil
	}
	if len(received) != 1 {
		return reply, nil, ErrAbort
	}
	var st unix.Stat_t
	fd := received[0]
	mode, me := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Mode&0777 != 0600 || st.Uid != uint32(cfg.UID) || st.Size < 32 || st.Size > 256<<20 || me != nil || mode&unix.O_ACCMODE != unix.O_RDONLY {
		return reply, nil, ErrAbort
	}
	good = true
	return reply, os.NewFile(uintptr(fd), "guardian normalized readonly snapshot"), nil
}

// PrepareLaunch fixes the final child environment before prearm. No launch ID
// or environment mutation is permitted after the intent has been persisted.
func PrepareLaunch(context.Context, string, string, []string, []string, string, uint64, uint64) (*Attempt, error) {
	// An unbound legacy call cannot prearm a child without retained origins.
	return nil, ErrUnsupported
}
func AdmitFixedLaunch(ctx context.Context, role, path string, args, env []string, operation string, revision, ordinal uint64) (*LaunchAdmission, error) {
	c, cfg := current()
	if !identityAdapterAvailable() || c == nil {
		return nil, ErrUnsupported
	}
	if !validLaunchCorrelation(role, operation, revision, ordinal) {
		return nil, c.abort()
	}
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if e := c.admission(); e != nil {
		return nil, e
	}
	return &LaunchAdmission{client: c, root: DescriptorRoot{cfg.Root, cfg.Device, cfg.Inode, cfg.UID}, outer: cfg.OuterRoot, nonce: cfg.Nonce, source: cfg.SourceSHA256, binding: cfg.BindingSHA256, policy: cfg.PolicySHA256, role: role, path: path, args: append([]string(nil), args...), env: append([]string(nil), env...), operation: operation, revision: revision, ordinal: ordinal}, nil
}
func (a *LaunchAdmission) Prepare(ctx context.Context, fixed *FixedStdio) (*Attempt, error) {
	if a == nil || fixed == nil {
		return nil, ErrUnsupported
	}
	c := a.client
	if e := c.admission(); e != nil {
		return nil, e
	}
	objects, mappings, provenance, e := fixed.facts()
	if e != nil {
		return nil, c.abort()
	}
	var random [16]byte
	if _, e = rand.Read(random[:]); e != nil {
		return nil, c.abort()
	}
	id := hex.EncodeToString(random[:])
	finalEnv := []string{}
	for _, value := range a.env {
		if !strings.HasPrefix(value, "ROUTER_FIXTURE_LAUNCH_ID=") {
			finalEnv = append(finalEnv, value)
		}
	}
	finalEnv = append(finalEnv, "ROUTER_FIXTURE_LAUNCH_ID="+id)
	fd, e := unix.Open(a.path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, c.abort()
	}
	f := os.NewFile(uintptr(fd), "fixed intended executable")
	raw, _, e := rawHash(f)
	_ = f.Close()
	if e != nil {
		return nil, c.abort()
	}
	scopeKind := "runtime_actor"
	if a.role == "bootstrap_describe" {
		scopeKind = "bootstrap_describe"
	}
	descriptors := DescriptorPlan{1, "fixture_fixed_descriptors", true, a.nonce, id, a.role, a.source, a.binding, raw, a.operation, a.revision, a.ordinal, DescriptorScope{scopeKind, a.outer, a.root}, objects, mappings, provenance}
	descriptorRaw, e := json.Marshal(descriptors)
	if e != nil {
		return nil, c.abort()
	}
	descriptorRaw = append(descriptorRaw, '\n')
	if e = writeDescriptorPlan(a.root, id, descriptorRaw); e != nil {
		return nil, c.abort()
	}
	digest := sha256.Sum256(descriptorRaw)
	p := Plan{Role: a.role, Executable: a.path, RawSHA256: raw, SourceSHA256: a.source, BindingSHA256: a.binding, ArgvSHA256: hashJSON(append([]string{a.path}, a.args...)), EnvSHA256: hashJSON(canonicalEnv(finalEnv)), PolicySHA256: a.policy, OperationID: a.operation, Revision: a.revision, Ordinal: a.ordinal, FDPlanSHA256: hex.EncodeToString(digest[:])}
	r, e := c.request(ctx, "prearm", id, p)
	if e != nil {
		return nil, e
	}
	if r.Status != "allocated" || r.LaunchID != id {
		return nil, c.abort()
	}
	return &Attempt{client: c, id: id, env: finalEnv, fixed: fixed}, nil
}

func IsFixture() bool { return true }

func createInspectionSnapshot(root string, raw []byte) (*os.File, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, ErrAbort
	}
	path := filepath.Join(root, ".inspection-input-"+hex.EncodeToString(token[:]))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, ErrAbort
	}
	_, writeErr := file.Write(raw)
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return nil, ErrAbort
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrAbort
	}
	return os.NewFile(uintptr(fd), "fixture inspection input"), nil
}
