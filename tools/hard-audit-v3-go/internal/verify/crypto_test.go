package verify

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"math/big"
	"testing"
)

// Published RFC8032 seeds only. Never production generation or operational keys.
var vectors = []struct{ seed, pub, msg, sig string }{
	{"9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60", "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a", "", "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"},
	{"4ccd089b28ff96da9db6c346ec114e0f5b8a319f35aba624da8cf6ed4fb8a6fb", "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c", "72", "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00"},
	{"c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7", "fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025", "af82", "6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a"},
}

func unhex(s string) []byte { b, _ := hex.DecodeString(s); return b }

// Test-only scalar formula for the PUBLIC RFC8032 TEST3 seed, not point
// arithmetic or a production signer: r=0, R=identity, S=H(R,A,M)*a mod L.
func identityRTest(message []byte) []byte {
	le := func(raw []byte) *big.Int {
		b := append([]byte(nil), raw...)
		for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
			b[i], b[j] = b[j], b[i]
		}
		return new(big.Int).SetBytes(b)
	}
	h := sha512.Sum512(unhex(vectors[2].seed))
	h[0] &= 248
	h[31] &= 63
	h[31] |= 64
	sig := make([]byte, 64)
	sig[0] = 1
	k := sha512.Sum512(append(append(append([]byte(nil), sig[:32]...), unhex(vectors[2].pub)...), message...))
	l, _ := new(big.Int).SetString("1000000000000000000000000000000014def9dea2f79cd65812631a5cf5d3ed", 16)
	s := new(big.Int).Mod(new(big.Int).Mul(le(k[:]), le(h[:32])), l).Bytes()
	for i := range s {
		sig[32+i] = s[len(s)-1-i]
	}
	return sig
}
func TestEd25519Compatibility(t *testing.T) {
	for i, v := range vectors {
		t.Run(string(rune('1'+i)), func(t *testing.T) {
			k := ed25519.NewKeyFromSeed(unhex(v.seed))
			pub := unhex(v.pub)
			msg := unhex(v.msg)
			sig := unhex(v.sig)
			if !bytes.Equal(k[32:], pub) || !bytes.Equal(ed25519.Sign(k, msg), sig) || verifyEd(pub, msg, sig) != "" {
				t.Fatal("RFC vector")
			}
			if verifyEd(pub, append(msg, 0), sig) != contract.ESignature {
				t.Fatal("message mutation")
			}
		})
	}
	t.Run("lengths_and_signatures", func(t *testing.T) {
		v := vectors[0]
		pub, sig := unhex(v.pub), unhex(v.sig)
		for _, p := range [][]byte{nil, pub[:31], append(append([]byte(nil), pub...), 0)} {
			if verifyEd(p, nil, sig) != contract.ESignature {
				t.Fatal("key length")
			}
		}
		badS := append([]byte(nil), sig...)
		for i := 32; i < 64; i++ {
			badS[i] = 255
		}
		badR := append([]byte(nil), sig...)
		for i := 0; i < 32; i++ {
			badR[i] = 255
		}
		for _, s := range [][]byte{nil, sig[:63], append(append([]byte(nil), sig...), 0), make([]byte, 64), badS, badR} {
			if verifyEd(pub, nil, s) != contract.ESignature {
				t.Fatal("signature accepted")
			}
		}
	})
	t.Run("ph_context", func(t *testing.T) {
		k := ed25519.NewKeyFromSeed(unhex(vectors[2].seed))
		msg := []byte("T18_GO_SIGNED_PAYLOAD_V2\x00{}")
		h := sha512.Sum512(msg)
		ph, err := k.Sign(nil, h[:], &ed25519.Options{Hash: crypto.SHA512})
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := k.Sign(nil, msg, &ed25519.Options{Context: "T18"})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range [][]byte{ph, ctx} {
			if verifyEd(k[32:], msg, s) != contract.ESignature {
				t.Fatal("non-Pure accepted")
			}
		}
	})
	c := testfixture.GoBoundary(1)
	t.Run("equation_valid_identity_R_intact_provenance", func(t *testing.T) {
		b, code := contract.ParseBundle(c.Bundle)
		if code != "" {
			t.Fatal(code)
		}
		original := trusted(t, c)
		for _, m := range b.Members {
			if m.LogicalName != "go-boundary.json" {
				continue
			}
			message := append([]byte("T18_GO_SIGNED_PAYLOAD_V2\x00"), m.Data...)
			sig := identityRTest(message)
			if !ed25519.Verify(unhex(vectors[2].pub), message, sig) {
				t.Fatal("expected actual Go stdlib acceptance; revisit compatibility gate")
			}
			t.Log("PUBLIC_RFC8032_TEST3: Go stdlib accepts equation-valid identity R; BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY")
			modified := repack(t, c, "signatures.json", []string{"proofs", "##", "signature"}, contract.StringValue(base64.StdEncoding.EncodeToString(sig)))
			reg := trusted(t, modified)
			if *reg.snapshot.SignatureBinding != *original.snapshot.SignatureBinding || *reg.snapshot.SignerProvenance != *original.snapshot.SignerProvenance {
				t.Fatal("binding/provenance changed")
			}
			r := VerifyBundle(modified.Bundle, reg)
			if r.Checks[2].Result != "PASS" || r.Checks[3].Result != "PASS" || r.Checks[4].Result != "REJECT" || !hasCode(r, contract.ESignature) {
				t.Fatal("known unsafe composite acceptance", r.Checks, r.ErrorCodes)
			}
		}
	})
	t.Run("fixture_proof_derivation", func(t *testing.T) {
		for attempt := uint8(1); attempt <= 3; attempt++ {
			b, _ := contract.ParseBundle(testfixture.GoBoundary(attempt).Bundle)
			var doc contract.Ed25519Signatures
			for _, m := range b.Members {
				if m.LogicalName == "signatures.json" {
					decodeTest(t, m.Data, &doc)
				}
			}
			for _, proof := range doc.Proofs {
				for _, m := range b.Members {
					if m.LogicalName == proof.PayloadName {
						expected := ed25519.Sign(ed25519.NewKeyFromSeed(unhex(vectors[2].seed)), append([]byte("T18_GO_SIGNED_PAYLOAD_V2\x00"), m.Data...))
						actual, err := base64.StdEncoding.Strict().DecodeString(proof.Signature)
						if err != nil || !bytes.Equal(expected, actual) {
							t.Fatal("independent public-seed proof derivation", attempt, proof.PayloadName)
						}
					}
				}
			}
		}
	})
	t.Run("intact_approved_key_bad_R_S_ph_context", func(t *testing.T) {
		b, _ := contract.ParseBundle(c.Bundle)
		var payload []byte
		for _, m := range b.Members {
			if m.LogicalName == "go-boundary.json" {
				payload = m.Data
			}
		}
		key := ed25519.NewKeyFromSeed(unhex(vectors[2].seed))
		message := append([]byte("T18_GO_SIGNED_PAYLOAD_V2\x00"), payload...)
		pure := ed25519.Sign(key, message)
		badR := append([]byte(nil), pure...)
		badS := append([]byte(nil), pure...)
		for i := 0; i < 32; i++ {
			badR[i] = 255
			badS[i+32] = 255
		}
		hash := sha512.Sum512(message)
		ph, err := key.Sign(nil, hash[:], &ed25519.Options{Hash: crypto.SHA512})
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := key.Sign(nil, message, &ed25519.Options{Context: "T18"})
		if err != nil {
			t.Fatal(err)
		}
		for _, sig := range [][]byte{badR, badS, ph, ctx} {
			m := repack(t, c, "signatures.json", []string{"proofs", "##", "signature"}, contract.StringValue(base64.StdEncoding.EncodeToString(sig)))
			r := VerifyBundle(m.Bundle, trusted(t, m))
			if r.Checks[2].Result != "PASS" || r.Checks[4].Result != "REJECT" || !hasCode(r, contract.ESignature) {
				t.Fatal("prohibited signature under intact pinned key/provenance", r.ErrorCodes)
			}
		}
	})
	for _, field := range []string{"signer_id", "scope", "audit_id", "run_id", "case_id", "candidate", "package_sha256", "boundary_utc", "created_utc", "public_key", "public_key_sha256"} {
		t.Run("binding_"+field, func(t *testing.T) {
			r := trusted(t, c)
			b := r.snapshot.SignatureBinding
			switch field {
			case "signer_id":
				b.SignerID = "audit-run-" + hex.EncodeToString(make([]byte, 16))
			case "scope":
				b.Scope = "OR"
			case "audit_id":
				b.AuditID = "AUDIT-" + hex.EncodeToString(make([]byte, 16))
			case "run_id":
				b.RunID = hex.EncodeToString(make([]byte, 16))
			case "case_id":
				b.CaseID = "other"
			case "candidate":
				b.Candidate = hex.EncodeToString(make([]byte, 20))
			case "package_sha256":
				b.PackageSHA256 = hex.EncodeToString(make([]byte, 32))
			case "boundary_utc":
				b.BoundaryUTC = "2026-10-06T00:00:00Z"
			case "created_utc":
				b.CreatedUTC = "2026-10-06T00:00:00Z"
			case "public_key":
				b.PublicKey = base64.StdEncoding.EncodeToString(unhex(vectors[0].pub))
			case "public_key_sha256":
				b.PublicKeySHA256 = hex.EncodeToString(make([]byte, 32))
			}
			r.snapshot.SignerProvenance.PublicBinding = *b
			if !hasCode(VerifyBundle(c.Bundle, r), contract.ESignature) {
				t.Fatal(field)
			}
		})
	}
	t.Run("point_substitutions_pinned", func(t *testing.T) {
		for _, p := range [][]byte{make([]byte, 32), append([]byte{1}, make([]byte, 31)...), unhex("edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f"), unhex("ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")} {
			m := repack(t, c, "signatures.json", []string{"public_key"}, contract.StringValue(base64.StdEncoding.EncodeToString(p)))
			r := VerifyBundle(m.Bundle, trusted(t, m))
			if r.Result == "PASS" || !(hasCode(r, contract.ESchema) || hasCode(r, contract.ESignature)) {
				t.Fatal("point substitution accepted")
			}
		}
	})
}
