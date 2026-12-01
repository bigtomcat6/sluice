package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"hard-audit-v3-go/internal/verify"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func encode(t *testing.T, v contract.Value) []byte {
	t.Helper()
	raw, c := contract.EncodeCJ2(v, contract.Limits{Bytes: 2097152, Depth: 32, StringBytes: 349528})
	if c != "" {
		t.Fatal(c)
	}
	return raw
}
func value(t *testing.T, raw []byte) contract.Value {
	t.Helper()
	v, c := contract.ParseCJ2(raw, contract.Limits{Bytes: 2097152, Depth: 32, StringBytes: 349528})
	if c != "" {
		t.Fatal(c)
	}
	return v
}
func control(t *testing.T, c testfixture.Case, obs contract.Value) []byte {
	d := sha256.Sum256(c.Registry)
	return encode(t, contract.ObjectValue(map[string]contract.Value{"schema_id": contract.StringValue("HAI_GO_LAUNCH_CONTROL_V3"), "registry_sha256": contract.StringValue(hex.EncodeToString(d[:])), "observation": obs}))
}
func expected(t *testing.T, c testfixture.Case, raw []byte, obs verify.Observation) []byte {
	t.Helper()
	r, code := verify.NewRegistry(c.Registry, sha256.Sum256(c.Registry), obs)
	if code != "" && code != contract.EVerifierIdentity {
		t.Fatal(code)
	}
	p := verify.VerifyBundle(raw, r)
	b, code := verify.EncodeReport(p)
	if code != "" {
		t.Fatal(code)
	}
	return b
}
func observation(t *testing.T, c testfixture.Case) verify.Observation {
	t.Helper()
	var o verify.Observation
	if json.Unmarshal(c.Observation, &o) != nil {
		t.Fatal("fixture observation")
	}
	return o
}

func buildVerifier(t *testing.T) string {
	t.Helper()
	var pins struct {
		Go   string `json:"go_bin"`
		SHA  string `json:"go_sha256"`
		Root string `json:"goroot"`
	}
	raw, e := os.ReadFile("../../../../dist/hard-audit-v3-private/task-1-bootstrap.json")
	if e != nil || json.Unmarshal(raw, &pins) != nil {
		t.Fatal("trusted test bootstrap", e)
	}
	goRaw, e := os.ReadFile(pins.Go)
	if e != nil {
		t.Fatal(e)
	}
	d := sha256.Sum256(goRaw)
	if hex.EncodeToString(d[:]) != pins.SHA {
		t.Fatal("driver pin")
	}
	root := t.TempDir()
	for _, n := range []string{"home", "tmp", "cache", "gopath"} {
		if e := os.Mkdir(filepath.Join(root, n), 0700); e != nil {
			t.Fatal(e)
		}
	}
	binary := filepath.Join(root, "haiv-verify")
	cmd := exec.Command(pins.Go, "build", "-a", "-trimpath", "-buildvcs=false", "-buildmode=exe", "-ldflags=-buildid=", "-o", binary, ".")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GOWORK=off", "GOTOOLCHAIN=local", "GOENV=off", "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0", "GOFLAGS=", "GOEXPERIMENT=", "GOOS=darwin", "GOARCH=arm64", "GOARM64=v8.0", "GOROOT=" + pins.Root, "HOME=" + filepath.Join(root, "home"), "TMPDIR=" + filepath.Join(root, "tmp"), "GOCACHE=" + filepath.Join(root, "cache"), "GOPATH=" + filepath.Join(root, "gopath"), "GOTRACEBACK=none"}
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("actual build: %v %s", e, out)
	}
	info, e := buildinfo.ReadFile(binary)
	if e != nil || info.GoVersion != "go1.24.5" || len(info.Deps) != 0 {
		t.Fatal("candidate metadata", e)
	}
	settings := map[string]string{}
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	if settings["CGO_ENABLED"] != "0" || settings["-buildmode"] != "exe" || settings["GOOS"] != "darwin" || settings["GOARCH"] != "arm64" {
		t.Fatal(settings)
	}
	if e := os.Chmod(binary, 0500); e != nil {
		t.Fatal(e)
	}
	t.Log("actual compiled verifier Go1.24.5 CGO_ENABLED=0 darwin/arm64, not native boundary/closure proof")
	return binary
}

// Controlled child only; no inherited environment or process discovery.
func child(t *testing.T, binary string, bundle, registry, control []byte, missing int, args ...string) ([]byte, []byte, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	if missing == -1 {
		// Test-only exec wrapper closes fd0 BEFORE the actual pinned Go child
		// starts. A nil Cmd.Stdin would supply /dev/null, not close fd0.
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", `exec "$1" 0<&-`, "haiv-preclose-test", binary)
	}
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GOTRACEBACK=none", "CGO_ENABLED=0", "HAIV_REGISTRY_PATH=/NO_SUCH_TEST_SOURCE", "HAIV_REGISTRY_SHA256=PRIVATE_SENTINEL"}
	cmd.Stdin = bytes.NewReader(bundle)
	r3, w3, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	defer r3.Close()
	defer w3.Close()
	r4, w4, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	defer r4.Close()
	defer w4.Close()
	cmd.ExtraFiles = []*os.File{r3, r4}
	if missing == 3 {
		cmd.ExtraFiles[0] = nil
	}
	if missing == 4 {
		cmd.ExtraFiles = cmd.ExtraFiles[:1]
	}
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if e := cmd.Start(); e != nil {
		t.Fatal(e)
	}
	r3.Close()
	r4.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if missing != 4 {
			w4.Write(control)
		}
		w4.Close()
		if missing != 3 {
			w3.Write(registry)
		}
		w3.Close()
	}()
	e = cmd.Wait()
	<-done
	if ctx.Err() != nil {
		t.Fatal("controlled child timed out")
	}
	exit := 0
	if e != nil {
		var ee *exec.ExitError
		if !errors.As(e, &ee) {
			t.Fatal(e)
		}
		exit = ee.ExitCode()
	}
	return out.Bytes(), errOut.Bytes(), exit
}
func validateOutput(t *testing.T, out, errOut []byte, exit int) map[string]any {
	t.Helper()
	if len(errOut) != 0 || len(out) > 65536 || bytes.HasSuffix(out, []byte("\n")) {
		t.Fatalf("protocol %d %s", exit, errOut)
	}
	v, c := contract.ParseCJ2(out, contract.Limits{Bytes: 65536, Depth: 32, StringBytes: 262144})
	if c != "" || contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", v) != "" {
		t.Fatalf("report schema %s %s", c, out)
	}
	var m map[string]any
	if json.Unmarshal(out, &m) != nil || len(m) != 25 || int(m["exit_code"].(float64)) != exit {
		t.Fatal("report/OS exit")
	}
	hash := m["report_sha256"]
	delete(m, "report_sha256")
	body, e := json.Marshal(m)
	if e != nil {
		t.Fatal(e)
	}
	d := sha256.Sum256(append([]byte("HARD_AUDIT_VERIFIER_REPORT_V2\x00"), body...))
	if hash != hex.EncodeToString(d[:]) {
		t.Fatal("independent hash")
	}
	m["report_sha256"] = hash
	return m
}

func TestCLITransport(t *testing.T) {
	binary := buildVerifier(t)
	for i, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		t.Run([]string{"synthetic", "incident", "go1", "go2", "go3"}[i], func(t *testing.T) {
			out, errOut, exit := child(t, binary, c.Bundle, c.Registry, control(t, c, value(t, c.Observation)), 0)
			validateOutput(t, out, errOut, exit)
			if exit != 0 || !bytes.Equal(out, expected(t, c, c.Bundle, observation(t, c))) {
				t.Fatal("fixture output/exit")
			}
		})
	}
	c := testfixture.Synthetic()
	ctl := control(t, c, value(t, c.Observation))
	assertCanonicalReject := func(t *testing.T, raw, out, errOut []byte, exit int) {
		t.Helper()
		m := validateOutput(t, out, errOut, exit)
		// Independent rejected-domain hash of ALL actual bytes, including empty.
		d := sha256.Sum256(append([]byte("HARD_AUDIT_REJECTED_INPUT_V2\x00"), raw...))
		if exit != 2 || m["result"] != "REJECT" || m["manifest_state"] != "INVALID" || m["identity_state"] != "MATCHED" || m["admission_scope"] != "SEMANTIC_ONLY" || m["input_digest"] != hex.EncodeToString(d[:]) || !reflect.DeepEqual(m["error_codes"], []any{"E_CANONICAL"}) {
			t.Fatal("completed malformed EOF is rejection, never PASS/delivery proof", m)
		}
	}
	t.Run("genuine_empty_eof", func(t *testing.T) {
		out, errOut, exit := child(t, binary, nil, c.Registry, ctl, 0)
		assertCanonicalReject(t, nil, out, errOut, exit)
	})
	t.Run("pre_runtime_closed_fd0", func(t *testing.T) {
		// Go1.24.5 runtime.checkfds repairs absent 0..2 before main, not 3/4.
		out, errOut, exit := child(t, binary, nil, c.Registry, ctl, -1)
		assertCanonicalReject(t, nil, out, errOut, exit)
		empty, emptyErr, emptyExit := child(t, binary, nil, c.Registry, ctl, 0)
		if exit != emptyExit || !bytes.Equal(out, empty) || !bytes.Equal(errOut, emptyErr) {
			t.Fatal("stdio-only pre-runtime closure must be indistinguishable from empty EOF")
		}
	})
	t.Run("nonempty_malformed_eof", func(t *testing.T) {
		raw := append(append([]byte{}, c.Bundle...), []byte("\nPRIVATE_SENTINEL")...)
		out, errOut, exit := child(t, binary, raw, c.Registry, ctl, 0)
		assertCanonicalReject(t, raw, out, errOut, exit)
		empty := sha256.Sum256([]byte("HARD_AUDIT_REJECTED_INPUT_V2\x00"))
		if bytes.Contains(out, []byte(hex.EncodeToString(empty[:]))) || bytes.Contains(out, []byte("PRIVATE_SENTINEL")) {
			t.Fatal("nonempty input misrepresented as empty or reflected")
		}
	})
	t.Run("poststart_ebadf_no_receipt", func(t *testing.T) {
		// A read on our own write-only pipe yields genuine post-start EBADF.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		var probe [1]byte
		if n, err := w.Read(probe[:]); n != 0 || !errors.Is(err, syscall.EBADF) {
			t.Fatal("expected real EBADF", n, err)
		}
		var out, errOut bytes.Buffer
		if exit := run(w, bytes.NewReader(c.Registry), bytes.NewReader(ctl), &out, &errOut); exit != 3 || out.Len() != 0 || errOut.String() != "E_HARNESS" {
			t.Fatal("post-start read failure cannot issue a report/full digest", exit, out.String(), errOut.String())
		}
	})
	for _, fd := range []int{3, 4} {
		t.Run("missing_fd"+strconv.Itoa(fd), func(t *testing.T) {
			out, errOut, exit := child(t, binary, c.Bundle, c.Registry, ctl, fd)
			if exit != 3 || len(out) != 0 || string(errOut) != "E_HARNESS" {
				t.Fatal("missing descriptor")
			}
		})
	}
	for _, arg := range []string{"/NO_SUCH_TEST_SOURCE", "--registry=PRIVATE_SENTINEL", "3", "--help"} {
		t.Run("args_"+strconv.Itoa(len(arg)), func(t *testing.T) {
			out, errOut, exit := child(t, binary, c.Bundle, c.Registry, ctl, 0, arg)
			if exit != 3 || len(out) != 0 || string(errOut) != "E_HARNESS" {
				t.Fatal("argv source accepted")
			}
		})
	}
	t.Run("no_registry_diagnostics", func(t *testing.T) {
		for _, tt := range []struct {
			name              string
			registry, control []byte
			code              contract.Code
		}{
			{"control_LF", c.Registry, append(append([]byte{}, ctl...), '\n'), contract.ESchema},
			{"control_unknown", c.Registry, []byte(`{"registry_sha256":"PRIVATE_SENTINEL"}`), contract.ESchema},
			{"registry_LF", append(append([]byte{}, c.Registry...), '\n'), ctl, contract.ESchema},
			{"registry_digest", testfixture.Incident().Registry, ctl, contract.EDigest},
		} {
			t.Run(tt.name, func(t *testing.T) {
				out, errOut, exit := child(t, binary, c.Bundle, tt.registry, tt.control, 0)
				m := validateOutput(t, out, errOut, exit)
				d := contract.RejectedDigest(c.Bundle)
				if exit != 2 || m["registry_sha256"] != nil || m["manifest_state"] != "MISSING" || m["input_digest"] != hex.EncodeToString(d[:]) || !reflect.DeepEqual(m["error_codes"], []any{string(tt.code)}) {
					t.Fatal(m)
				}
			})
		}
	})
	t.Run("raw_observation", func(t *testing.T) {
		for _, key := range []string{"null", "empty", "missing_cgo", "null_cgo", "bool_cgo", "string_cgo", "one_cgo", "missing_hash", "invalid_hash", "version", "extra"} {
			t.Run(key, func(t *testing.T) {
				o, _ := value(t, c.Observation).Object()
				state := "MISMATCHED"
				switch key {
				case "missing_cgo":
					delete(o, "cgo_enabled")
				case "null_cgo":
					o["cgo_enabled"] = contract.NullValue()
				case "bool_cgo":
					o["cgo_enabled"] = contract.BoolValue(false)
				case "string_cgo":
					o["cgo_enabled"] = contract.StringValue("0")
				case "one_cgo":
					o["cgo_enabled"] = contract.UintValue(1)
				case "missing_hash":
					delete(o, "verifier_source_sha256")
				case "invalid_hash":
					o["verifier_source_sha256"] = contract.StringValue("PRIVATE_SENTINEL")
				case "version":
					o["go_version"] = contract.StringValue("go1.24.6")
				case "extra":
					o["extra"] = contract.NullValue()
				case "empty":
					o = map[string]contract.Value{}
				}
				obs := contract.ObjectValue(o)
				if key == "null" {
					obs = contract.NullValue()
					state = "MISSING"
				}
				out, errOut, exit := child(t, binary, c.Bundle, c.Registry, control(t, c, obs), 0)
				m := validateOutput(t, out, errOut, exit)
				var matched map[string]any
				json.Unmarshal(expected(t, c, c.Bundle, observation(t, c)), &matched)
				if exit != 2 || m["identity_state"] != state || m["registry_sha256"] != matched["registry_sha256"] || m["input_digest"] != matched["input_digest"] || m["manifest_sha256"] != matched["manifest_sha256"] || !reflect.DeepEqual(m["checks"], matched["checks"]) || !reflect.DeepEqual(m["error_codes"], []any{"E_VERIFIER_IDENTITY"}) || bytes.Contains(out, []byte("PRIVATE_SENTINEL")) {
					t.Fatal("observation changed trusted semantics", m)
				}
			})
		}
	})
	t.Run("bounds_full_digest", func(t *testing.T) {
		for _, n := range []int{contract.WireMax - 1, contract.WireMax, contract.WireMax + 1, contract.WireMax + 5000} {
			t.Run(strconv.Itoa(n), func(t *testing.T) {
				raw := bytes.Repeat([]byte("x"), n)
				copy(raw[len(raw)-16:], []byte("SUFFIX_SENTINEL!"))
				for _, obs := range []verify.Observation{observation(t, c), {}} {
					ov := value(t, c.Observation)
					if obs == (verify.Observation{}) {
						ov = contract.NullValue()
					}
					out, errOut, exit := child(t, binary, raw, c.Registry, control(t, c, ov), 0)
					validateOutput(t, out, errOut, exit)
					if exit != 2 || !bytes.Equal(out, expected(t, c, raw, obs)) || bytes.Contains(out, []byte("SUFFIX_SENTINEL")) {
						t.Fatal("stream differs from byte API")
					}
				}
			})
		}
	})
	t.Run("identity_byte_equivalence", func(t *testing.T) {
		for _, raw := range [][]byte{c.Bundle, append(append([]byte{}, c.Bundle...), '\n')} {
			for _, obs := range []verify.Observation{{}, observation(t, c)} {
				ov := contract.NullValue()
				if obs != (verify.Observation{}) {
					obs.GoVersion = "go1.24.6"
					o, _ := value(t, c.Observation).Object()
					o["go_version"] = contract.StringValue(obs.GoVersion)
					ov = contract.ObjectValue(o)
				}
				out, errOut, exit := child(t, binary, raw, c.Registry, control(t, c, ov), 0)
				validateOutput(t, out, errOut, exit)
				if exit != 2 || !bytes.Equal(out, expected(t, c, raw, obs)) {
					t.Fatal("observation changed byte/FD equality")
				}
			}
		}
	})
	t.Run("submitted_anchors_and_path_are_data", func(t *testing.T) {
		o, _ := value(t, c.Bundle).Object()
		o["registry"] = value(t, c.Registry)
		for _, raw := range [][]byte{encode(t, contract.ObjectValue(o)), []byte("/NO_SUCH_TEST_SOURCE")} {
			out, errOut, exit := child(t, binary, raw, c.Registry, ctl, 0)
			m := validateOutput(t, out, errOut, exit)
			if exit != 2 || m["manifest_state"] != "INVALID" || m["registry_sha256"] == nil {
				t.Fatal("stdin authority/path lookup", m)
			}
		}
	})
	t.Run("control_registry_bounds", func(t *testing.T) {
		for _, size := range []int{65535, 65536, 65537, 70536, 1048575, 1048576, 1048577, 1053576} {
			t.Run(strconv.Itoa(size), func(t *testing.T) {
				reg, ctrl := c.Registry, ctl
				if size < 100000 {
					ctrl = bytes.Repeat([]byte("x"), size)
				} else {
					reg = bytes.Repeat([]byte("x"), size)
				}
				out, errOut, exit := child(t, binary, c.Bundle, reg, ctrl, 0)
				m := validateOutput(t, out, errOut, exit)
				want := "E_SCHEMA"
				if size > 65536 && size < 100000 || size > 1048576 {
					want = "E_BOUNDS"
				}
				if exit != 2 || !reflect.DeepEqual(m["error_codes"], []any{want}) || m["registry_sha256"] != nil {
					t.Fatal(m)
				}
			})
		}
	})
	t.Run("read_failure_no_receipt", func(t *testing.T) {
		for _, where := range []int{0, 3, 4} {
			b, r, cIn := io.Reader(bytes.NewReader(c.Bundle)), io.Reader(bytes.NewReader(c.Registry)), io.Reader(bytes.NewReader(ctl))
			broken := &failureReader{}
			switch where {
			case 0:
				b = broken
			case 3:
				r = broken
			case 4:
				cIn = broken
			}
			var out, errOut bytes.Buffer
			exit := run(b, r, cIn, &out, &errOut)
			if exit != 3 || out.Len() != 0 || errOut.String() != "E_HARNESS" {
				t.Fatal("incomplete receipt")
			}
		}
	})
	t.Run("control_before_registry", func(t *testing.T) {
		// A Registry reader refuses reads until control has reached EOF.
		ctrl := &eofReader{Reader: bytes.NewReader(ctl)}
		reg := &orderedReader{Reader: bytes.NewReader(c.Registry), control: ctrl}
		var out, errOut bytes.Buffer
		if run(bytes.NewReader(c.Bundle), reg, ctrl, &out, &errOut) != 0 || !ctrl.eof || errOut.Len() != 0 {
			t.Fatal("protocol order")
		}
	})
	t.Run("bounded_memory_full_stream", func(t *testing.T) {
		reader := &generatedReader{remaining: 64 << 20}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		s, code := streamInput(reader)
		runtime.ReadMemStats(&after)
		if code != "" || !s.complete || !s.over || len(s.retained) != contract.WireMax+1 || cap(s.retained) != contract.WireMax+1 || reader.maxRead > 65536 || after.TotalAlloc-before.TotalAlloc > 8<<20 {
			t.Fatal("growing retention", code, len(s.retained), cap(s.retained), after.TotalAlloc-before.TotalAlloc)
		}
		h := sha256.New()
		h.Write([]byte("HARD_AUDIT_REJECTED_INPUT_V2\x00"))
		io.Copy(h, &generatedReader{remaining: 64 << 20})
		if !bytes.Equal(h.Sum(nil), s.fullRejectedDigest[:]) {
			t.Fatal("full incremental hash")
		}
		failed, code := streamInput(&failureReader{})
		if code != contract.EHarness || failed.complete || failed.fullRejectedDigest != (contract.Digest{}) || len(failed.retained) != 0 {
			t.Fatal("incomplete digest exposed")
		}
	})
	t.Run("timeout_no_receipt_no_files", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary)
		cmd.Env = []string{"GOTRACEBACK=none"}
		scratch := t.TempDir()
		cmd.Dir = scratch
		reg, e := os.CreateTemp(t.TempDir(), "registry")
		if e != nil {
			t.Fatal(e)
		}
		defer reg.Close()
		reg.Write(c.Registry)
		reg.Seek(0, 0)
		ctrl, e := os.CreateTemp(t.TempDir(), "control")
		if e != nil {
			t.Fatal(e)
		}
		defer ctrl.Close()
		ctrl.Write(ctl)
		ctrl.Seek(0, 0)
		cmd.ExtraFiles = []*os.File{reg, ctrl}
		cmd.Stdin = &generatedReader{endless: true}
		var out, errOut bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errOut
		if e := cmd.Run(); e == nil || ctx.Err() != context.DeadlineExceeded || out.Len() != 0 || errOut.Len() != 0 {
			t.Fatal("endless stream produced receipt", e, out.Len(), errOut.String())
		}
		files, e := os.ReadDir(scratch)
		if e != nil || len(files) != 0 {
			t.Fatal("candidate file effects", e)
		}
	})
	t.Run("raw_float_control_cannot_pin", func(t *testing.T) {
		bad := bytes.Replace(ctl, []byte(`"cgo_enabled":0`), []byte(`"cgo_enabled":0.0`), 1)
		out, errOut, exit := child(t, binary, c.Bundle, c.Registry, bad, 0)
		m := validateOutput(t, out, errOut, exit)
		if exit != 2 || m["registry_sha256"] != nil || m["identity_state"] != "MISSING" || !reflect.DeepEqual(m["error_codes"], []any{"E_SCHEMA"}) {
			t.Fatal("non-CJ2 control authenticated", m)
		}
	})
	t.Run("all_observation_presence_types", func(t *testing.T) {
		original, _ := value(t, c.Observation).Object()
		for key := range original {
			t.Run(key, func(t *testing.T) {
				for _, wrong := range []contract.Value{contract.NullValue(), contract.BoolValue(false), contract.ArrayValue(nil)} {
					o, _ := value(t, c.Observation).Object()
					o[key] = wrong
					out, errOut, exit := child(t, binary, c.Bundle, c.Registry, control(t, c, contract.ObjectValue(o)), 0)
					m := validateOutput(t, out, errOut, exit)
					if exit != 2 || m["registry_sha256"] == nil || m["identity_state"] != "MISMATCHED" || m["manifest_state"] != "VALID" {
						t.Fatal("wrong raw type", key, m)
					}
				}
				o, _ := value(t, c.Observation).Object()
				delete(o, key)
				out, errOut, exit := child(t, binary, c.Bundle, c.Registry, control(t, c, contract.ObjectValue(o)), 0)
				m := validateOutput(t, out, errOut, exit)
				if exit != 2 || m["registry_sha256"] == nil || m["identity_state"] != "MISMATCHED" {
					t.Fatal("missing raw field", key, m)
				}
			})
		}
	})
}

type generatedReader struct {
	remaining int
	endless   bool
	maxRead   int
}

func (r *generatedReader) Read(b []byte) (int, error) {
	if len(b) > r.maxRead {
		r.maxRead = len(b)
	}
	if !r.endless && r.remaining == 0 {
		return 0, io.EOF
	}
	n := len(b)
	if !r.endless && n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		b[i] = 'x'
	}
	if !r.endless {
		r.remaining -= n
	}
	return n, nil
}

type failureReader struct{ sent bool }

func (r *failureReader) Read(b []byte) (int, error) {
	if !r.sent {
		r.sent = true
		copy(b, "PRIVATE_SENTINEL")
		return 16, errors.New("PRIVATE_READER_ERROR")
	}
	return 0, io.EOF
}

type eofReader struct {
	io.Reader
	eof bool
}

func (r *eofReader) Read(b []byte) (int, error) {
	n, e := r.Reader.Read(b)
	if e == io.EOF {
		r.eof = true
	}
	return n, e
}

type orderedReader struct {
	io.Reader
	control *eofReader
}

func (r *orderedReader) Read(b []byte) (int, error) {
	if !r.control.eof {
		return 0, errors.New("wrong order")
	}
	return r.Reader.Read(b)
}
