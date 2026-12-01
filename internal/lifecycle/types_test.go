package lifecycle_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/lifecycle"
)

const (
	forceID = "11111111111111111111111111111111"
	stopID  = "22222222222222222222222222222222"
)

func wireFixture(t *testing.T, name string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle", "wire", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func requireWireCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", code)
	}
	var wire *lifecycle.WireError
	if !errors.As(err, &wire) || wire.Code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func TestLifecycleWireStrict(t *testing.T) {
	t.Run("revision is a lossless canonical u64 string", func(t *testing.T) {
		r, err := lifecycle.ParseRevision("9007199254740993")
		if err != nil || r.String() != "9007199254740993" {
			t.Fatalf("revision lost: %v %q", err, r.String())
		}
		for _, bad := range []string{"", "01", "00", "+1", "-1", "1.0", " 1", "1 ", "18446744073709551616"} {
			if _, err := lifecycle.ParseRevision(bad); err == nil {
				t.Fatalf("accepted non-canonical revision %q", bad)
			}
		}
	})

	t.Run("operation IDs are 32 lowercase hex", func(t *testing.T) {
		if _, err := lifecycle.ParseOperationID(forceID); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"", "1111", strings.Repeat("A", 32), strings.Repeat("g", 32), strings.Repeat("1", 31), strings.Repeat("1", 33)} {
			if _, err := lifecycle.ParseOperationID(bad); err == nil {
				t.Fatalf("accepted invalid operation ID %q", bad)
			}
		}
		seen := map[lifecycle.OperationID]bool{}
		for i := 0; i < 8; i++ {
			id, err := lifecycle.NewOperationID()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lifecycle.ParseOperationID(id.String()); err != nil || seen[id] {
				t.Fatalf("generated unusable ID %q: %v", id, err)
			}
			seen[id] = true
		}
	})

	t.Run("request with big revision", func(t *testing.T) {
		req, err := lifecycle.DecodeRequest(wireFixture(t, "force-stop-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		if req.ExpectedRevision == nil || req.ExpectedRevision.String() != "9007199254740993" {
			t.Fatalf("revision lost: %+v", req.ExpectedRevision)
		}
	})

	t.Run("reply with big accepted revision", func(t *testing.T) {
		reply, err := lifecycle.DecodeReply(wireFixture(t, "force-stop-accepted.json"))
		if err != nil {
			t.Fatal(err)
		}
		accepted, ok := reply.Result.(*lifecycle.CommandAccepted)
		if !ok || accepted.AcceptedRevision.String() != "9007199254740994" {
			t.Fatalf("accepted revision lost: %#v", reply.Result)
		}
	})

	t.Run("duplicate unknown trailing and oversized frames are rejected", func(t *testing.T) {
		base := `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"9007199254740993","expected_core":{"pid":123,"started_at":1700000000000},"payload":{"stop_operation_id":"` + stopID + `"}}`
		cases := map[string][]byte{
			"duplicate root":   []byte(`{"v":1,"v":1,"id":"` + forceID + `","method":"hello","payload":{}}`),
			"duplicate nested": []byte(`{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":1,"pid":1,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `"}}`),
			"unknown root":     []byte(`{"v":1,"id":"` + forceID + `","method":"hello","payload":{},"extra":true}`),
			"unknown payload":  []byte(`{"v":1,"id":"` + forceID + `","method":"hello","payload":{"extra":true}}`),
			"trailing value":   append([]byte(base), []byte(`{}`)...),
			"oversized":        []byte(`{"v":1,"id":"` + forceID + `","method":"hello","payload":{},"padding":"` + strings.Repeat("x", lifecycle.MaxFrameBytes) + `"}`),
			"invalid utf8":     append([]byte(`{"v":1,"id":"`+forceID+`","method":"hello","payload":{"x":"`), 0xff, '"', '}', '}'),
		}
		for name, raw := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := lifecycle.DecodeRequest(raw)
				requireWireCode(t, err, lifecycle.CodeInvalidRequest)
			})
		}
	})
}

func TestLifecycleWireReadAndReservationRequests(t *testing.T) {
	hello, err := lifecycle.DecodeRequest(wireFixture(t, "hello-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := hello.Payload.(*lifecycle.HelloPayload); !ok {
		t.Fatalf("hello payload %T", hello.Payload)
	}
	reply, err := lifecycle.DecodeReply(wireFixture(t, "hello-response.json"))
	if err != nil {
		t.Fatal(err)
	}
	helloResult := reply.Result.(*lifecycle.HelloResult)
	if !strings.Contains(strings.Join(helloResult.Capabilities, ","), lifecycle.CapabilityForceStop) {
		t.Fatalf("hello capabilities %v", helloResult.Capabilities)
	}
	legacy, err := lifecycle.DecodeReply(wireFixture(t, "legacy-hello-response.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, capability := range legacy.Result.(*lifecycle.HelloResult).Capabilities {
		if capability == lifecycle.CapabilityForceStop {
			t.Fatal("legacy manager advertised force_stop")
		}
	}

	status, err := lifecycle.DecodeRequest(wireFixture(t, "status-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := status.Payload.(*lifecycle.StatusPayload); !ok {
		t.Fatalf("status payload %T", status.Payload)
	}

	reservation, err := lifecycle.DecodeRequest(wireFixture(t, "reservation-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	schedule, ok := reservation.Payload.(*lifecycle.ScheduleIdleRestartPayload)
	if !ok || schedule.CandidateID != "candidate-1" || schedule.ReplaceOperationID != nil {
		t.Fatalf("reservation payload %#v", reservation.Payload)
	}
	cancel, err := lifecycle.DecodeRequest(wireFixture(t, "cancel-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	cancelPayload, ok := cancel.Payload.(*lifecycle.CancelIdleRestartPayload)
	if !ok || cancelPayload.OperationID.String() != "44444444444444444444444444444444" {
		t.Fatalf("cancel payload %#v", cancel.Payload)
	}
	for _, fixture := range []string{"reservation-response.json", "cancel-response.json"} {
		reply, err := lifecycle.DecodeReply(wireFixture(t, fixture))
		if err != nil {
			t.Fatal(fixture, err)
		}
		if _, ok := reply.Result.(*lifecycle.CommandAccepted); !ok {
			t.Fatalf("%s result %T", fixture, reply.Result)
		}
	}
}

func TestLifecycleWireMethodPayloads(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		kind any
	}{
		{"prepare", `{"v":1,"id":"80000000000000000000000000000001","method":"prepare_candidate","expected_revision":"1","payload":{"source_app":"/Applications/Sluice.app"}}`, &lifecycle.PrepareCandidatePayload{}},
		{"start", `{"v":1,"id":"80000000000000000000000000000002","method":"start","expected_revision":"1","payload":{"candidate_id":"candidate-1"}}`, &lifecycle.StartPayload{}},
		{"stop", `{"v":1,"id":"80000000000000000000000000000003","method":"stop","expected_revision":"1","payload":{"confirmed_inflight":true}}`, &lifecycle.StopPayload{}},
		{"restart", `{"v":1,"id":"80000000000000000000000000000004","method":"restart_now","expected_revision":"1","payload":{"candidate_id":"candidate-1","confirmed_inflight":true}}`, &lifecycle.RestartNowPayload{}},
		{"schedule replace", `{"v":1,"id":"80000000000000000000000000000005","method":"schedule_idle_restart","expected_revision":"1","payload":{"candidate_id":"candidate-1","replace_operation_id":"` + forceID + `"}}`, &lifecycle.ScheduleIdleRestartPayload{}},
		{"policy", `{"v":1,"id":"80000000000000000000000000000006","method":"set_auto_policy","expected_revision":"1","payload":{"enabled":true}}`, &lifecycle.SetAutoPolicyPayload{}},
		{"handoff", `{"v":1,"id":"80000000000000000000000000000007","method":"handoff_manager","expected_revision":"1","payload":{"candidate_id":"candidate-1"}}`, &lifecycle.HandoffManagerPayload{}},
		{"configure", `{"v":1,"id":"80000000000000000000000000000008","method":"configure_target","expected_revision":"1","payload":{"config_path":"/tmp/router.toml","state_dir":"/tmp/state","source":"custom","candidate_id":"candidate-1"}}`, &lifecycle.ConfigureTargetPayload{}},
		{"tool", `{"v":1,"id":"80000000000000000000000000000009","method":"run_tool","expected_revision":"1","payload":{"kind":"init","candidate_id":"candidate-1"}}`, &lifecycle.RunToolPayload{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request, err := lifecycle.DecodeRequest([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := request.Payload, tc.kind; fmt.Sprintf("%T", got) != fmt.Sprintf("%T", want) {
				t.Fatalf("payload %T want %T", got, want)
			}
		})
	}
}

func TestLifecycleWireRequestRoundTrip(t *testing.T) {
	revision := lifecycle.Revision(9007199254740993)
	core := lifecycle.Identity{PID: 123, StartedAt: 1700000000000}
	id := func(last byte) lifecycle.OperationID {
		t.Helper()
		parsed, err := lifecycle.ParseOperationID("9000000000000000000000000000000" + string(last))
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	mutation := func(last byte, method string, payload lifecycle.Payload) lifecycle.Request {
		return lifecycle.Request{V: 1, ID: id(last), Method: method, ExpectedRevision: &revision, Payload: payload}
	}
	schedule := lifecycle.ScheduleIdleRestartPayload{CandidateID: "candidate-1"}
	replace := id('9')
	scheduleWithReplace := schedule
	scheduleWithReplace.ReplaceOperationID = &replace
	cases := []struct {
		name      string
		request   lifecycle.Request
		absentKey string
	}{
		{"hello", lifecycle.Request{V: 1, ID: id('1'), Method: lifecycle.MethodHello, Payload: &lifecycle.HelloPayload{}}, ""},
		{"status", lifecycle.Request{V: 1, ID: id('2'), Method: lifecycle.MethodStatus, Payload: &lifecycle.StatusPayload{}}, ""},
		{"prepare", mutation('3', lifecycle.MethodPrepareCandidate, &lifecycle.PrepareCandidatePayload{SourceApp: "/Applications/Sluice.app"}), ""},
		{"start", mutation('4', lifecycle.MethodStart, &lifecycle.StartPayload{CandidateID: "candidate-1"}), ""},
		{"stop", mutation('5', lifecycle.MethodStop, &lifecycle.StopPayload{ConfirmedInflight: true}), ""},
		{"force", lifecycle.Request{V: 1, ID: id('6'), Method: lifecycle.MethodForceStop, ExpectedRevision: &revision, ExpectedCore: &core, Payload: &lifecycle.ForceStopPayload{StopOperationID: stopID}}, ""},
		{"restart", mutation('7', lifecycle.MethodRestartNow, &lifecycle.RestartNowPayload{CandidateID: "candidate-1", ConfirmedInflight: true}), ""},
		{"schedule", mutation('8', lifecycle.MethodScheduleIdleRestart, &schedule), "replace_operation_id"},
		{"schedule replace", mutation('9', lifecycle.MethodScheduleIdleRestart, &scheduleWithReplace), ""},
		{"cancel", mutation('a', lifecycle.MethodCancelIdleRestart, &lifecycle.CancelIdleRestartPayload{OperationID: stopID}), ""},
		{"policy", mutation('b', lifecycle.MethodSetAutoPolicy, &lifecycle.SetAutoPolicyPayload{Enabled: true}), ""},
		{"handoff", mutation('c', lifecycle.MethodHandoffManager, &lifecycle.HandoffManagerPayload{CandidateID: "candidate-1"}), ""},
		{"configure", mutation('d', lifecycle.MethodConfigureTarget, &lifecycle.ConfigureTargetPayload{ConfigPath: "/tmp/router.toml", StateDir: "/tmp/state", Source: "custom", CandidateID: "candidate-1"}), ""},
		{"tool", mutation('e', lifecycle.MethodRunTool, &lifecycle.RunToolPayload{Kind: "migrate", CandidateID: "candidate-1"}), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := lifecycle.DecodeRequest(raw)
			if err != nil {
				t.Fatalf("round trip rejected: %v\n%s", err, raw)
			}
			if !reflect.DeepEqual(decoded, tc.request) {
				t.Fatalf("round trip changed request:\n%#v\n%#v", decoded, tc.request)
			}
			if tc.absentKey != "" {
				var doc map[string]any
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatal(err)
				}
				payload := doc["payload"].(map[string]any)
				if _, ok := payload[tc.absentKey]; ok {
					t.Fatalf("optional %s should be omitted: %s", tc.absentKey, raw)
				}
			}
		})
	}
}

func TestLifecycleCoreContracts(t *testing.T) {
	build := lifecycle.Build{
		Version:      "0.1.0",
		Commit:       strings.Repeat("a", 40),
		CodeSHA256:   strings.Repeat("b", 64),
		BinarySHA256: strings.Repeat("c", 64),
		BuildID:      strings.Repeat("a", 40) + "-" + strings.Repeat("c", 64),
	}
	formats := lifecycle.FormatSet{
		ConfigTOML:            "toml-v5",
		RouterJSON:            "router-json-v1",
		Credentials:           "accounts-v1+router-auth-v1",
		SessionBinding:        "configured-session-bindings-v1",
		MigrationLedgerSHA256: "d2090c3cc797c5d05f443fd3a11e30c0bbfbeb2772a1dc5bbdc161482e9e6ba4",
	}
	contract := lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1}
	operation := lifecycle.OperationID(forceID)
	gate := lifecycle.GateView{
		Phase:                lifecycle.PhaseAwaitingActivation,
		Ready:                false,
		ActiveRequests:       2,
		ActiveMutations:      1,
		PendingCompletions:   3,
		IdleMS:               34999,
		OperationID:          &operation,
		ActivatedOperationID: nil,
	}
	core := lifecycle.CoreLifecycle{
		Protocol:          lifecycle.CoreProtocolVersion,
		Identity:          lifecycle.Identity{PID: 123, StartedAt: 1700000000000},
		Build:             build,
		Formats:           formats,
		ControlContract:   contract,
		LaunchFingerprint: "sha256:launch",
		GateView:          gate,
		Capabilities:      []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate, lifecycle.CapabilityForceStop},
	}
	if lifecycle.Data != "data" || lifecycle.Mutation != "mutation" ||
		lifecycle.PhaseRunning != "running" || lifecycle.PhaseDraining != "draining" ||
		lifecycle.PhaseAwaitingActivation != "awaiting_activation" {
		t.Fatal("lifecycle enum values drifted")
	}
	raw, err := json.Marshal(core)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"protocol", "identity", "build", "formats", "control_contract", "launch_fingerprint", "phase", "ready", "active_requests", "active_mutations", "pending_completions", "idle_ms", "operation_id", "activated_operation_id", "capabilities"} {
		if _, ok := object[key]; !ok {
			t.Fatalf("missing flattened CoreLifecycle key %q: %s", key, raw)
		}
	}
	if _, ok := object["GateView"]; ok {
		t.Fatal("GateView was nested instead of flattened")
	}
	var decoded lifecycle.CoreLifecycle
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, core) {
		t.Fatalf("CoreLifecycle round trip changed:\n%#v\n%#v", decoded, core)
	}
	if decoded.Phase != lifecycle.PhaseAwaitingActivation || decoded.ActiveRequests != 2 || decoded.IdleMS != 34999 {
		t.Fatalf("flattened gate view lost: %#v", decoded.GateView)
	}

	state := lifecycle.PersistenceState{Pending: 4, Degraded: true}
	startup := lifecycle.Startup{AwaitActivation: operation, LaunchFingerprint: "sha256:launch"}
	stopRequest := lifecycle.StopIfIdleRequest{OperationID: operation, MinIdleSeconds: 30, LaunchFingerprint: "sha256:launch"}
	stopResult := lifecycle.StopResult{State: lifecycle.StopStateSubmitted, OperationID: operation}
	receipt := lifecycle.ExitReceipt{
		Version:           1,
		OperationID:       operation,
		Identity:          core.Identity,
		Build:             build,
		LaunchFingerprint: "sha256:launch",
		Mode:              lifecycle.ExitModeMaintenance,
		Clean:             true,
	}
	contracts := map[string]struct {
		value any
		keys  []string
	}{
		"state":        {state, []string{"pending", "degraded"}},
		"startup":      {startup, []string{"await_activation", "launch_fingerprint"}},
		"gate":         {gate, []string{"phase", "ready", "active_requests", "active_mutations", "pending_completions", "idle_ms", "operation_id", "activated_operation_id"}},
		"stop request": {stopRequest, []string{"operation_id", "min_idle_seconds", "launch_fingerprint"}},
		"stop result":  {stopResult, []string{"state", "operation_id"}},
		"receipt":      {receipt, []string{"version", "operation_id", "identity", "build", "launch_fingerprint", "mode", "clean"}},
	}
	for name, contract := range contracts {
		raw, err := json.Marshal(contract.value)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			t.Fatal(err)
		}
		for _, key := range contract.keys {
			if _, ok := object[key]; !ok {
				t.Fatalf("%s missing key %q: %s", name, key, raw)
			}
		}
		target := reflect.New(reflect.TypeOf(contract.value))
		if err := json.Unmarshal(raw, target.Interface()); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
		if got := target.Elem().Interface(); !reflect.DeepEqual(got, contract.value) {
			t.Fatalf("%s round trip changed:\n%#v\n%#v", name, got, contract.value)
		}
	}
}

func TestLifecycleStatusNullablePresence(t *testing.T) {
	decode := func(t *testing.T, doc map[string]any) (lifecycle.Reply, error) {
		t.Helper()
		return lifecycle.DecodeReply(marshal(t, doc))
	}
	statusOf := func(t *testing.T, doc map[string]any) map[string]any {
		t.Helper()
		return doc["result"].(map[string]any)["status"].(map[string]any)
	}

	t.Run("manual_stop must be present and may be null", func(t *testing.T) {
		missing := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
		delete(statusOf(t, missing), "manual_stop")
		if _, err := decode(t, missing); err == nil {
			t.Fatal("missing manual_stop accepted")
		}
		explicitNull := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
		statusOf(t, explicitNull)["manual_stop"] = nil
		reply, err := decode(t, explicitNull)
		if err != nil {
			t.Fatal(err)
		}
		if reply.Result.(*lifecycle.StatusResult).Status.ManualStop != nil {
			t.Fatal("explicit null manual_stop became non-null")
		}
	})

	t.Run("stop_elapsed_ms must be present and may be null", func(t *testing.T) {
		missing := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
		manual := statusOf(t, missing)["manual_stop"].(map[string]any)
		delete(manual, "stop_elapsed_ms")
		if _, err := decode(t, missing); err == nil {
			t.Fatal("missing stop_elapsed_ms accepted")
		}
		explicitNull := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
		statusOf(t, explicitNull)["manual_stop"].(map[string]any)["stop_elapsed_ms"] = nil
		reply, err := decode(t, explicitNull)
		if err != nil {
			t.Fatal(err)
		}
		stop := reply.Result.(*lifecycle.StatusResult).Status.ManualStop
		if stop == nil || stop.StopElapsedMS != nil {
			t.Fatalf("explicit null elapsed = %+v", stop)
		}
	})

	t.Run("other nullable status fields require their keys", func(t *testing.T) {
		for _, field := range []string{"launch_target", "candidate", "job"} {
			t.Run(field, func(t *testing.T) {
				missing := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
				delete(statusOf(t, missing), field)
				if _, err := decode(t, missing); err == nil {
					t.Fatalf("missing %s accepted", field)
				}
				explicitNull := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
				statusOf(t, explicitNull)[field] = nil
				if _, err := decode(t, explicitNull); err != nil {
					t.Fatalf("explicit null %s rejected: %v", field, err)
				}
			})
		}
	})

	t.Run("core identity and build keys require presence", func(t *testing.T) {
		base := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
		statusOf(t, base)["core"] = map[string]any{"state": "unverified", "identity": nil, "build": nil}
		for _, field := range []string{"identity", "build"} {
			t.Run(field, func(t *testing.T) {
				missing := deepCopyMap(t, base)
				delete(statusOf(t, missing)["core"].(map[string]any), field)
				if _, err := decode(t, missing); err == nil {
					t.Fatalf("missing core %s accepted", field)
				}
				explicitNull := deepCopyMap(t, base)
				statusOf(t, explicitNull)["core"].(map[string]any)[field] = nil
				if _, err := decode(t, explicitNull); err != nil {
					t.Fatalf("explicit null core %s rejected: %v", field, err)
				}
			})
		}
	})

	t.Run("job result_code requires presence", func(t *testing.T) {
		base := deepCopyMap(t, decodeMap(t, wireFixture(t, "status-manual-stop.json")))
		statusOf(t, base)["job"] = map[string]any{"operation_id": forceID, "kind": "idle_restart", "state": "waiting_idle", "result_code": nil}
		missing := deepCopyMap(t, base)
		delete(statusOf(t, missing)["job"].(map[string]any), "result_code")
		if _, err := decode(t, missing); err == nil {
			t.Fatal("missing result_code accepted")
		}
		if _, err := decode(t, base); err != nil {
			t.Fatalf("explicit null result_code rejected: %v", err)
		}
	})

	t.Run("revision conflict snapshot uses the same required nullable fields", func(t *testing.T) {
		base := decodeMap(t, wireFixture(t, "revision-conflict.json"))
		current := func(doc map[string]any) map[string]any {
			return doc["error"].(map[string]any)["current_status"].(map[string]any)
		}
		missing := deepCopyMap(t, base)
		delete(current(missing), "manual_stop")
		if _, err := decode(t, missing); err == nil {
			t.Fatal("conflict accepted missing manual_stop")
		}
		explicitNull := deepCopyMap(t, base)
		current(explicitNull)["manual_stop"] = nil
		if _, err := decode(t, explicitNull); err != nil {
			t.Fatalf("conflict rejected explicit null manual_stop: %v", err)
		}
		missingElapsed := deepCopyMap(t, base)
		delete(current(missingElapsed)["manual_stop"].(map[string]any), "stop_elapsed_ms")
		if _, err := decode(t, missingElapsed); err == nil {
			t.Fatal("conflict accepted missing stop_elapsed_ms")
		}
	})
}

func TestLifecycleWireForceStop(t *testing.T) {
	t.Run("request binds a new force ID to a distinct manual stop ID", func(t *testing.T) {
		req, err := lifecycle.DecodeRequest(wireFixture(t, "force-stop-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		payload, ok := req.Payload.(*lifecycle.ForceStopPayload)
		if !ok {
			t.Fatalf("payload type %T", req.Payload)
		}
		if req.V != 1 || req.ID.String() != forceID || req.Method != lifecycle.MethodForceStop {
			t.Fatalf("request identity %+v", req)
		}
		if req.ExpectedRevision == nil || req.ExpectedRevision.String() != "9007199254740993" {
			t.Fatalf("expected revision %+v", req.ExpectedRevision)
		}
		if req.ExpectedCore == nil || req.ExpectedCore.PID != 123 || req.ExpectedCore.StartedAt != 1700000000000 {
			t.Fatalf("expected core %+v", req.ExpectedCore)
		}
		if payload.StopOperationID.String() != stopID || payload.StopOperationID == req.ID {
			t.Fatalf("stop binding %+v", payload)
		}
	})

	t.Run("accepted acknowledges intent only", func(t *testing.T) {
		reply, err := lifecycle.DecodeReply(wireFixture(t, "force-stop-accepted.json"))
		if err != nil {
			t.Fatal(err)
		}
		if reply.Error != nil {
			t.Fatal("unexpected error")
		}
		accepted, ok := reply.Result.(*lifecycle.CommandAccepted)
		if !ok || accepted.Kind != lifecycle.ResultKindAccepted || accepted.OperationID.String() != forceID || accepted.AcceptedRevision.String() != "9007199254740994" {
			t.Fatalf("accepted %#v", reply.Result)
		}
	})

	t.Run("manual stop eligibility and elapsed fixtures", func(t *testing.T) {
		cases := []struct {
			name         string
			elapsed      *uint64
			forceKind    string
			forceCode    string
			revision     string
			command      string
			commandState string
		}{
			{"status-manual-stop.json", ptr(uint64(35000)), lifecycle.ForceEligible, "", "9007199254740993", "", ""},
			{"status-force-early.json", ptr(uint64(34999)), lifecycle.ForceBlocked, lifecycle.CodeCoreForceEarly, "9007199254740994", "", ""},
			{"status-force-restart-lost.json", nil, lifecycle.ForceBlocked, lifecycle.CodeCoreNotOwned, "9007199254740995", lifecycle.ResultCoreForceOutcomeUnknown, lifecycle.CommandFailed},
			{"status-force-io-blocked.json", ptr(uint64(40000)), lifecycle.ForceBlocked, lifecycle.CodeIO, "9007199254740996", lifecycle.CodeIO, lifecycle.CommandFailed},
			{"status-force-revalidated-eligible.json", ptr(uint64(45000)), lifecycle.ForceEligible, "", "9007199254740997", lifecycle.CodeIO, lifecycle.CommandFailed},
			{"status-force-sent-blocked.json", ptr(uint64(50000)), lifecycle.ForceBlocked, lifecycle.CodeCoreForceAlreadyRequested, "9007199254740998", lifecycle.ResultCoreForceSent, lifecycle.CommandCompleted},
			{"status-force-unknown-blocked.json", ptr(uint64(50000)), lifecycle.ForceBlocked, lifecycle.CodeCoreForceAlreadyRequested, "9007199254740999", lifecycle.ResultCoreForceOutcomeUnknown, lifecycle.CommandFailed},
		}
		var prior lifecycle.Revision
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				reply, err := lifecycle.DecodeReply(wireFixture(t, tc.name))
				if err != nil {
					t.Fatal(err)
				}
				result, ok := reply.Result.(*lifecycle.StatusResult)
				if !ok {
					t.Fatalf("result %T", reply.Result)
				}
				status := result.Status
				if status.Revision.String() != tc.revision {
					t.Fatalf("revision %s want %s", status.Revision.String(), tc.revision)
				}
				if prior != 0 && status.Revision <= prior {
					t.Fatal("fixture revisions must advance")
				}
				prior = status.Revision
				stop := status.ManualStop
				if stop == nil || stop.OperationID.String() != stopID || stop.Core.PID != 123 {
					t.Fatalf("manual stop %+v", stop)
				}
				if (tc.elapsed == nil) != (stop.StopElapsedMS == nil) || tc.elapsed != nil && *tc.elapsed != *stop.StopElapsedMS {
					t.Fatalf("elapsed %v want %v", stop.StopElapsedMS, tc.elapsed)
				}
				if stop.Force.Kind != tc.forceKind || stop.Force.Code != tc.forceCode {
					t.Fatalf("force %+v", stop.Force)
				}
				if tc.command != "" {
					if len(status.RecentCommands) == 0 {
						t.Fatal("missing terminal command")
					}
					last := status.RecentCommands[len(status.RecentCommands)-1]
					if last.ResultCode != tc.command || last.State != tc.commandState {
						t.Fatalf("terminal receipt %+v", last)
					}
				}
			})
		}
	})

	t.Run("all prescribed terminal command results", func(t *testing.T) {
		reply, err := lifecycle.DecodeReply(wireFixture(t, "status-command-results.json"))
		if err != nil {
			t.Fatal(err)
		}
		status := reply.Result.(*lifecycle.StatusResult).Status
		want := []string{lifecycle.ResultCoreForceSent, lifecycle.ResultCoreForceOutcomeUnknown, lifecycle.ResultCoreRestartAborted}
		if len(status.RecentCommands) != len(want) {
			t.Fatalf("commands %+v", status.RecentCommands)
		}
		for i, code := range want {
			if status.RecentCommands[i].ResultCode != code {
				t.Fatalf("command %d = %+v", i, status.RecentCommands[i])
			}
		}
	})

	t.Run("private not_sent marker is not wire state", func(t *testing.T) {
		doc := decodeMap(t, wireFixture(t, "status-manual-stop.json"))
		nested := doc["result"].(map[string]any)["status"].(map[string]any)["manual_stop"].(map[string]any)["force"].(map[string]any)
		nested["not_sent"] = true
		_, err := lifecycle.DecodeReply(marshal(t, doc))
		requireWireCode(t, err, lifecycle.CodeInvalidRequest)
	})

	t.Run("strict request rejections", func(t *testing.T) {
		cases := map[string]string{
			"missing revision":         `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_core":{"pid":123,"started_at":1700000000000},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"revision number":          `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":9007199254740993,"expected_core":{"pid":123,"started_at":1700000000000},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"null revision":            `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":null,"expected_core":{"pid":123,"started_at":1700000000000},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"missing expected core":    `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","payload":{"stop_operation_id":"` + stopID + `"}}`,
			"null expected core":       `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":null,"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"identity missing started": `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"identity null started":    `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":null},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"identity extra field":     `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1,"path":"/tmp/x"},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"missing payload":          `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1}}`,
			"null payload":             `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":null}`,
			"missing stop id":          `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{}}`,
			"null stop id":             `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":null}}`,
			"same force and stop ID":   `{"v":1,"id":"` + stopID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"short force ID":           `{"v":1,"id":"1111","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"missing request ID":       `{"v":1,"method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"wrong protocol":           `{"v":2,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"unknown method":           `{"v":1,"id":"` + forceID + `","method":"force","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `"}}`,
			"extra signal":             `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"signal":"KILL","payload":{"stop_operation_id":"` + stopID + `"}}`,
			"extra payload force":      `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `","force":true}}`,
			"extra payload signal":     `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `","signal":"KILL"}}`,
			"extra payload pid":        `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `","pid":123}}`,
			"extra payload path":       `{"v":1,"id":"` + forceID + `","method":"force_stop","expected_revision":"1","expected_core":{"pid":123,"started_at":1},"payload":{"stop_operation_id":"` + stopID + `","path":"/tmp/x"}}`,
		}
		for name, raw := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := lifecycle.DecodeRequest([]byte(raw))
				requireWireCode(t, err, lifecycle.CodeInvalidRequest)
			})
		}
	})

	t.Run("wrong force availability enum is rejected", func(t *testing.T) {
		doc := decodeMap(t, wireFixture(t, "status-force-early.json"))
		force := doc["result"].(map[string]any)["status"].(map[string]any)["manual_stop"].(map[string]any)["force"].(map[string]any)
		force["code"] = "core_force_unknown"
		_, err := lifecycle.DecodeReply(marshal(t, doc))
		requireWireCode(t, err, lifecycle.CodeInvalidRequest)
	})
}

func TestLifecycleWireRevisionConflictStatus(t *testing.T) {
	raw := wireFixture(t, "revision-conflict.json")
	reply, err := lifecycle.DecodeReply(raw)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Result != nil || reply.Error == nil || reply.Error.Code != lifecycle.CodeRevisionConflict || reply.Error.CurrentStatus == nil {
		t.Fatalf("conflict %#v", reply)
	}
	if reply.Error.CurrentStatus.Revision.String() != "9007199254740993" {
		t.Fatalf("current revision lost: %#v", reply.Error.CurrentStatus)
	}
	if reply.Error.CurrentStatus.ManualStop == nil || reply.Error.CurrentStatus.ManualStop.Force.Kind != lifecycle.ForceEligible {
		t.Fatalf("current manual stop %+v", reply.Error.CurrentStatus.ManualStop)
	}

	base := decodeMap(t, raw)
	cases := map[string]func(map[string]any){
		"missing current status": func(doc map[string]any) { delete(doc["error"].(map[string]any), "current_status") },
		"null current status":    func(doc map[string]any) { doc["error"].(map[string]any)["current_status"] = nil },
		"malformed current status": func(doc map[string]any) {
			delete(doc["error"].(map[string]any)["current_status"].(map[string]any), "manager_build")
		},
		"unknown current status field": func(doc map[string]any) {
			doc["error"].(map[string]any)["current_status"].(map[string]any)["extra"] = true
		},
		"other code carrying status": func(doc map[string]any) { doc["error"].(map[string]any)["code"] = lifecycle.CodeIO },
		"result and error together": func(doc map[string]any) {
			doc["result"] = map[string]any{"kind": lifecycle.ResultKindAccepted, "operation_id": forceID, "accepted_revision": "9007199254740994"}
		},
		"neither result nor error": func(doc map[string]any) { delete(doc, "error") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			doc := deepCopyMap(t, base)
			mutate(doc)
			_, err := lifecycle.DecodeReply(marshal(t, doc))
			requireWireCode(t, err, lifecycle.CodeInvalidRequest)
		})
	}

	t.Run("ordinary success and error shapes remain valid", func(t *testing.T) {
		if _, err := lifecycle.DecodeReply(wireFixture(t, "force-stop-accepted.json")); err != nil {
			t.Fatal(err)
		}
		var errorsList []map[string]any
		if err := json.Unmarshal(wireFixture(t, "error-codes.json"), &errorsList); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, doc := range errorsList {
			reply, err := lifecycle.DecodeReply(marshal(t, doc))
			if err != nil {
				t.Fatal(err)
			}
			if reply.Result != nil || reply.Error == nil || reply.Error.CurrentStatus != nil {
				t.Fatalf("error shape %#v", reply)
			}
			got = append(got, reply.Error.Code)
		}
		want := []string{
			lifecycle.CodeInvalidRequest, lifecycle.CodeRequestIDConflict,
			lifecycle.CodeCoreIdentityUnverified, lifecycle.CodeCoreIdentityMismatch,
			lifecycle.CodeTransactionBusy, lifecycle.CodeCoreStopNotCurrent,
			lifecycle.CodeCoreNotOwned, lifecycle.CodeCoreStopUnverified,
			lifecycle.CodeCoreForceEarly, lifecycle.CodeCoreForceAlreadyRequested,
			lifecycle.CodeIO, lifecycle.CodeUnsupported,
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("error codes %v", got)
		}
	})
}

func ptr[T any](v T) *T { return &v }

func decodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func deepCopyMap(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return decodeMap(t, raw)
}

func marshal(t *testing.T, doc any) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
