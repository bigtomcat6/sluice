package verify

import (
	"crypto/sha256"
	"encoding/json"
	"hard-audit-v3-go/internal/contract"
)

type registrySnapshot struct {
	SchemaID              string                                 `json:"schema_id"`
	ExpectedBuild         Observation                            `json:"expected_build"`
	ManifestSHA256        *string                                `json:"manifest_sha256"`
	InputSHA256           *string                                `json:"input_sha256"`
	SignatureBinding      *contract.PublicBinding                `json:"signature_binding"`
	SignerProvenance      *signerProvenance                      `json:"signer_provenance"`
	ProviderBindings      []contract.ProviderBinding             `json:"provider_bindings"`
	ReplacementAuthority  *contract.ProviderReplacementAuthority `json:"replacement_authority"`
	IncidentUTC           *string                                `json:"incident_utc"`
	IncidentSHA256        *string                                `json:"incident_sha256"`
	LegacyAnchors         []legacyAnchor                         `json:"legacy_anchors"`
	IncidentApproval      *incidentApproval                      `json:"incident_approval"`
	ClockAuthority        *clockAuthority                        `json:"clock_authority"`
	RequestReceipts       []contract.RequestReceipt              `json:"request_receipts"`
	LedgerHistoryAnchor   *contract.LedgerPredecessor            `json:"ledger_history_anchor"`
	LedgerPredecessor     *contract.LedgerPredecessor            `json:"ledger_predecessor"`
	LedgerPhaseRecords    []contract.LedgerPhaseRecord           `json:"ledger_phase_records"`
	LedgerNineIndexSHA256 *string                                `json:"ledger_nine_index_sha256"`
}

// No exported mutable authority or borrowed raw bytes. A Registry value may be
// shared across calls; only this package can reach its private owned snapshot.
type Registry struct {
	valid        bool
	digest       contract.Digest
	snapshot     registrySnapshot
	observation  Observation
	identityCode contract.Code
}

func (r Registry) Digest() contract.Digest { return r.digest }
func NewRegistry(raw []byte, pinnedDigest contract.Digest, observation Observation) (Registry, contract.Code) {
	// Parse before conversion: json.Unmarshal alone would erase duplicate keys,
	// repair invalid UTF-8 and silently supply missing mandatory zero values.
	v, code := contract.ParseCJ2(raw, contract.Limits{Bytes: 1048576, Depth: 32, StringBytes: 349528})
	if code != "" {
		if code == contract.EBounds {
			return Registry{}, code
		}
		return Registry{}, contract.ESchema
	}
	if code = contract.ValidateDocument("HAI_GO_REGISTRY_V3", v); code != "" {
		return Registry{}, contract.ESchema
	}
	digest := sha256.Sum256(raw)
	if digest != pinnedDigest {
		return Registry{}, contract.EDigest
	}
	// Conversion of already closed, canonical, typed bytes into a fresh concrete
	// snapshot allocates every string, pointer and nested slice; no raw alias or
	// generic trusted bag survives. Stdlib's internal reflection is not a direct
	// business reflect import or a schema admission mechanism.
	var snapshot registrySnapshot
	if json.Unmarshal(raw, &snapshot) != nil {
		return Registry{}, contract.ESchema
	}
	r := Registry{valid: true, digest: digest, snapshot: snapshot, observation: observation}
	if observation != snapshot.ExpectedBuild {
		r.identityCode = contract.EVerifierIdentity
	}
	return r, r.identityCode
}
