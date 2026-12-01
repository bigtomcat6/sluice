package platform_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Only script fixture text is normalized. Wire/SSE input bytes are untouched.
func extractStatusScript(t *testing.T, source, start, end string) string {
	t.Helper()
	source = "\n" + strings.ReplaceAll(source, "\r\n", "\n")
	start = "\n" + start
	if !strings.HasPrefix(end, "\n") {
		end = "\n" + end
	}
	if strings.Count(source, start) != 1 {
		t.Fatalf("status script markers must occur exactly once")
	}
	_, body, ok := strings.Cut(source, start)
	if !ok {
		t.Fatal("missing status script")
	}
	body, _, ok = strings.Cut(body, end)
	if !ok {
		t.Fatal("missing status terminator")
	}
	return body
}

func TestPackageSmokeStatusExtractorsLFCRLF(t *testing.T) {
	for _, tc := range []struct{ name, path, start, end string }{
		{"Unix", "../../scripts/smoke/package-smoke.sh", "# API3 status validator\n", "\nPY\n"},
		{"PowerShell", "../../scripts/smoke/package-smoke.ps1", "  # API3 status validator\n", "  # End API3 status validator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			lf := strings.ReplaceAll(string(raw), "\r\n", "\n")
			want := extractStatusScript(t, lf, tc.start, tc.end)
			got := extractStatusScript(t, strings.ReplaceAll(lf, "\n", "\r\n"), tc.start, tc.end)
			if got != want {
				t.Fatal("CRLF changed executable validator")
			}
		})
	}
}

// This is source wiring evidence ONLY, not native capture/runtime proof.
func TestPowerShellStatusByteCaptureStaticPairs(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	source := strings.ReplaceAll(string(raw), "\r\n", "\n")
	for _, pair := range []string{
		"$statusRaw = Get-NativeStatusBytes $exe $statusArgs", "Assert-API3Status $statusRaw",
		"$reopenStatusRaw = Get-NativeStatusBytes $exe $statusArgs", "Assert-API3Status $reopenStatusRaw c 3",
		"$process.StandardOutput.BaseStream", "$process.StandardError.BaseStream",
		"$clock.ElapsedMilliseconds -ge 15000", "$counts[$i] -gt 524288", "$Process.Kill()", "$Process.WaitForExit(5000)",
	} {
		if !strings.Contains(source, pair) {
			t.Fatalf("missing static byte capture wiring %q", pair)
		}
	}
	if strings.Contains(source, "statusRaw = &") {
		t.Fatal("status still enters native text pipeline")
	}
	t.Log("STATIC ONLY: PowerShell native capture runtime NOT_RUN unless separate runtime test runs")
}

func TestPowerShellFrameBytesNativeCommandCapture(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("NOT_RUN: pwsh unavailable; raw capture and cleanup runtime untested")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	helper := extractStatusScript(t, string(raw), "  # Native status byte capture\n", "  # End native status byte capture")
	dir := t.TempDir()
	child := filepath.Join(dir, "child.ps1")
	wrapper := filepath.Join(dir, "capture.ps1")
	if err := os.WriteFile(child, []byte("if ($args[1] -eq 'sleep') { Start-Sleep -Seconds 60 }\nif ($args[1] -eq 'exit') { exit 7 }\n$raw = [IO.File]::ReadAllBytes($args[0])\nif ($args[1] -ne 'stderr') { [Console]::OpenStandardOutput().Write($raw, 0, $raw.Length) }\n[Console]::OpenStandardError().Write($raw, 0, $raw.Length)\n"), 0600); err != nil {
		t.Fatal(err)
	}
	body := "$ErrorActionPreference = 'Stop'\ntry {\n" + helper + "\n$raw = Get-NativeStatusBytes $args[0] @('-NoProfile','-NonInteractive','-File',$args[1],$args[2],$args[4])\n[IO.File]::WriteAllBytes($args[3], $raw)\n} catch { [Console]::Error.WriteLine('package-smoke: API3 status check failed'); exit 1 }\n"
	if err := os.WriteFile(wrapper, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		raw   []byte
		valid bool
		mode  string
	}{
		{"invalid-utf8-preserved", []byte("{\"extra\":\"\xff\"}"), true, "both"},
		{"cap-exact", []byte(strings.Repeat("x", 524288)), true, "both"},
		{"cap-exceeded", []byte(strings.Repeat("x", 524289)), false, "both"},
		{"stderr-cap-exceeded", []byte(strings.Repeat("x", 524289)), false, "stderr"},
		{"nonzero-exit", nil, false, "exit"},
		{"deadline-owned-cleanup", nil, false, "sleep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, output := filepath.Join(dir, "input"), filepath.Join(dir, "output")
			if err := os.WriteFile(input, tc.raw, 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-File", wrapper, pwsh, child, input, output, tc.mode).CombinedOutput()
			if (err == nil) != tc.valid {
				t.Fatalf("capture valid=%v want %v: %s", err == nil, tc.valid, out)
			}
			if tc.valid {
				got, err := os.ReadFile(output)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != string(tc.raw) {
					t.Fatal("native bytes changed")
				}
			} else if strings.TrimSpace(string(out)) != "package-smoke: API3 status check failed" {
				t.Fatalf("unsafe capture rejection: %q", out)
			}
		})
	}
}

// Exercise the actual smoke status gate, not a test-side decoder. This gate
// checks the configured package's API3 envelope/selection; CLI owns full decoding.
func TestPackageSmokeAPI3Status(t *testing.T) {
	sh, err := os.ReadFile("../../scripts/smoke/package-smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	ps, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	pythonBody := extractStatusScript(t, string(sh), "# API3 status validator\n", "\nPY\n")
	psBody := extractStatusScript(t, string(ps), "  # API3 status validator\n", "  # End API3 status validator")
	for _, needle := range []string{`clean_python "$WORK/status_validator.py" "$WORK/status.json" a 1`, `clean_python "$WORK/status_validator.py" "$WORK/status-reopen.json" c 3`} {
		if !strings.Contains(string(sh), needle) {
			t.Fatalf("both live starts must validate API3: %s", needle)
		}
	}
	for _, needle := range []string{"Assert-API3Status $statusRaw", "Assert-API3Status $reopenStatusRaw c 3"} {
		if !strings.Contains(string(ps), needle) {
			t.Fatalf("both Windows live starts must validate API3: %s", needle)
		}
	}
	for _, needle := range []string{"JsonDocument", "EnumerateObject()", "StringComparer]::Ordinal", "GetRawText() -cne '3'", "9223372036854775807", "GetProperty('selections')", "GetProperty('generation')", "GetProperty('current')", "UTF8Encoding]::new($false, $true)", "MaxDepth"} {
		if !strings.Contains(psBody, needle) {
			t.Fatalf("PowerShell status gate lacks %q", needle)
		}
	}
	if strings.Contains(psBody, "ConvertFrom-Json") {
		t.Fatal("coercive status parsing")
	}
	const good = `{"api_version":3,"server_epoch":"11111111-1111-4111-8111-111111111111","sequence":"9223372036854775807","data_state":"ready","status":{"ready":true},"providers":[{},{},{}],"endpoints":[{}],"selections":[{"endpoint":"smoke","current":"a","generation":"1"}]}`
	cases := []struct {
		name, body string
		valid      bool
	}{
		{"max", good, true},
		{"unknown-valid", strings.TrimSuffix(good, "}") + `,"extra":{"ok":[null,true,1.5]}}`, true},
		{"replacement-char", strings.TrimSuffix(good, "}") + `,"extra":"�"}`, true},
		{"raw-invalid-utf8", strings.TrimSuffix(good, "}") + ",\"extra\":\"\xff\"}", false},
		{"nan", strings.TrimSuffix(good, "}") + `,"extra":NaN}`, false},
		{"infinity", strings.TrimSuffix(good, "}") + `,"extra":Infinity}`, false},
		{"negative-infinity", strings.TrimSuffix(good, "}") + `,"extra":-Infinity}`, false},
		{"zero", strings.Replace(good, "9223372036854775807", "0", 1), true},
		{"above-js-safe", strings.Replace(good, "9223372036854775807", "9007199254740993", 1), true},
		{"api1", strings.Replace(good, `"api_version":3`, `"api_version":1`, 1), false},
		{"api2", strings.Replace(good, `"api_version":3`, `"api_version":2`, 1), false},
		{"api-float", strings.Replace(good, `"api_version":3`, `"api_version":3.0`, 1), false},
		{"api-string", strings.Replace(good, `"api_version":3`, `"api_version":"3"`, 1), false},
		{"api-bool", strings.Replace(good, `"api_version":3`, `"api_version":true`, 1), false},
		{"duplicate", strings.Replace(good, `"api_version":3`, `"api_version":3,"api_version":3`, 1), false},
		{"nested-duplicate", strings.Replace(good, `"current":"a"`, `"current":"a","current":"a"`, 1), false},
		{"wrong-case", strings.Replace(good, `"api_version"`, `"API_VERSION"`, 1), false},
		{"selection", strings.Replace(good, `"current":"a"`, `"current":"b"`, 1), false},
		{"endpoint", strings.Replace(good, `"endpoint":"smoke"`, `"endpoint":"UNKNOWN_TOKEN_SENTINEL"`, 1), false},
		{"epoch", strings.Replace(good, "11111111-1111-4111-8111-111111111111", "UNKNOWN_TOKEN_SENTINEL", 1), false},
		{"removed-mode", strings.TrimSuffix(good, "}") + `,"routing_mode":"legacy_v1"}`, false},
		{"not-ready", strings.Replace(good, `"data_state":"ready"`, `"data_state":"unavailable"`, 1), false},
		{"overflow", strings.Replace(good, "9223372036854775807", "9223372036854775808", 1), false},
		{"huge", strings.Replace(good, "9223372036854775807", strings.Repeat("9", 1000), 1), false},
		{"leading-zero", strings.Replace(good, "9223372036854775807", "01", 1), false},
		{"negative", strings.Replace(good, "9223372036854775807", "-1", 1), false},
		{"exponent", strings.Replace(good, "9223372036854775807", "1e0", 1), false},
		{"number", strings.Replace(good, `"9223372036854775807"`, `9223372036854775807`, 1), false},
		{"deep", strings.TrimSuffix(good, "}") + `,"extra":` + strings.Repeat("[", 70) + "0" + strings.Repeat("]", 70) + "}", false},
		{"depth64-containers", strings.TrimSuffix(good, "}") + `,"extra":` + strings.Repeat("[", 63) + strings.Repeat("]", 63) + "}", true},
		{"depth65-empty-containers", strings.TrimSuffix(good, "}") + `,"extra":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + "}", false},
		{"oversize-utf8", strings.TrimSuffix(good, "}") + `,"extra":"` + strings.Repeat("界", 180000) + `"}`, false},
		{"malformed", `{"UNKNOWN_TOKEN_SENTINEL":`, false},
	}
	for _, platform := range []string{"python3", "pwsh"} {
		t.Run(platform, func(t *testing.T) {
			tool, err := exec.LookPath(platform)
			if err != nil {
				t.Skip("NOT_RUN: " + platform + " unavailable")
			}
			dir := t.TempDir()
			script := filepath.Join(dir, "validator.py")
			body := pythonBody
			if platform == "pwsh" {
				script = filepath.Join(dir, "validator.ps1")
				body = "$ErrorActionPreference = 'Stop'\n$statusRaw = [IO.File]::ReadAllBytes($args[0])\ntry {\n" + psBody + "\n} catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }\n"
			}
			if err := os.WriteFile(script, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					input := filepath.Join(dir, "status.json")
					if err := os.WriteFile(input, []byte(tc.body), 0600); err != nil {
						t.Fatal(err)
					}
					args := []string{script, input}
					if platform == "python3" {
						args = append(args, "a", "1")
					}
					if platform == "pwsh" {
						args = append([]string{"-NoProfile", "-NonInteractive", "-File"}, args...)
					}
					out, err := exec.Command(tool, args...).CombinedOutput()
					if (err == nil) != tc.valid {
						t.Fatalf("valid=%v want %v: %s", err == nil, tc.valid, out)
					}
					if !tc.valid && strings.TrimSpace(string(out)) != "package-smoke: API3 status check failed" {
						t.Fatalf("unsafe rejection: %q", out)
					}
				})
			}
		})
	}
}

// Host-independent source guard only: Windows screen/cursor observation itself
// must still run on native Windows. Marker-only/dirty console cases stay intact.
func TestWindowsSmokeAPI2SyntheticFrame(t *testing.T) {
	for _, name := range []string{"../../scripts/smoke/package-smoke.sh", "../../scripts/smoke/console/main_windows.go", "../../scripts/smoke/console/main_windows_test.go"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "Endpoint synthetic: current synthetic | default synthetic") || strings.Contains(string(raw), "New session target: opencode-go") {
			t.Fatalf("%s still expects the retired API1 synthetic frame", name)
		}
	}
}

// The frozen API2 TUI cannot connect to API3 Core: exit 1 and empty captures
// replace the retired connected JSON protocol, without launching the TUI.
func TestPowerShellControlSelftestFrozenIncompatibility(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("NOT_RUN: pwsh unavailable; no PowerShell runtime claim")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	const start = `  if ($null -eq $controlProc) { throw "control self-test launch failed" }`
	_, body, ok := strings.Cut(strings.ReplaceAll(string(raw), "\r\n", "\n"), start)
	if !ok {
		t.Fatal("wire validator missing")
	}
	body, _, ok = strings.Cut(body, `  Write-Output "== health still succeeds`)
	if !ok {
		t.Fatal("wire validator end missing")
	}
	body = start + body
	dir := t.TempDir()
	script := filepath.Join(dir, "validator.ps1")
	wrapper := "$ErrorActionPreference = 'Stop'\n$controlOut = $args[0]\n$controlErr = $args[1]\n$controlProc = @{ ExitCode = [int]$args[2] }\n$controlToken = 'CONTROL_TOKEN_SENTINEL'\n$dataToken = 'DATA_TOKEN_SENTINEL'\ntry {\n" + body + "\n} catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }\n"
	if err := os.WriteFile(script, []byte(wrapper), 0600); err != nil {
		t.Fatal(err)
	}
	const good = `ROUTER_TUI_CONTROL_SELFTEST {"connected":true,"phase":"connected","api_version":2,"data_state":"ready"}` + "\n"
	for _, tc := range []struct {
		name, stdout, stderr, exit string
		valid                      bool
	}{
		{"silent-incompatible", "", "", "1", true},
		{"unexpected-success", "", "", "0", false},
		{"unexpected-exit", "", "", "2", false},
		{"retired-connected-json", "", good, "1", false},
		{"api1", "", strings.Replace(good, `"api_version":2`, `"api_version":1`, 1), "1", false},
		{"float", "", strings.Replace(good, `"api_version":2`, `"api_version":2.0`, 1), "1", false},
		{"string", "", strings.Replace(good, `"api_version":2`, `"api_version":"2"`, 1), "1", false},
		{"bool", "", strings.Replace(good, `"api_version":2`, `"api_version":true`, 1), "1", false},
		{"duplicate", "", strings.Replace(good, `"api_version":2`, `"api_version":2,"api_version":2`, 1), "1", false},
		{"case-alias", "", strings.Replace(good, `"connected":true`, `"Connected":true`, 1), "1", false},
		{"false", "", strings.Replace(good, "true", "false", 1), "1", false},
		{"wrong-phase", "", strings.Replace(good, `"phase":"connected"`, `"phase":"stale"`, 1), "1", false},
		{"wrong-data", "", strings.Replace(good, "ready", "unavailable", 1), "1", false},
		{"unknown-token", "", strings.TrimSuffix(good, "}\n") + `,"UNKNOWNVALUE":"CONTROL_TOKEN_SENTINEL"}` + "\n", "1", false},
		{"malformed-token", "", `ROUTER_TUI_CONTROL_SELFTEST {"CONTROL_TOKEN_SENTINEL":`, "1", false},
		{"stdout-token", "CONTROL_TOKEN_SENTINEL", "", "1", false},
		{"data-token", "", "DATA_TOKEN_SENTINEL", "1", false},
		{"stdout-noise", "noise", "", "1", false},
		{"stderr-lf", "", "\n", "1", false},
		{"stderr-crlf", "", "\r\n", "1", false},
		{"stderr-invalid-utf8", "", "\xff", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr := filepath.Join(dir, "stdout"), filepath.Join(dir, "stderr")
			if err := os.WriteFile(stdout, []byte(tc.stdout), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stderr, []byte(tc.stderr), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-File", script, stdout, stderr, tc.exit).CombinedOutput()
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v want %v: %s", err == nil, tc.valid, out)
			}
			if !tc.valid && !strings.HasPrefix(string(out), "control self-test ") && !strings.HasPrefix(string(out), "frozen ") {
				t.Fatalf("unsafe error: %q", out)
			}
			for _, leak := range []string{"TOKEN_SENTINEL", "UNKNOWNVALUE", "Traceback", "{"} {
				if strings.Contains(string(out), leak) {
					t.Fatalf("reflected %q: %s", leak, out)
				}
			}
		})
	}
}
