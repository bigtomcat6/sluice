// Package contract contains only deterministic, owned byte/value contracts.
package contract

type Digest [32]byte
type Code string

const (
	ESchema               Code = "E_SCHEMA"
	ECanonical            Code = "E_CANONICAL"
	EDigest               Code = "E_DIGEST"
	EBounds               Code = "E_BOUNDS"
	ELink                 Code = "E_LINK"
	ESourceChanged        Code = "E_SOURCE_CHANGED"
	ECredentialPattern    Code = "E_CREDENTIAL_PATTERN"
	ESignature            Code = "E_SIGNATURE"
	EVerifierIdentity     Code = "E_VERIFIER_IDENTITY"
	EProvenance           Code = "E_PROVENANCE"
	ETimePrecision        Code = "E_TIME_PRECISION"
	EReviewPending        Code = "E_REVIEW_PENDING"
	EArchitectureFailure  Code = "E_ARCHITECTURE_FAILURE"
	EProduct              Code = "E_PRODUCT"
	EWindowMissed         Code = "E_WINDOW_MISSED"
	EEngineError          Code = "E_ENGINE_ERROR"
	ECandidateInvalidated Code = "E_CANDIDATE_INVALIDATED"
	ECleanupCustody       Code = "E_CLEANUP_CUSTODY"
	EUpstreamTransient    Code = "E_UPSTREAM_TRANSIENT"
	EUpstreamAuth         Code = "E_UPSTREAM_AUTH"
	EHarness              Code = "E_HARNESS"
	ECancelled            Code = "E_CANCELLED"
	EUnknown              Code = "E_UNKNOWN"
)
