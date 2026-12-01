package lifecycle_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
)

type coordinationCase struct {
	Name    string          `json:"name"`
	Raw     json.RawMessage `json:"raw"`
	RawText string          `json:"raw_text"`
}

type coordinationCases struct {
	Cases []coordinationCase `json:"cases"`
}

type coordinationInvalidFixture struct {
	Requests []coordinationCase `json:"requests"`
	Results  []coordinationCase `json:"results"`
}

type coordinationDigestCase struct {
	Name      string          `json:"name"`
	SHA256    string          `json:"sha256"`
	Canonical string          `json:"canonical"`
	Raw       json.RawMessage `json:"raw"`
}

type coordinationLegacyDigest struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

type coordinationDigestFixture struct {
	Cases  []coordinationDigestCase   `json:"cases"`
	Legacy []coordinationLegacyDigest `json:"legacy"`
}

func coordinationFixture(t *testing.T, name string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "core-lifecycle", "wire", "coordination", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func coordinationRaw(t *testing.T, tc coordinationCase) []byte {
	t.Helper()
	if tc.RawText != "" {
		return []byte(tc.RawText)
	}
	if len(tc.Raw) == 0 {
		t.Fatalf("%s has no raw frame", tc.Name)
	}
	return tc.Raw
}

func decodeCoordinationFixture(t *testing.T, name string) coordinationCases {
	t.Helper()
	var group coordinationCases
	if err := json.Unmarshal(coordinationFixture(t, name), &group); err != nil {
		t.Fatal(err)
	}
	if len(group.Cases) == 0 {
		t.Fatalf("%s has no cases", name)
	}
	return group
}

func TestCoordWireStrict(t *testing.T) {
	requests := make(map[string]lifecycle.Request)
	for _, tc := range decodeCoordinationFixture(t, "requests.json").Cases {
		request, err := lifecycle.DecodeRequest(coordinationRaw(t, tc))
		if err != nil {
			t.Fatalf("%s: new request rejected: %v", tc.Name, err)
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		roundtrip, err := lifecycle.DecodeRequest(encoded)
		if err != nil || !reflect.DeepEqual(request, roundtrip) {
			t.Fatalf("%s: request marshal/unmarshal changed shape: %v", tc.Name, err)
		}
		requests[tc.Name] = request
	}

	register := requests["register_custom"]
	payload, ok := register.Payload.(*lifecycle.RegisterCustomPayload)
	if !ok || register.ExpectedRevision == nil || register.ExpectedRevision.String() != "9007199254740993" {
		t.Fatalf("register custom request lost shape: %+v", register)
	}
	if payload.SnapshotRef != register.ID || payload.SnapshotSHA256 != "1"+string(bytes.Repeat([]byte("1"), 63)) ||
		payload.SettingsRevision.String() != "9007199254740992" {
		t.Fatalf("register payload lost shape: %+v", payload)
	}
	changed := requests["register_custom_same_id_changed"]
	if changed.ID != register.ID {
		t.Fatalf("same-ID digest fixture changed ID: %s %s", changed.ID, register.ID)
	}
	handoff := requests["handoff_manager_v2"]
	handoffPayload, ok := handoff.Payload.(*lifecycle.HandoffManagerV2Payload)
	if !ok || handoffPayload.CandidateID != "candidate-1" || handoffPayload.SuccessorBuild.Validate() != nil {
		t.Fatalf("handoff request lost shape: %+v", handoff)
	}
	query := requests["operation_result"]
	queryPayload, ok := query.Payload.(*lifecycle.OperationResultPayload)
	if !ok || query.ExpectedRevision != nil || query.ExpectedCore != nil || queryPayload.OperationID != register.ID {
		t.Fatalf("query must be read-only and carry the original ID: %+v", query)
	}

	results := decodeCoordinationFixture(t, "results.json")
	for _, tc := range results.Cases {
		reply, err := lifecycle.DecodeReply(coordinationRaw(t, tc))
		if err != nil {
			t.Fatalf("%s: new result rejected: %v", tc.Name, err)
		}
		encoded, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		roundtrip, err := lifecycle.DecodeReply(encoded)
		if err != nil || !reflect.DeepEqual(reply, roundtrip) {
			t.Fatalf("%s: result marshal/unmarshal changed shape: %v", tc.Name, err)
		}
	}

	var invalid coordinationInvalidFixture
	if err := json.Unmarshal(coordinationFixture(t, "invalid.json"), &invalid); err != nil {
		t.Fatal(err)
	}
	if len(invalid.Requests) == 0 || len(invalid.Results) == 0 {
		t.Fatal("invalid fixture groups are empty")
	}
	for _, tc := range invalid.Requests {
		tc := tc
		t.Run("request/"+tc.Name, func(t *testing.T) {
			_, err := lifecycle.DecodeRequest(coordinationRaw(t, tc))
			requireWireCode(t, err, lifecycle.CodeInvalidRequest)
		})
	}
	for _, tc := range invalid.Results {
		tc := tc
		t.Run("result/"+tc.Name, func(t *testing.T) {
			_, err := lifecycle.DecodeReply(coordinationRaw(t, tc))
			requireWireCode(t, err, lifecycle.CodeInvalidRequest)
		})
	}
}

func TestCoordWireResultInvariant(t *testing.T) {
	cases := make(map[string]lifecycle.OperationResult)
	for _, tc := range decodeCoordinationFixture(t, "results.json").Cases {
		reply, err := lifecycle.DecodeReply(coordinationRaw(t, tc))
		if err != nil {
			t.Fatalf("%s: %v", tc.Name, err)
		}
		result, ok := reply.Result.(*lifecycle.OperationResult)
		if !ok {
			if tc.Name == "hello_coordination_capabilities" {
				hello, helloOK := reply.Result.(*lifecycle.HelloResult)
				if !helloOK || !contains(hello.Capabilities, lifecycle.CapabilityManagerOwnedCustomV1) ||
					!contains(hello.Capabilities, lifecycle.CapabilityManagerHandoffClaimV1) ||
					!contains(hello.Capabilities, lifecycle.CapabilityManagerOperationResultV1) ||
					!contains(hello.Capabilities, "manager_future_v9") {
					t.Fatalf("new capability tokens were not readable by the old hello DTO: %+v", hello)
				}
				continue
			}
			t.Fatalf("%s: not an operation result: %T", tc.Name, reply.Result)
		}
		cases[tc.Name] = *result
	}

	if result := cases["record_null"]; result.Record != nil || result.OperationID.String() != "10000000000000000000000000000004" {
		t.Fatalf("record null shape: %+v", result)
	}
	accepted := cases["register_accepted"]
	if accepted.Validate() != nil || accepted.Record == nil || accepted.Record.State != lifecycle.CoordinationStateAccepted ||
		accepted.Record.CompletedRevision != nil || accepted.Record.ResultCode != "" || accepted.Record.Candidate != nil {
		t.Fatalf("accepted result invariant: %+v", accepted)
	}
	if _, ok := accepted.Record.Binding.(*lifecycle.CustomOperationBinding); !ok {
		t.Fatalf("register binding must be custom: %T", accepted.Record.Binding)
	}
	completed := cases["register_completed"]
	if completed.Record == nil || completed.Record.CompletedRevision == nil ||
		completed.Record.CompletedRevision.String() != "9007199254740995" ||
		completed.Record.ResultCode != lifecycle.CoordinationResultCustomRegistered ||
		completed.Record.Candidate == nil || completed.Record.Candidate.AutoEligible ||
		completed.Record.Candidate.Formats.MigrationLedgerSHA256 != "f"+string(bytes.Repeat([]byte("f"), 63)) {
		t.Fatalf("completed registration invariant: %+v", completed.Record)
	}
	failed := cases["register_failed"]
	if failed.Record == nil || failed.Record.CompletedRevision == nil ||
		failed.Record.ResultCode != lifecycle.CoordinationResultCustomRegistrationAbandon ||
		failed.Record.Candidate != nil {
		t.Fatalf("failed registration invariant: %+v", failed.Record)
	}
	claimed := cases["handoff_claimed"]
	if claimed.Record == nil || claimed.Record.State != lifecycle.CoordinationStateClaimed ||
		claimed.Record.CompletedRevision != nil || claimed.Record.Candidate != nil {
		t.Fatalf("claimed result invariant: %+v", claimed.Record)
	}
	if _, ok := claimed.Record.Binding.(*lifecycle.HandoffOperationBinding); !ok {
		t.Fatalf("handoff binding must be handoff: %T", claimed.Record.Binding)
	}
	handoffCompleted := cases["handoff_completed"]
	if handoffCompleted.Record == nil || handoffCompleted.Record.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
		handoffCompleted.Record.CompletedRevision == nil ||
		handoffCompleted.Record.CompletedRevision.String() != "9007199254740995" {
		t.Fatalf("completed handoff invariant: %+v", handoffCompleted.Record)
	}

	bad := lifecycle.CoordinationResult{
		Method:           lifecycle.MethodRegisterCustom,
		RequestDigest:    "5868e4db806103995d6c0042fe4623e8f495e0c7d0eec34a3945d403c6eb3857",
		ExpectedRevision: 1,
		AcceptedRevision: 2,
		State:            lifecycle.CoordinationStateClaimed,
		Binding: &lifecycle.CustomOperationBinding{
			Kind:             "custom",
			SnapshotRef:      "10000000000000000000000000000001",
			SnapshotSHA256:   "1" + string(bytes.Repeat([]byte("1"), 63)),
			SettingsRevision: 0,
		},
	}
	if bad.Validate() == nil {
		t.Fatal("registration claimed state accepted")
	}
}

type foreignCoordinationBinding struct{}

func (foreignCoordinationBinding) BindingKind() string { return "custom" }
func (foreignCoordinationBinding) Validate(string) error {
	return nil
}
func (foreignCoordinationBinding) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

func coordinationHash(fill byte) string { return string(bytes.Repeat([]byte{fill}, 64)) }

func coordinationAcceptedRecord() lifecycle.CoordinationResult {
	return lifecycle.CoordinationResult{
		Method:           lifecycle.MethodRegisterCustom,
		RequestDigest:    "5868e4db806103995d6c0042fe4623e8f495e0c7d0eec34a3945d403c6eb3857",
		ExpectedRevision: 1,
		AcceptedRevision: 2,
		State:            lifecycle.CoordinationStateAccepted,
		Binding: &lifecycle.CustomOperationBinding{
			Kind:             "custom",
			SnapshotRef:      "10000000000000000000000000000001",
			SnapshotSHA256:   coordinationHash('1'),
			SettingsRevision: 0,
		},
	}
}

func coordinationCandidate() lifecycle.RegisteredCandidateResult {
	return lifecycle.RegisteredCandidateResult{
		CandidateID: "candidate-custom-1",
		Build: lifecycle.Build{
			Version:      "1.0.0",
			CodeSHA256:   coordinationHash('d'),
			BinarySHA256: coordinationHash('e'),
			BuildID:      "custom-" + coordinationHash('e'),
		},
		Formats: lifecycle.FormatSet{
			ConfigTOML:            "toml-v1",
			RouterJSON:            "json-v1",
			Credentials:           "credentials-v1",
			SessionBinding:        "session-v1",
			MigrationLedgerSHA256: coordinationHash('f'),
		},
	}
}

func coordinationFailedRecord(code string) lifecycle.OperationResult {
	completed := lifecycle.Revision(5)
	record := coordinationAcceptedRecord()
	record.State = lifecycle.CoordinationStateFailed
	record.CompletedRevision = &completed
	record.ResultCode = code
	return lifecycle.OperationResult{
		Kind:        lifecycle.ResultKindOperationResult,
		OperationID: "10000000000000000000000000000001",
		Record:      &record,
	}
}

func TestCoordWireRegistrationFailureVocabulary(t *testing.T) {
	allowed := []string{
		coreruntime.CodeRuntimeUnsupported,
		coreruntime.CodeSourceInvalid,
		coreruntime.CodeSourceChanged,
		coreruntime.CodeSignatureInvalid,
		coreruntime.CodeBundleMismatch,
		coreruntime.CodeTeamMismatch,
		coreruntime.CodeReleaseInvalid,
		coreruntime.CodeContractInvalid,
		coreruntime.CodeCodeDigestMismatch,
		coreruntime.CodeBinaryDigestMismatch,
		coreruntime.CodeRuntimeIO,
		coreruntime.CodeVersionExists,
		coreruntime.CodeCandidateInvalid,
		coreruntime.CodeSettingsInvalid,
		lifecycle.CoordinationResultCustomRegistrationAbandon,
		lifecycle.CoordinationResultCustomRegistrationCancel,
	}
	for _, code := range allowed {
		code := code
		t.Run("allowed/"+code, func(t *testing.T) {
			result := coordinationFailedRecord(code)
			if err := result.Validate(); err != nil {
				t.Fatalf("actual failure token rejected: %v", err)
			}
			encoded, err := json.Marshal(lifecycle.Reply{
				V:      lifecycle.ProtocolVersion,
				ID:     "10000000000000000000000000000003",
				Result: &result,
				Error:  nil,
			})
			if err != nil {
				t.Fatalf("valid failure result did not encode: %v", err)
			}
			if _, err := lifecycle.DecodeReply(encoded); err != nil {
				t.Fatalf("encoded failure result did not decode: %v", err)
			}
		})
	}

	rejected := []string{
		"",
		"invented_failure",
		"core_force_sent",
		lifecycle.CoordinationResultCustomRegistered,
		lifecycle.CoordinationResultHandoffCompleted,
		lifecycle.CoordinationResultHandoffAbandoned,
		lifecycle.CoordinationResultHandoffSpawnFailed,
		lifecycle.CoordinationResultHandoffEndpointFailed,
	}
	for _, code := range rejected {
		code := code
		t.Run("rejected/"+code, func(t *testing.T) {
			result := coordinationFailedRecord(code)
			if result.Validate() == nil {
				t.Fatalf("failure token %q accepted", code)
			}
			if _, err := json.Marshal(result); err == nil {
				t.Fatalf("failure token %q encoded", code)
			}
		})
	}
}

func TestCoordWireResultEncoding(t *testing.T) {
	valid := coordinationAcceptedRecord()
	validResult := lifecycle.OperationResult{
		Kind:        lifecycle.ResultKindOperationResult,
		OperationID: valid.Binding.(*lifecycle.CustomOperationBinding).SnapshotRef,
		Record:      &valid,
	}
	if err := validResult.Validate(); err != nil {
		t.Fatalf("valid result rejected: %v", err)
	}
	// server_unix.go encodes the final reply with json.Marshal(reply); decode
	// evidence here proves the transport accepts only decodable records.
	encoded, err := json.Marshal(lifecycle.Reply{V: lifecycle.ProtocolVersion, ID: "10000000000000000000000000000003", Result: &validResult, Error: nil})
	if err != nil {
		t.Fatalf("valid result did not encode at the reply boundary: %v", err)
	}
	if _, err := lifecycle.DecodeReply(encoded); err != nil {
		t.Fatalf("valid encoded reply did not decode: %v", err)
	}

	claimed := coordinationAcceptedRecord()
	claimed.State = lifecycle.CoordinationStateClaimed

	missingRevision := coordinationAcceptedRecord()
	missingRevision.State = lifecycle.CoordinationStateCompleted
	missingRevision.ResultCode = lifecycle.CoordinationResultCustomRegistered
	candidate := coordinationCandidate()
	missingRevision.Candidate = &candidate

	ineligible := coordinationAcceptedRecord()
	ineligible.State = lifecycle.CoordinationStateCompleted
	completed := lifecycle.Revision(5)
	ineligible.CompletedRevision = &completed
	ineligible.ResultCode = lifecycle.CoordinationResultCustomRegistered
	ineligibleCandidate := coordinationCandidate()
	ineligibleCandidate.AutoEligible = true
	ineligible.Candidate = &ineligibleCandidate

	foreign := coordinationAcceptedRecord()
	foreign.Binding = foreignCoordinationBinding{}

	nilBinding := coordinationAcceptedRecord()
	nilBinding.Binding = (*lifecycle.CustomOperationBinding)(nil)

	nilHandoffBinding := coordinationAcceptedRecord()
	nilHandoffBinding.Binding = (*lifecycle.HandoffOperationBinding)(nil)

	cases := []struct {
		name          string
		record        lifecycle.CoordinationResult
		operationID   lifecycle.OperationID
		recordInvalid bool
	}{
		{name: "register_claimed", record: claimed, operationID: "10000000000000000000000000000003", recordInvalid: true},
		{name: "completed_missing_revision", record: missingRevision, operationID: "10000000000000000000000000000003", recordInvalid: true},
		{name: "candidate_auto_eligible", record: ineligible, operationID: "10000000000000000000000000000003", recordInvalid: true},
		{name: "foreign_binding", record: foreign, operationID: "10000000000000000000000000000003", recordInvalid: true},
		{name: "nil_binding", record: nilBinding, operationID: "10000000000000000000000000000003", recordInvalid: true},
		{name: "nil_handoff_binding", record: nilHandoffBinding, operationID: "10000000000000000000000000000003", recordInvalid: true},
		{name: "wrong_query_binding", record: valid, operationID: "10000000000000000000000000000002"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			result := lifecycle.OperationResult{
				Kind:        lifecycle.ResultKindOperationResult,
				OperationID: tc.operationID,
				Record:      &tc.record,
			}
			if result.Validate() == nil {
				t.Fatal("constructed invalid result passed Validate")
			}
			if tc.recordInvalid {
				if _, err := json.Marshal(tc.record); err == nil {
					t.Fatal("constructed invalid record encoded directly")
				}
			}
			if _, err := json.Marshal(result); err == nil {
				t.Fatal("constructed invalid result encoded directly")
			}
			if _, err := json.Marshal(lifecycle.Reply{
				V:      lifecycle.ProtocolVersion,
				ID:     "10000000000000000000000000000003",
				Result: &result,
				Error:  nil,
			}); err == nil {
				t.Fatal("constructed invalid result encoded at the reply boundary")
			}
		})
	}
}

func TestCoordWireDigest(t *testing.T) {
	var fixture coordinationDigestFixture
	if err := json.Unmarshal(coordinationFixture(t, "digests.json"), &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 4 || len(fixture.Legacy) < 4 {
		t.Fatal("digest fixture coverage missing")
	}
	seen := make(map[string]string)
	for _, tc := range fixture.Cases {
		request, err := lifecycle.DecodeRequest(tc.Raw)
		if err != nil {
			t.Fatalf("%s: %v", tc.Name, err)
		}
		digest, err := lifecycle.CanonicalRequestDigest(request)
		if err != nil || digest != tc.SHA256 {
			t.Fatalf("%s: digest %q err %v, want %q", tc.Name, digest, err, tc.SHA256)
		}
		canonical, err := json.Marshal(request)
		if err != nil || string(canonical) != tc.Canonical {
			t.Fatalf("%s: canonical bytes %q err %v, want %q", tc.Name, canonical, err, tc.Canonical)
		}
		if previous, ok := seen[request.ID.String()]; ok && previous == digest {
			t.Fatalf("%s: same ID with different payload produced one digest", tc.Name)
		}
		seen[request.ID.String()] = digest
	}
	if seen["10000000000000000000000000000001"] == "" {
		t.Fatal("same-ID digest pair missing")
	}

	for _, legacy := range fixture.Legacy {
		raw := wireFixture(t, legacy.File)
		request, err := lifecycle.DecodeRequest(raw)
		if err != nil {
			t.Fatalf("%s: %v", legacy.File, err)
		}
		digest, err := lifecycle.CanonicalRequestDigest(request)
		if err != nil || digest != legacy.SHA256 {
			t.Fatalf("%s: digest %q err %v, want %q", legacy.File, digest, err, legacy.SHA256)
		}
		canonical, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(canonical, bytes.TrimSpace(raw)) {
			t.Fatalf("%s: old request bytes changed", legacy.File)
		}
	}
}

func TestCoordWireLegacy(t *testing.T) {
	for _, name := range []string{"hello-response.json", "status-command-results.json", "force-stop-accepted.json", "revision-conflict.json"} {
		raw := wireFixture(t, name)
		reply, err := lifecycle.DecodeReply(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		encoded, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(encoded, bytes.TrimSpace(raw)) {
			t.Fatalf("%s: old reply bytes changed", name)
		}
	}

	status := wireFixture(t, "status-command-results.json")
	reply, err := lifecycle.DecodeReply(status)
	if err != nil {
		t.Fatal(err)
	}
	typed, ok := reply.Result.(*lifecycle.StatusResult)
	if !ok {
		t.Fatalf("old status result type %T", reply.Result)
	}
	for _, receipt := range typed.Status.RecentCommands {
		if receipt.State == lifecycle.CoordinationStateClaimed || receipt.ResultCode == lifecycle.CoordinationResultCustomRegistered {
			t.Fatalf("legacy receipt received a coordination state: %+v", receipt)
		}
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
