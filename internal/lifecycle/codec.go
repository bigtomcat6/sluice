package lifecycle

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
)

func decodeFrame(raw []byte) (map[string]json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > MaxFrameBytes || !utf8.Valid(raw) {
		return nil, invalidRequest()
	}
	if err := jsonstrict.CheckNoDuplicateKeys(raw); err != nil {
		return nil, invalidRequest()
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, invalidRequest()
	}
	return object, nil
}

func isNull(raw []byte) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

func exact(object map[string]json.RawMessage, allowed ...string) error {
	permitted := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		permitted[key] = struct{}{}
	}
	for key := range object {
		if _, ok := permitted[key]; !ok {
			return invalidRequest()
		}
	}
	return nil
}

func optional(object map[string]json.RawMessage, key string) ([]byte, bool) {
	raw, ok := object[key]
	if !ok {
		return nil, false
	}
	if isNull(raw) {
		return nil, true
	}
	return raw, true
}

func required(object map[string]json.RawMessage, key string) ([]byte, error) {
	raw, ok := object[key]
	if !ok || isNull(raw) {
		return nil, invalidRequest()
	}
	return raw, nil
}

// nullableField requires the key to be present while allowing an explicit JSON
// null. It distinguishes "absent" from "null" for required nullable status
// fields.
func nullableField(object map[string]json.RawMessage, key string) ([]byte, bool, error) {
	raw, ok := object[key]
	if !ok {
		return nil, false, invalidRequest()
	}
	if isNull(raw) {
		return nil, true, nil
	}
	return raw, false, nil
}

func text(raw []byte) (string, error) {
	value := bytes.TrimSpace(raw)
	if len(value) < 2 || value[0] != '"' || !jsonstrict.ValidUnicode(value) {
		return "", invalidRequest()
	}
	var decoded string
	if json.Unmarshal(value, &decoded) != nil {
		return "", invalidRequest()
	}
	return decoded, nil
}

func textField(object map[string]json.RawMessage, key string) (string, error) {
	raw, err := required(object, key)
	if err != nil {
		return "", err
	}
	return text(raw)
}

func textArray(raw []byte) ([]string, error) {
	if isNull(raw) {
		return nil, invalidRequest()
	}
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, invalidRequest()
	}
	values := make([]string, 0, len(rows))
	for _, row := range rows {
		value, err := text(row)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}

func boolean(raw []byte) (bool, error) {
	value := bytes.TrimSpace(raw)
	if bytes.Equal(value, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(value, []byte("false")) {
		return false, nil
	}
	return false, invalidRequest()
}

func uintValue(raw []byte, bits int) (uint64, error) {
	value := string(bytes.TrimSpace(raw))
	if value == "" {
		return 0, invalidRequest()
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, invalidRequest()
		}
	}
	parsed, err := strconv.ParseUint(value, 10, bits)
	if err != nil {
		return 0, invalidRequest()
	}
	return parsed, nil
}

func intValue(raw []byte, bits int) (int64, error) {
	value := string(bytes.TrimSpace(raw))
	if value == "" {
		return 0, invalidRequest()
	}
	start := 0
	if value[0] == '-' {
		start = 1
	}
	if start == len(value) {
		return 0, invalidRequest()
	}
	for i := start; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, invalidRequest()
		}
	}
	parsed, err := strconv.ParseInt(value, 10, bits)
	if err != nil {
		return 0, invalidRequest()
	}
	return parsed, nil
}

// DecodeRequest strictly decodes one management IPC request frame.
func DecodeRequest(raw []byte) (Request, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return Request{}, err
	}
	if exact(object, "v", "id", "method", "expected_revision", "expected_core", "payload") != nil {
		return Request{}, invalidRequest()
	}
	version, err := uintValue(object["v"], 16)
	if err != nil || version != ProtocolVersion {
		return Request{}, invalidRequest()
	}
	idText, err := textField(object, "id")
	if err != nil {
		return Request{}, err
	}
	id, err := ParseOperationID(idText)
	if err != nil {
		return Request{}, err
	}
	method, err := textField(object, "method")
	if err != nil || !knownMethod(method) {
		return Request{}, invalidRequest()
	}
	request := Request{V: ProtocolVersion, ID: id, Method: method}
	if revisionRaw, present := optional(object, "expected_revision"); present {
		if revisionRaw == nil {
			return Request{}, invalidRequest()
		}
		value, err := text(revisionRaw)
		if err != nil {
			return Request{}, err
		}
		revision, err := ParseRevision(value)
		if err != nil {
			return Request{}, err
		}
		request.ExpectedRevision = &revision
	}
	if coreRaw, present := optional(object, "expected_core"); present {
		if coreRaw == nil {
			return Request{}, invalidRequest()
		}
		identity, err := decodeIdentity(coreRaw)
		if err != nil {
			return Request{}, err
		}
		request.ExpectedCore = &identity
	}
	if method == MethodOperationResult {
		if request.ExpectedRevision != nil {
			return Request{}, invalidRequest()
		}
	} else if method != MethodHello && method != MethodStatus && request.ExpectedRevision == nil {
		return Request{}, invalidRequest()
	}
	payloadRaw, err := required(object, "payload")
	if err != nil {
		return Request{}, err
	}
	payload, err := decodePayload(method, payloadRaw)
	if err != nil {
		return Request{}, err
	}
	request.Payload = payload
	switch method {
	case MethodForceStop:
		force := payload.(*ForceStopPayload)
		if request.ExpectedCore == nil || force.StopOperationID == request.ID {
			return Request{}, invalidRequest()
		}
	case MethodRegisterCustom:
		register := payload.(*RegisterCustomPayload)
		if request.ExpectedCore != nil || register.Validate(request.ID) != nil {
			return Request{}, invalidRequest()
		}
	case MethodHandoffManagerV2:
		handoff := payload.(*HandoffManagerV2Payload)
		if request.ExpectedCore != nil || handoff.Validate() != nil {
			return Request{}, invalidRequest()
		}
	case MethodOperationResult:
		if request.ExpectedCore != nil {
			return Request{}, invalidRequest()
		}
	}
	return request, nil
}

func knownMethod(method string) bool {
	switch method {
	case MethodHello, MethodStatus, MethodPrepareCandidate, MethodStart, MethodStop,
		MethodForceStop, MethodRestartNow, MethodScheduleIdleRestart, MethodCancelIdleRestart,
		MethodSetAutoPolicy, MethodHandoffManager, MethodRegisterCustom, MethodHandoffManagerV2,
		MethodOperationResult, MethodConfigureTarget, MethodRunTool:
		return true
	default:
		return false
	}
}

func decodePayload(method string, raw []byte) (Payload, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return nil, err
	}
	switch method {
	case MethodHello, MethodStatus:
		if exact(object) != nil {
			return nil, invalidRequest()
		}
		if method == MethodHello {
			return &HelloPayload{}, nil
		}
		return &StatusPayload{}, nil
	case MethodPrepareCandidate:
		if exact(object, "source_app") != nil {
			return nil, invalidRequest()
		}
		source, err := textField(object, "source_app")
		if err != nil || !boundedText(source, 4096) {
			return nil, invalidRequest()
		}
		return &PrepareCandidatePayload{SourceApp: source}, nil
	case MethodStart:
		if exact(object, "candidate_id") != nil {
			return nil, invalidRequest()
		}
		candidate, err := candidateField(object)
		if err != nil {
			return nil, err
		}
		return &StartPayload{CandidateID: candidate}, nil
	case MethodStop:
		if exact(object, "confirmed_inflight") != nil {
			return nil, invalidRequest()
		}
		confirmed, err := boolean(object["confirmed_inflight"])
		if err != nil {
			return nil, err
		}
		return &StopPayload{ConfirmedInflight: confirmed}, nil
	case MethodForceStop:
		if exact(object, "stop_operation_id") != nil {
			return nil, invalidRequest()
		}
		stopText, err := textField(object, "stop_operation_id")
		if err != nil {
			return nil, err
		}
		stopID, err := ParseOperationID(stopText)
		if err != nil {
			return nil, err
		}
		return &ForceStopPayload{StopOperationID: stopID}, nil
	case MethodRestartNow:
		if exact(object, "candidate_id", "confirmed_inflight") != nil {
			return nil, invalidRequest()
		}
		candidate, err := candidateField(object)
		if err != nil {
			return nil, err
		}
		confirmed, err := boolean(object["confirmed_inflight"])
		if err != nil {
			return nil, err
		}
		return &RestartNowPayload{CandidateID: candidate, ConfirmedInflight: confirmed}, nil
	case MethodScheduleIdleRestart:
		if exact(object, "candidate_id", "replace_operation_id") != nil {
			return nil, invalidRequest()
		}
		candidate, err := candidateField(object)
		if err != nil {
			return nil, err
		}
		payload := &ScheduleIdleRestartPayload{CandidateID: candidate}
		if replaceRaw, present := optional(object, "replace_operation_id"); present {
			if replaceRaw == nil {
				return nil, invalidRequest()
			}
			replaceText, err := text(replaceRaw)
			if err != nil {
				return nil, err
			}
			replace, err := ParseOperationID(replaceText)
			if err != nil {
				return nil, err
			}
			payload.ReplaceOperationID = &replace
		}
		return payload, nil
	case MethodCancelIdleRestart:
		if exact(object, "operation_id") != nil {
			return nil, invalidRequest()
		}
		operationText, err := textField(object, "operation_id")
		if err != nil {
			return nil, err
		}
		operation, err := ParseOperationID(operationText)
		if err != nil {
			return nil, err
		}
		return &CancelIdleRestartPayload{OperationID: operation}, nil
	case MethodSetAutoPolicy:
		if exact(object, "enabled") != nil {
			return nil, invalidRequest()
		}
		enabled, err := boolean(object["enabled"])
		if err != nil {
			return nil, err
		}
		return &SetAutoPolicyPayload{Enabled: enabled}, nil
	case MethodHandoffManager:
		if exact(object, "candidate_id") != nil {
			return nil, invalidRequest()
		}
		candidate, err := candidateField(object)
		if err != nil {
			return nil, err
		}
		return &HandoffManagerPayload{CandidateID: candidate}, nil
	case MethodRegisterCustom:
		if exact(object, "snapshot_ref", "snapshot_sha256", "settings_revision") != nil {
			return nil, invalidRequest()
		}
		snapshotText, err := textField(object, "snapshot_ref")
		if err != nil {
			return nil, err
		}
		snapshot, err := ParseOperationID(snapshotText)
		if err != nil {
			return nil, err
		}
		sha, err := textField(object, "snapshot_sha256")
		if err != nil {
			return nil, err
		}
		revisionText, err := textField(object, "settings_revision")
		if err != nil {
			return nil, err
		}
		revision, err := ParseRevision(revisionText)
		if err != nil {
			return nil, err
		}
		return &RegisterCustomPayload{SnapshotRef: snapshot, SnapshotSHA256: sha, SettingsRevision: revision}, nil
	case MethodHandoffManagerV2:
		if exact(object, "candidate_id", "successor_build") != nil {
			return nil, invalidRequest()
		}
		candidate, err := candidateField(object)
		if err != nil {
			return nil, err
		}
		build, err := decodeBuild(object["successor_build"])
		if err != nil {
			return nil, err
		}
		return &HandoffManagerV2Payload{CandidateID: candidate, SuccessorBuild: build}, nil
	case MethodOperationResult:
		if exact(object, "operation_id") != nil {
			return nil, invalidRequest()
		}
		operationText, err := textField(object, "operation_id")
		if err != nil {
			return nil, err
		}
		operation, err := ParseOperationID(operationText)
		if err != nil {
			return nil, err
		}
		return &OperationResultPayload{OperationID: operation}, nil
	case MethodConfigureTarget:
		if exact(object, "config_path", "state_dir", "source", "candidate_id") != nil {
			return nil, invalidRequest()
		}
		configPath, err := textField(object, "config_path")
		if err != nil || !boundedText(configPath, 4096) {
			return nil, invalidRequest()
		}
		stateDir, err := textField(object, "state_dir")
		if err != nil || !boundedText(stateDir, 4096) {
			return nil, invalidRequest()
		}
		source, err := textField(object, "source")
		if err != nil || !boundedText(source, 256) {
			return nil, invalidRequest()
		}
		candidate, err := candidateField(object)
		if err != nil {
			return nil, err
		}
		return &ConfigureTargetPayload{ConfigPath: configPath, StateDir: stateDir, Source: source, CandidateID: candidate}, nil
	case MethodRunTool:
		if exact(object, "kind", "candidate_id") != nil {
			return nil, invalidRequest()
		}
		kind, err := textField(object, "kind")
		if err != nil || kind != "init" && kind != "migrate" {
			return nil, invalidRequest()
		}
		candidate, err := candidateField(object)
		if err != nil {
			return nil, err
		}
		return &RunToolPayload{Kind: kind, CandidateID: candidate}, nil
	default:
		return nil, invalidRequest()
	}
}

func candidateField(object map[string]json.RawMessage) (string, error) {
	candidate, err := textField(object, "candidate_id")
	if err != nil || !boundedText(candidate, 256) {
		return "", invalidRequest()
	}
	return candidate, nil
}

// DecodeReply strictly decodes one management IPC response frame.
func DecodeReply(raw []byte) (Reply, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return Reply{}, err
	}
	if exact(object, "v", "id", "result", "error") != nil {
		return Reply{}, invalidRequest()
	}
	version, err := uintValue(object["v"], 16)
	if err != nil || version != ProtocolVersion {
		return Reply{}, invalidRequest()
	}
	idText, err := textField(object, "id")
	if err != nil {
		return Reply{}, err
	}
	id, err := ParseOperationID(idText)
	if err != nil {
		return Reply{}, err
	}
	resultRaw, resultPresent := optional(object, "result")
	errorRaw, errorPresent := optional(object, "error")
	if !resultPresent || !errorPresent {
		return Reply{}, invalidRequest()
	}
	if (resultRaw == nil) == (errorRaw == nil) {
		return Reply{}, invalidRequest()
	}
	reply := Reply{V: ProtocolVersion, ID: id}
	if errorRaw != nil {
		reply.Error, err = decodeReplyError(errorRaw)
		if err != nil {
			return Reply{}, err
		}
		return reply, nil
	}
	reply.Result, err = decodeResult(resultRaw)
	if err != nil {
		return Reply{}, err
	}
	return reply, nil
}

func decodeReplyError(raw []byte) (*ReplyError, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return nil, err
	}
	if exact(object, "code", "current_status") != nil {
		return nil, invalidRequest()
	}
	code, err := textField(object, "code")
	if err != nil || !validErrorCodes[code] {
		return nil, invalidRequest()
	}
	statusRaw, present := optional(object, "current_status")
	if code == CodeRevisionConflict {
		if !present || statusRaw == nil {
			return nil, invalidRequest()
		}
		status, err := decodeManagerStatus(statusRaw)
		if err != nil {
			return nil, err
		}
		return &ReplyError{Code: code, CurrentStatus: &status}, nil
	}
	if present {
		return nil, invalidRequest()
	}
	return &ReplyError{Code: code}, nil
}

func decodeResult(raw []byte) (Result, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return nil, err
	}
	kind, err := textField(object, "kind")
	if err != nil {
		return nil, err
	}
	switch kind {
	case ResultKindHello:
		if exact(object, "kind", "manager_build", "manager_ipc", "capabilities") != nil {
			return nil, invalidRequest()
		}
		build, err := decodeBuild(object["manager_build"])
		if err != nil {
			return nil, err
		}
		ipc, err := decodeManagerIPC(object["manager_ipc"])
		if err != nil {
			return nil, err
		}
		capabilities, err := textArray(object["capabilities"])
		if err != nil {
			return nil, err
		}
		result := &HelloResult{Kind: kind, ManagerBuild: build, ManagerIPC: ipc, Capabilities: capabilities}
		if result.Validate() != nil {
			return nil, invalidRequest()
		}
		return result, nil
	case ResultKindStatus:
		if exact(object, "kind", "status") != nil {
			return nil, invalidRequest()
		}
		status, err := decodeManagerStatus(object["status"])
		if err != nil {
			return nil, err
		}
		return &StatusResult{Kind: kind, Status: status}, nil
	case ResultKindAccepted:
		if exact(object, "kind", "operation_id", "accepted_revision") != nil {
			return nil, invalidRequest()
		}
		operationText, err := textField(object, "operation_id")
		if err != nil {
			return nil, err
		}
		operation, err := ParseOperationID(operationText)
		if err != nil {
			return nil, err
		}
		revisionText, err := textField(object, "accepted_revision")
		if err != nil {
			return nil, err
		}
		revision, err := ParseRevision(revisionText)
		if err != nil {
			return nil, err
		}
		return &CommandAccepted{Kind: kind, OperationID: operation, AcceptedRevision: revision}, nil
	case ResultKindOperationResult:
		result, err := decodeOperationResult(raw)
		if err != nil {
			return nil, err
		}
		return &result, nil
	default:
		return nil, invalidRequest()
	}
}

func decodeManagerStatus(raw []byte) (ManagerStatus, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return ManagerStatus{}, err
	}
	if exact(object, "revision", "manager_build", "core", "launch_target", "candidate", "job", "recent_commands", "auto_policy", "skipped_candidates", "manual_stop") != nil {
		return ManagerStatus{}, invalidRequest()
	}
	revisionText, err := textField(object, "revision")
	if err != nil {
		return ManagerStatus{}, err
	}
	revision, err := ParseRevision(revisionText)
	if err != nil {
		return ManagerStatus{}, err
	}
	build, err := decodeBuild(object["manager_build"])
	if err != nil {
		return ManagerStatus{}, err
	}
	core, err := decodeCoreStatus(object["core"])
	if err != nil {
		return ManagerStatus{}, err
	}
	status := ManagerStatus{Revision: revision, ManagerBuild: build, Core: core}
	if launchRaw, null, err := nullableField(object, "launch_target"); err != nil {
		return ManagerStatus{}, err
	} else if !null {
		launch, err := decodeLaunchTarget(launchRaw)
		if err != nil {
			return ManagerStatus{}, err
		}
		status.LaunchTarget = &launch
	}
	if candidateRaw, null, err := nullableField(object, "candidate"); err != nil {
		return ManagerStatus{}, err
	} else if !null {
		candidate, err := decodeCandidateStatus(candidateRaw)
		if err != nil {
			return ManagerStatus{}, err
		}
		status.Candidate = &candidate
	}
	if jobRaw, null, err := nullableField(object, "job"); err != nil {
		return ManagerStatus{}, err
	} else if !null {
		job, err := decodeJobStatus(jobRaw)
		if err != nil {
			return ManagerStatus{}, err
		}
		status.Job = &job
	}
	commands, err := decodeCommands(object["recent_commands"])
	if err != nil {
		return ManagerStatus{}, err
	}
	status.RecentCommands = commands
	policy, err := decodeAutoPolicy(object["auto_policy"])
	if err != nil {
		return ManagerStatus{}, err
	}
	status.AutoPolicy = policy
	skipped, err := textArray(object["skipped_candidates"])
	if err != nil || !validTextArray(skipped) {
		return ManagerStatus{}, invalidRequest()
	}
	status.SkippedCandidates = skipped
	if stopRaw, null, err := nullableField(object, "manual_stop"); err != nil {
		return ManagerStatus{}, err
	} else if !null {
		stop, err := decodeManualStop(stopRaw)
		if err != nil {
			return ManagerStatus{}, err
		}
		status.ManualStop = &stop
	}
	if status.Validate() != nil {
		return ManagerStatus{}, invalidRequest()
	}
	return status, nil
}

func decodeCoreStatus(raw []byte) (CoreStatus, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return CoreStatus{}, err
	}
	if exact(object, "state", "identity", "build") != nil {
		return CoreStatus{}, invalidRequest()
	}
	state, err := textField(object, "state")
	if err != nil {
		return CoreStatus{}, err
	}
	status := CoreStatus{State: state}
	if identityRaw, null, err := nullableField(object, "identity"); err != nil {
		return CoreStatus{}, err
	} else if !null {
		identity, err := decodeIdentity(identityRaw)
		if err != nil {
			return CoreStatus{}, err
		}
		status.Identity = &identity
	}
	if buildRaw, null, err := nullableField(object, "build"); err != nil {
		return CoreStatus{}, err
	} else if !null {
		build, err := decodeBuild(buildRaw)
		if err != nil {
			return CoreStatus{}, err
		}
		status.Build = &build
	}
	if status.Validate() != nil {
		return CoreStatus{}, invalidRequest()
	}
	return status, nil
}

func decodeLaunchTarget(raw []byte) (LaunchTarget, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return LaunchTarget{}, err
	}
	if exact(object, "config_path", "state_dir", "source", "candidate_id") != nil {
		return LaunchTarget{}, invalidRequest()
	}
	configPath, err := textField(object, "config_path")
	if err != nil {
		return LaunchTarget{}, err
	}
	stateDir, err := textField(object, "state_dir")
	if err != nil {
		return LaunchTarget{}, err
	}
	source, err := textField(object, "source")
	if err != nil {
		return LaunchTarget{}, err
	}
	candidate, err := textField(object, "candidate_id")
	if err != nil {
		return LaunchTarget{}, err
	}
	target := LaunchTarget{ConfigPath: configPath, StateDir: stateDir, Source: source, CandidateID: candidate}
	if target.Validate() != nil {
		return LaunchTarget{}, invalidRequest()
	}
	return target, nil
}

func decodeCandidateStatus(raw []byte) (CandidateStatus, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return CandidateStatus{}, err
	}
	if exact(object, "candidate_id", "build", "source_build_id", "state") != nil {
		return CandidateStatus{}, invalidRequest()
	}
	candidateID, err := textField(object, "candidate_id")
	if err != nil {
		return CandidateStatus{}, err
	}
	build, err := decodeBuild(object["build"])
	if err != nil {
		return CandidateStatus{}, err
	}
	sourceBuildID, err := textField(object, "source_build_id")
	if err != nil {
		return CandidateStatus{}, err
	}
	state, err := textField(object, "state")
	if err != nil {
		return CandidateStatus{}, err
	}
	candidate := CandidateStatus{CandidateID: candidateID, Build: build, SourceBuildID: sourceBuildID, State: state}
	if candidate.Validate() != nil {
		return CandidateStatus{}, invalidRequest()
	}
	return candidate, nil
}

func decodeJobStatus(raw []byte) (JobStatus, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return JobStatus{}, err
	}
	if exact(object, "operation_id", "kind", "state", "result_code") != nil {
		return JobStatus{}, invalidRequest()
	}
	operationText, err := textField(object, "operation_id")
	if err != nil {
		return JobStatus{}, err
	}
	operation, err := ParseOperationID(operationText)
	if err != nil {
		return JobStatus{}, err
	}
	kind, err := textField(object, "kind")
	if err != nil {
		return JobStatus{}, err
	}
	state, err := textField(object, "state")
	if err != nil {
		return JobStatus{}, err
	}
	job := JobStatus{OperationID: operation, Kind: kind, State: state}
	if resultRaw, null, err := nullableField(object, "result_code"); err != nil {
		return JobStatus{}, err
	} else if !null {
		code, err := text(resultRaw)
		if err != nil {
			return JobStatus{}, err
		}
		job.ResultCode = &code
	}
	if job.Validate() != nil {
		return JobStatus{}, invalidRequest()
	}
	return job, nil
}

func decodeCommands(raw []byte) ([]CommandReceipt, error) {
	if isNull(raw) {
		return nil, invalidRequest()
	}
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, invalidRequest()
	}
	commands := make([]CommandReceipt, 0, len(rows))
	for _, row := range rows {
		object, err := decodeFrame(row)
		if err != nil {
			return nil, err
		}
		if exact(object, "id", "request_digest", "accepted_revision", "state", "result_code") != nil {
			return nil, invalidRequest()
		}
		idText, err := textField(object, "id")
		if err != nil {
			return nil, err
		}
		id, err := ParseOperationID(idText)
		if err != nil {
			return nil, err
		}
		digest, err := textField(object, "request_digest")
		if err != nil {
			return nil, err
		}
		revisionText, err := textField(object, "accepted_revision")
		if err != nil {
			return nil, err
		}
		revision, err := ParseRevision(revisionText)
		if err != nil {
			return nil, err
		}
		state, err := textField(object, "state")
		if err != nil {
			return nil, err
		}
		resultCode, err := textField(object, "result_code")
		if err != nil {
			return nil, err
		}
		command := CommandReceipt{ID: id, RequestDigest: digest, AcceptedRevision: revision, State: state, ResultCode: resultCode}
		if command.Validate() != nil {
			return nil, invalidRequest()
		}
		commands = append(commands, command)
	}
	return commands, nil
}

func decodeAutoPolicy(raw []byte) (AutoPolicy, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return AutoPolicy{}, err
	}
	if exact(object, "enabled") != nil {
		return AutoPolicy{}, invalidRequest()
	}
	enabled, err := boolean(object["enabled"])
	if err != nil {
		return AutoPolicy{}, err
	}
	return AutoPolicy{Enabled: enabled}, nil
}

func decodeManualStop(raw []byte) (ManualStopStatus, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return ManualStopStatus{}, err
	}
	if exact(object, "operation_id", "core", "stop_elapsed_ms", "force") != nil {
		return ManualStopStatus{}, invalidRequest()
	}
	operationText, err := textField(object, "operation_id")
	if err != nil {
		return ManualStopStatus{}, err
	}
	operation, err := ParseOperationID(operationText)
	if err != nil {
		return ManualStopStatus{}, err
	}
	core, err := decodeIdentity(object["core"])
	if err != nil {
		return ManualStopStatus{}, err
	}
	status := ManualStopStatus{OperationID: operation, Core: core}
	if elapsedRaw, null, err := nullableField(object, "stop_elapsed_ms"); err != nil {
		return ManualStopStatus{}, err
	} else if !null {
		elapsed, err := uintValue(elapsedRaw, 64)
		if err != nil {
			return ManualStopStatus{}, err
		}
		status.StopElapsedMS = &elapsed
	}
	force, err := decodeForce(object["force"])
	if err != nil {
		return ManualStopStatus{}, err
	}
	status.Force = force
	if status.Validate() != nil {
		return ManualStopStatus{}, invalidRequest()
	}
	return status, nil
}

func decodeForce(raw []byte) (ForceAvailability, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return ForceAvailability{}, err
	}
	kind, err := textField(object, "kind")
	if err != nil {
		return ForceAvailability{}, err
	}
	switch kind {
	case ForceEligible:
		if exact(object, "kind") != nil {
			return ForceAvailability{}, invalidRequest()
		}
		return ForceAvailability{Kind: kind}, nil
	case ForceBlocked:
		if exact(object, "kind", "code") != nil {
			return ForceAvailability{}, invalidRequest()
		}
		code, err := textField(object, "code")
		if err != nil {
			return ForceAvailability{}, err
		}
		force := ForceAvailability{Kind: kind, Code: code}
		if force.Validate() != nil {
			return ForceAvailability{}, invalidRequest()
		}
		return force, nil
	default:
		return ForceAvailability{}, invalidRequest()
	}
}

func decodeIdentity(raw []byte) (Identity, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return Identity{}, err
	}
	if exact(object, "pid", "started_at") != nil {
		return Identity{}, invalidRequest()
	}
	pid, err := uintValue(object["pid"], 32)
	if err != nil {
		return Identity{}, err
	}
	started, err := intValue(object["started_at"], 64)
	if err != nil {
		return Identity{}, err
	}
	identity := Identity{PID: uint32(pid), StartedAt: started}
	if identity.Validate() != nil {
		return Identity{}, invalidRequest()
	}
	return identity, nil
}

func decodeBuild(raw []byte) (Build, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return Build{}, err
	}
	if exact(object, "version", "commit", "code_sha256", "binary_sha256", "build_id") != nil {
		return Build{}, invalidRequest()
	}
	version, err := textField(object, "version")
	if err != nil {
		return Build{}, err
	}
	commit, err := textField(object, "commit")
	if err != nil {
		return Build{}, err
	}
	code, err := textField(object, "code_sha256")
	if err != nil {
		return Build{}, err
	}
	binary, err := textField(object, "binary_sha256")
	if err != nil {
		return Build{}, err
	}
	buildID, err := textField(object, "build_id")
	if err != nil {
		return Build{}, err
	}
	build := Build{Version: version, Commit: commit, CodeSHA256: code, BinarySHA256: binary, BuildID: buildID}
	if build.Validate() != nil {
		return Build{}, invalidRequest()
	}
	return build, nil
}

func decodeManagerIPC(raw []byte) (ManagerIPC, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return ManagerIPC{}, err
	}
	if exact(object, "major", "minor") != nil {
		return ManagerIPC{}, invalidRequest()
	}
	major, err := uintValue(object["major"], 32)
	if err != nil {
		return ManagerIPC{}, err
	}
	minor, err := uintValue(object["minor"], 32)
	if err != nil {
		return ManagerIPC{}, err
	}
	ipc := ManagerIPC{Major: uint32(major), Minor: uint32(minor)}
	if ipc.Validate() != nil {
		return ManagerIPC{}, invalidRequest()
	}
	return ipc, nil
}

func decodeFormatSet(raw []byte) (FormatSet, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return FormatSet{}, err
	}
	if exact(object, "config_toml", "router_json", "credentials", "session_binding", "migration_ledger_sha256") != nil {
		return FormatSet{}, invalidRequest()
	}
	configTOML, err := textField(object, "config_toml")
	if err != nil {
		return FormatSet{}, err
	}
	routerJSON, err := textField(object, "router_json")
	if err != nil {
		return FormatSet{}, err
	}
	credentials, err := textField(object, "credentials")
	if err != nil {
		return FormatSet{}, err
	}
	sessionBinding, err := textField(object, "session_binding")
	if err != nil {
		return FormatSet{}, err
	}
	ledger, err := textField(object, "migration_ledger_sha256")
	if err != nil {
		return FormatSet{}, err
	}
	formats := FormatSet{ConfigTOML: configTOML, RouterJSON: routerJSON, Credentials: credentials, SessionBinding: sessionBinding, MigrationLedgerSHA256: ledger}
	if formats.Validate() != nil {
		return FormatSet{}, invalidRequest()
	}
	return formats, nil
}

func decodePairing(raw []byte) (Pairing, error) {
	object, err := decodeFrame(raw)
	if err != nil {
		return Pairing{}, err
	}
	if exact(object, "source_build_id", "evidence") != nil {
		return Pairing{}, invalidRequest()
	}
	source, err := textField(object, "source_build_id")
	if err != nil {
		return Pairing{}, err
	}
	evidence, err := textField(object, "evidence")
	if err != nil {
		return Pairing{}, err
	}
	pairing := Pairing{SourceBuildID: source, Evidence: evidence}
	if pairing.Validate() != nil {
		return Pairing{}, invalidRequest()
	}
	return pairing, nil
}
