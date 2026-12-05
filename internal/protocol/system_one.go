package protocol

import (
	"encoding/json"
	"math"
)

// System One question types recognized by the fixed native profile. A
// question of any other type is unsupported rather than forwarded unchecked.
const (
	systemOneChoice = "choice"
	systemOneScore  = "score"
	systemOneNoul   = "noul"
)

// SystemOneUpstreamCloudflare is the saved System One upstream-format value
// for the Cloudflare Workers AI generic /ai/run envelope. The model wire body
// is {"model":...,"input":{"state":...,"questions":...}} and a successful
// HTTP response is the Cloudflare v4 platform envelope carrying the ordinary
// System One answer in result.
const SystemOneUpstreamCloudflare = "cloudflare-workers-ai"

// ValidateSystemOneRequest strictly validates one native System One request:
//
//	{"model": string, "state": string|object|array, "questions": {name: question}}
//
// state is opaque JSON and keeps its original tokens. Only the top-level
// model/state/questions members and the question type/instructions/criteria
// members are part of the supported profile; extensions and every stream field
// are rejected before a target can send. The validator never rewrites the
// caller's body.
func ValidateSystemOneRequest(body []byte) error {
	return ValidateSystemOneRequestWithin(body, maxRequestBytes)
}

// ValidateSystemOneRequestWithin is ValidateSystemOneRequest for a request
// whose HTTP edge admitted a body up to limit bytes. The structural scan keeps
// its fixed 8 MiB-era member and token budgets.
func ValidateSystemOneRequestWithin(body []byte, limit int64) error {
	if limit <= 0 {
		limit = maxRequestBytes
	}
	if err := checkDocument(body, limit); err != nil {
		return err
	}
	top, err := decodeObject(body, "request")
	if err != nil {
		return err
	}
	if top.has("stream") {
		return unsupportedf("stream is not supported")
	}
	if len(restOf(top, "model", "state", "questions")) > 0 {
		return unsupportedf("request contains an unsupported field")
	}

	rawModel, ok := top.get("model")
	if !ok {
		return errorf(CodeMissingModel, "request names no model")
	}
	model, err := decodeString(rawModel, "model")
	if err != nil {
		return err
	}
	if model == "" {
		return errorf(CodeMissingModel, "request names no model")
	}

	state, ok := top["state"]
	if !ok {
		return invalidf("state is required")
	}
	if !systemOneValueKind(state, false) {
		return invalidf("state must be a string, object or array")
	}

	rawQuestions, ok := top["questions"]
	if !ok {
		return invalidf("questions is required")
	}
	questions, err := decodeObject(rawQuestions, "questions")
	if err != nil {
		return err
	}
	if len(questions) == 0 {
		return invalidf("questions must not be empty")
	}
	for _, raw := range questions {
		if err := validateSystemOneQuestion(raw); err != nil {
			return err
		}
	}
	return nil
}

func validateSystemOneQuestion(raw json.RawMessage) error {
	question, err := decodeObject(raw, "question")
	if err != nil {
		return err
	}
	if len(restOf(question, "type", "instructions", "criteria")) > 0 {
		return unsupportedf("question contains an unsupported field")
	}
	rawType, ok := question.get("type")
	if !ok {
		return invalidf("question type must be present")
	}
	kind, err := decodeString(rawType, "question type")
	if err != nil {
		return err
	}
	if kind == "" {
		return invalidf("question type is empty")
	}
	switch kind {
	case systemOneChoice, systemOneScore, systemOneNoul:
	default:
		return unsupportedf("question type is not supported")
	}
	if instructions, ok := question.get("instructions"); ok && !systemOneValueKind(instructions, true) {
		return invalidf("question instructions must be a string, object, array or null")
	}

	criteria, hasCriteria := question.get("criteria")
	switch kind {
	case systemOneChoice:
		if !hasCriteria || firstByte(criteria) != '{' {
			return invalidf("choice question requires object criteria")
		}
		options, err := decodeObject(criteria, "criteria")
		if err != nil {
			return err
		}
		if len(options) == 0 || len(options) > 255 {
			return invalidf("choice criteria must contain between 1 and 255 members")
		}
		for _, option := range options {
			if !systemOneValueKind(option, true) {
				return invalidf("choice criteria values must be strings, objects, arrays or null")
			}
		}
	case systemOneScore:
		if !hasCriteria || firstByte(criteria) != '[' {
			return invalidf("score question requires array criteria")
		}
		if _, err := decodeArrayCount(criteria, 10, "score criteria"); err != nil {
			return err
		}
	case systemOneNoul:
		if hasCriteria && firstByte(criteria) != '{' {
			return invalidf("noul criteria must be an object")
		}
	}
	return nil
}

// systemOneValueKind reports whether raw is one of the open JSON value kinds the
// System One request schema accepts for a field. The structural scan has already
// proven the document is strict JSON, so its first token identifies the kind.
func systemOneValueKind(raw json.RawMessage, allowNull bool) bool {
	switch firstByte(raw) {
	case '"', '{', '[':
		return true
	case 'n':
		return allowNull && isNull(raw)
	default:
		return false
	}
}

// ValidateSystemOneResponse strictly validates the answers of one complete
// native System One answer. A non-null top-level error is a failed upstream
// representation. model and usage are observations, not answer validity: a
// malformed one does not turn valid answers into a failure, and no answer,
// type, confidence, model, finish reason or usage is synthesized.
func ValidateSystemOneResponse(body []byte) error {
	if err := checkDocument(body, maxResponseBytes); err != nil {
		return err
	}
	top, err := decodeObject(body, "answer")
	if err != nil {
		return err
	}
	if _, failed := top.get("error"); failed {
		return errorf(CodeUpstreamFailed, "answer reports an error")
	}

	rawAnswers, ok := top["answers"]
	if !ok {
		return invalidf("answers is required")
	}
	answers, err := decodeObject(rawAnswers, "answers")
	if err != nil {
		return err
	}
	if len(answers) == 0 {
		return invalidf("answers must not be empty")
	}
	for _, raw := range answers {
		if err := validateSystemOneAnswer(raw); err != nil {
			return err
		}
	}
	return nil
}

// UnwrapSystemOneCloudflareResponse extracts the raw model result from one
// successful Cloudflare v4 platform response. Only the platform success flag,
// the errors array and the result member are interpreted; platform messages,
// error text and every other platform member are ignored and never returned.
// A false success flag, a non-empty errors array or an absent/null result is a
// failed upstream representation, not an answer. The result bytes are returned
// unchanged so the ordinary System One validator can decide whether they are a
// supported answer, and a valid usage observation is preserved.
func UnwrapSystemOneCloudflareResponse(body []byte) ([]byte, error) {
	if err := checkDocument(body, maxResponseBytes); err != nil {
		return nil, err
	}
	top, err := decodeObject(body, "answer")
	if err != nil {
		return nil, err
	}
	rawSuccess, ok := top.get("success")
	if !ok {
		return nil, invalidf("answer is not a Cloudflare platform envelope")
	}
	success, err := decodeBool(rawSuccess, "success")
	if err != nil {
		return nil, err
	}
	if !success {
		return nil, errorf(CodeUpstreamFailed, "answer reports an error")
	}
	rawErrors, ok := top.get("errors")
	if !ok {
		return nil, invalidf("answer has no errors member")
	}
	errors, err := decodeArray(rawErrors, "errors")
	if err != nil {
		return nil, err
	}
	if len(errors) > 0 {
		return nil, errorf(CodeUpstreamFailed, "answer reports an error")
	}
	result, ok := top.get("result")
	if !ok {
		return nil, invalidf("answer has no result")
	}
	return append([]byte(nil), result...), nil
}

func validateSystemOneAnswer(raw json.RawMessage) error {
	answer, err := decodeObject(raw, "answer")
	if err != nil {
		return err
	}
	if _, err := answer.str("type", "answer type"); err != nil {
		return err
	}

	choice := ""
	if rawChoice, ok := answer.get("choice"); ok {
		if choice, err = decodeString(rawChoice, "answer choice"); err != nil {
			return err
		}
	}
	hasScore := false
	hasNoul := false
	for _, number := range []struct {
		key string
		has *bool
	}{
		{"score", &hasScore},
		{"noul", &hasNoul},
		{"confidence", nil},
	} {
		rawNumber, ok := answer.get(number.key)
		if !ok {
			continue
		}
		if _, err := systemOneNumber(rawNumber, number.key); err != nil {
			return err
		}
		if number.has != nil {
			*number.has = true
		}
	}
	if choice == "" && !hasScore && !hasNoul {
		return invalidf("answer contains no choice, score or noul")
	}

	if rawProbabilities, ok := answer.get("probabilities"); ok {
		probabilities, err := decodeObject(rawProbabilities, "probabilities")
		if err != nil {
			return err
		}
		for _, value := range probabilities {
			p, err := systemOneNumber(value, "probability")
			if err != nil {
				return err
			}
			if p < 0 || p > 1 {
				return invalidf("probability is outside the unit interval")
			}
		}
	}
	return nil
}

// systemOneNumber parses a JSON number token without letting a non-finite value
// masquerade as an answer or probability.
func systemOneNumber(raw json.RawMessage, what string) (float64, error) {
	n, err := decodeNumber(raw, what)
	if err != nil {
		return 0, err
	}
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, invalidf("%s is not a finite JSON number", what)
	}
	return f, nil
}

// systemOneError is the router-owned error envelope: no vendor error schema,
// status-derived text or upstream prose is guessed or passed through.
func systemOneError(info ErrorInfo) []byte {
	body, _ := marshal(obj().set("error", obj().
		set("code", info.Type).
		set("message", info.Message)))
	return body
}

// decisionError is the shared decision-client error envelope.
func decisionError(info ErrorInfo) []byte {
	return systemOneError(info)
}
