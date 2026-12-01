// Package verify contains value-only audit evaluation; transport and operational
// admission are deliberately outside this package.
package verify

import "hard-audit-v3-go/internal/contract"

type Instant struct {
	Seconds int64
	Nanos   uint32
}

// Observation is supplied by the external launcher, never measured here. Zero
// is absent; invalid nonzero observations remain representable for rejection.
type Observation struct {
	VerifierSourceSHA256       string `json:"verifier_source_sha256"`
	VerifierExecutableSHA256   string `json:"verifier_executable_sha256"`
	ToolchainManifestSHA256    string `json:"toolchain_manifest_sha256"`
	DependenciesManifestSHA256 string `json:"dependencies_manifest_sha256"`
	BuildInputSHA256           string `json:"build_input_sha256"`
	GoVersion                  string `json:"go_version"`
	PlatformOS                 string `json:"platform_os"`
	PlatformArch               string `json:"platform_arch"`
	BuildMode                  string `json:"build_mode"`
	CGOEnabled                 uint64 `json:"cgo_enabled"`
	// Restrictive raw-presence/type failure, never decoded from JSON authority.
	invalid bool
}

// InvalidObservation preserves honest typed measurements but can only remove
// identity eligibility. Null/absent Observation remains the unmarked zero value.
func InvalidObservation(o Observation) Observation { o.invalid = true; return o }

type Check struct {
	Check  string
	Result string
}
type Projection struct {
	Checks         [8]Check
	ErrorCodes     []contract.Code
	ManifestState  string
	ManifestSHA256 *contract.Digest
	InputDigest    contract.Digest
}
type Report struct {
	SchemaID                                                                              string
	VerifierSourceSHA256, ScriptSHA256, VerifierExecutableSHA256, InterpreterSHA256       *contract.Digest
	DependenciesManifestSHA256, ToolchainManifestSHA256, BuildInputSHA256, RegistrySHA256 *contract.Digest
	VerifierVersion, ExecutionKind                                                        string
	RuntimeVersion, PlatformOS, PlatformArch                                              *string
	IdentityOrigin, IdentityState, AdmissionScope                                         string
	ManifestSHA256                                                                        *contract.Digest
	ManifestState                                                                         string
	InputDigest, ReportSHA256                                                             contract.Digest
	ExitCode                                                                              uint8
	Result                                                                                string
	Checks                                                                                [8]Check
	ErrorCodes                                                                            []contract.Code
	// Separately retained semantic errors: Project must not filter errors by name.
	semanticCodes []contract.Code
	comparable    bool
}

type signerProvenance struct {
	SchemaID                string                 `json:"schema_id"`
	PublicBinding           contract.PublicBinding `json:"public_binding"`
	ProducerSourceSHA256    string                 `json:"producer_source_sha256"`
	SourceEvidenceSHA256    string                 `json:"source_evidence_sha256"`
	ProductionReceiptSHA256 string                 `json:"production_receipt_sha256"`
	GenerationAPI           string                 `json:"generation_api"`
	KeyLifecycle            string                 `json:"key_lifecycle"`
}
type legacyAnchor struct {
	Ordinal                        uint64 `json:"ordinal"`
	Case                           string `json:"case"`
	Target                         string `json:"target"`
	RecordSHA256                   string `json:"record_sha256"`
	OriginalSignatureReceiptSHA256 string `json:"original_signature_receipt_sha256"`
	VerificationReceiptSHA256      string `json:"verification_receipt_sha256"`
	TimeUTC                        string `json:"time_utc"`
	Candidate                      string `json:"candidate"`
	PackageSHA256                  string `json:"package_sha256"`
}
type incidentApproval struct {
	GateRecords      []contract.GateApproval      `json:"gate_records"`
	InventoryRecords []contract.InventoryApproval `json:"inventory_records"`
	HumanReceipt     contract.HumanReceipt        `json:"human_receipt"`
}
type clockAuthority struct {
	BoundaryUTC string                         `json:"boundary_utc"`
	Weekday     uint64                         `json:"weekday"`
	Band        string                         `json:"band"`
	SourceClock contract.SourceClockProvenance `json:"source_clock"`
}
