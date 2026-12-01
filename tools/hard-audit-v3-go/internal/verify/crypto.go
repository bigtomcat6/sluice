package verify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"hard-audit-v3-go/internal/contract"
)

func verifyEd(pub, msg, sig []byte) contract.Code {
	// Defensive rejection of the known PUBLIC identity-R encoding only.
	// This is not point arithmetic or restoration of Go/V2 library equivalence;
	// operational GO_BOUNDARY compatibility remains explicitly blocked.
	identityR := [32]byte{1}
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize || bytes.Equal(sig[:32], identityR[:]) || !ed25519.Verify(pub, msg, sig) {
		return contract.ESignature
	}
	return ""
}
func checkSignatures(d documents, members []contract.Member, m contract.ManifestDocument, s registrySnapshot) contract.Code {
	bad := contract.ESignature
	b := s.SignatureBinding
	p := s.SignerProvenance
	if b == nil || p == nil || p.PublicBinding != *b || d.signatures.PublicBinding != *b || p.GenerationAPI != "crypto/ed25519.GenerateKey" || p.KeyLifecycle != "EXTERNAL_EPHEMERAL_RUN_SIGNER" {
		return bad
	}
	if observedDigest(p.ProducerSourceSHA256) == nil || observedDigest(p.SourceEvidenceSHA256) == nil || observedDigest(p.ProductionReceiptSHA256) == nil {
		return bad
	}
	if b.AuditID != m.AuditID || b.Candidate != m.Candidate || b.PackageSHA256 != m.PackageSHA256 || b.RunID != d.goDoc.RunID || b.CaseID != d.goDoc.CaseID || b.BoundaryUTC != d.goDoc.BoundaryUTC {
		return bad
	}
	if d.identity.Candidate != b.Candidate || d.identity.PackageSHA256 != b.PackageSHA256 || d.clock.Candidate != b.Candidate || d.clock.PackageSHA256 != b.PackageSHA256 || d.provider.AuditID != b.AuditID {
		return bad
	}
	pub, err := base64.StdEncoding.Strict().DecodeString(b.PublicKey)
	if err != nil || len(pub) != 32 || digestString(sha256.Sum256(pub)) != b.PublicKeySHA256 {
		return bad
	}
	if len(d.signatures.Proofs) != 2 {
		return bad
	}
	for i, name := range []string{"cumulative-ledger.json", "go-boundary.json"} {
		proof := d.signatures.Proofs[i]
		if proof.SignatureHeader != b.SignatureHeader || proof.PayloadName != name || proof.Algorithm != "ED25519_PURE" {
			return bad
		}
		var payload []byte
		for _, member := range members {
			if member.LogicalName == name {
				payload = member.Data
			}
		}
		if payload == nil || proof.PayloadSHA256 != digestString(sha256.Sum256(payload)) {
			return bad
		}
		sig, err := base64.StdEncoding.Strict().DecodeString(proof.Signature)
		if err != nil || len(sig) != 64 {
			return bad
		}
		msg := append([]byte("T18_GO_SIGNED_PAYLOAD_V2\x00"), payload...)
		if verifyEd(pub, msg, sig) != "" {
			return bad
		}
	}
	return ""
}
