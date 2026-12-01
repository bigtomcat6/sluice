package main

import (
	"crypto/sha256"
	"encoding/hex"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/verify"
	"io"
	"os"
)

type streamResult struct {
	retained           []byte
	fullRejectedDigest contract.Digest
	complete, over     bool
}

func streamInput(in io.Reader) (streamResult, contract.Code) {
	s := streamResult{retained: make([]byte, 0, contract.WireMax+1)}
	h := sha256.New()
	h.Write([]byte("HARD_AUDIT_REJECTED_INPUT_V2\x00"))
	var chunk [65536]byte
	empty := 0
	for {
		n, err := in.Read(chunk[:])
		if n < 0 || n > len(chunk) {
			return streamResult{}, contract.EHarness
		}
		if n > 0 {
			empty = 0
			h.Write(chunk[:n])
			keep := n
			if remain := contract.WireMax + 1 - len(s.retained); keep > remain {
				keep = remain
			}
			s.retained = append(s.retained, chunk[:keep]...)
			s.over = len(s.retained) > contract.WireMax
		} else {
			empty++
		}
		if err == io.EOF {
			s.complete = true
			copy(s.fullRejectedDigest[:], h.Sum(nil))
			return s, ""
		}
		if err != nil || empty >= 100 {
			return streamResult{}, contract.EHarness
		}
	}
}

func boundedSnapshot(in io.Reader, max int) ([]byte, contract.Code) {
	raw, err := io.ReadAll(io.LimitReader(in, int64(max+1)))
	if err != nil {
		return nil, contract.EHarness
	}
	if len(raw) > max {
		return nil, contract.EBounds
	}
	return raw, ""
}

func controlSnapshot(raw []byte) (contract.Digest, verify.Observation, contract.Code) {
	v, code := contract.ParseCJ2(raw, contract.Limits{Bytes: 65536, Depth: 32, StringBytes: 349528})
	if code != "" {
		return contract.Digest{}, verify.Observation{}, contract.ESchema
	}
	o, ok := v.Object()
	if !ok {
		return contract.Digest{}, verify.Observation{}, contract.ESchema
	}
	obs, present := o["observation"]
	if !present {
		return contract.Digest{}, verify.Observation{}, contract.ESchema
	}
	// Validate exact control top-level/digest independently. Observation failure
	// cannot erase authority after that trust boundary has been established.
	o["observation"] = contract.NullValue()
	if contract.ValidateDocument("HAI_GO_LAUNCH_CONTROL_V3", contract.ObjectValue(o)) != "" {
		return contract.Digest{}, verify.Observation{}, contract.ESchema
	}
	hexDigest, _ := o["registry_sha256"].String()
	digestBytes, _ := hex.DecodeString(hexDigest)
	var d contract.Digest
	copy(d[:], digestBytes)
	if obs.IsNull() {
		return d, verify.Observation{}, ""
	}
	get := func(key string) string { x, _ := obs.Get(key); s, _ := x.String(); return s }
	x, _ := obs.Get("cgo_enabled")
	cgo, _ := x.Uint()
	observation := verify.Observation{VerifierSourceSHA256: get("verifier_source_sha256"), VerifierExecutableSHA256: get("verifier_executable_sha256"), ToolchainManifestSHA256: get("toolchain_manifest_sha256"), DependenciesManifestSHA256: get("dependencies_manifest_sha256"), BuildInputSHA256: get("build_input_sha256"), GoVersion: get("go_version"), PlatformOS: get("platform_os"), PlatformArch: get("platform_arch"), BuildMode: get("build_mode"), CGOEnabled: cgo}
	if contract.ValidateDocument("HAI_GO_LAUNCH_CONTROL_V3", v) != "" {
		observation = verify.InvalidObservation(observation)
	}
	return d, observation, ""
}

func run(bundleIn, registryIn, controlIn io.Reader, out, errOut io.Writer) int {
	failure := func() int { io.WriteString(errOut, "E_HARNESS"); return 3 }
	ctrl, code := boundedSnapshot(controlIn, 65536)
	if file, ok := controlIn.(*os.File); ok {
		file.Close()
	}
	if code == contract.EHarness {
		return failure()
	}
	var digest contract.Digest
	var observation verify.Observation
	if code == "" {
		digest, observation, code = controlSnapshot(ctrl)
	}
	registry, registryCode := boundedSnapshot(registryIn, 1048576)
	if file, ok := registryIn.(*os.File); ok {
		file.Close()
	}
	if registryCode == contract.EHarness {
		return failure()
	}
	var r verify.Registry
	if code == "" {
		code = registryCode
		if code == "" {
			r, code = verify.NewRegistry(registry, digest, observation)
		}
	}
	input, inputCode := streamInput(bundleIn)
	if inputCode != "" || !input.complete {
		return failure()
	}
	var report verify.Report
	if code != "" && code != contract.EVerifierIdentity {
		report = verify.RejectTransportFailure(input.fullRejectedDigest, code)
	} else if input.over {
		report = verify.RejectOversize(input.fullRejectedDigest, r)
	} else {
		report = verify.VerifyBundle(input.retained, r)
	}
	raw, encodeCode := verify.EncodeReport(report)
	if encodeCode != "" {
		return failure()
	}
	n, err := out.Write(raw)
	if err != nil || n != len(raw) {
		return failure()
	}
	return int(report.ExitCode)
}

func main() {
	if len(os.Args) != 1 {
		io.WriteString(os.Stderr, "E_HARNESS")
		os.Exit(3)
	}
	registry, control := os.NewFile(3, ""), os.NewFile(4, "")
	code := run(os.Stdin, registry, control, os.Stdout, os.Stderr)
	registry.Close()
	control.Close()
	os.Exit(code)
}
