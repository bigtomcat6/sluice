package upstream

import "net/http"

// ApplyProjectedFailure reapplies this package's existing finite failure policy
// to one class and evidence pair established by an independent, already-bounded
// error-unit reader. It never reads a body: the caller supplies only the typed
// projection, so no raw text can choose or widen a class here.
//
// The result is exactly what classify and finalize establish for the same
// class/evidence over the Go reader: the fixed scope and penalty for the class,
// the ambiguous-403 restriction, and the fallback eligibility of the supplied
// envelope kind and status. A projection without both a class and evidence
// establishes nothing, so an incomplete bridge result can never be rendered as
// vendor evidence.
func ApplyProjectedFailure(class FailureClass, evidence FailureEvidence, ambiguous403 bool, kind ErrorEnvelopeKind, status int) Failure {
	if class == FailureNone || class > FailureQuota ||
		evidence == EvidenceNone || evidence > EvidenceNativeProtocol {
		return Failure{}
	}
	failure := normalizeFailure(Failure{
		Class:        class,
		Evidence:     evidence,
		Ambiguous403: ambiguous403,
	})
	return finalizeFailure(failure, kind, status)
}

// AcceptsProjectedInsufficientCredits applies the frozen official-upstream,
// actual-400 and veto/quota gates to the payload-only denial shape projected by
// an independent reader. The projection proves only the exact code, type and
// message in one owning object; provider identity, the actual status and the
// finite class remain here and are never sent to the projection.
func (c FailureClassifier) AcceptsProjectedInsufficientCredits(status int, failure Failure, shape bool) bool {
	return shape &&
		c.commandCode &&
		status == http.StatusBadRequest &&
		!isVetoClass(failure.Class) &&
		failure.Class != FailureQuota
}
