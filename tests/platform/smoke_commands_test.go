package platform_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Execute the actual version/init/check section, not a copy of its predicates.
// A command fixture is necessary to supply plausible output with failing exits
// and successful init exits with missing side effects. No product/network runs.
func TestPowerShellSmokeCommandGates(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Fatal("native smoke regressions require pwsh")
		}
		t.Skip("NOT_RUN: pwsh unavailable")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "  $stateDir =")
	if !ok {
		t.Fatal("command section missing")
	}
	section, _, ok = strings.Cut("  $stateDir ="+section, `  Write-Output "== serve + health =="`)
	if !ok {
		t.Fatal("command section end missing")
	}
	for _, tc := range []struct {
		name, output, missing, reason    string
		versionExit, initExit, checkExit int
		wantOK                           bool
	}{
		{name: "valid literal version", output: "v1.2+3", wantOK: true},
		{name: "wrong version", output: "v9.9", reason: "unexpected version output"},
		{name: "regex lookalike", output: "v1x2223", reason: "unexpected version output"},
		{name: "version failure with good text", output: "v1.2+3", versionExit: 7, reason: "packaged version failed"},
		{name: "init failure", output: "v1.2+3", initExit: 7, reason: "packaged init failed"},
		{name: "check failure", output: "v1.2+3", checkExit: 7, reason: "packaged config check failed"},
		{name: "missing config", output: "v1.2+3", missing: "config", reason: "missing init artifact"},
		{name: "missing data token", output: "v1.2+3", missing: "data-token", reason: "missing init artifact"},
		{name: "missing control token", output: "v1.2+3", missing: "control-token", reason: "missing init artifact"},
		{name: "missing hmac", output: "v1.2+3", missing: "session-hmac-key", reason: "missing init artifact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			fixture := filepath.Join(root, "fixture 测试.ps1")
			// The fixture rejects a precreated config parent. Init owns its creation.
			body := `if ($args[0] -eq 'version') {
  Write-Output "sluice $env:TEST_VERSION commit=synthetic built=synthetic"
  $global:LASTEXITCODE = [int]$env:TEST_VERSION_EXIT; return
}

$cfg = $args[1]; $state = $args[3]
if ($args[4] -eq 'init') {
  if (Test-Path -LiteralPath (Split-Path $cfg)) { throw 'config parent already exists' }
  New-Item -ItemType Directory -Path (Split-Path $cfg),$state | Out-Null
  if ($env:TEST_MISSING -ne 'config') { Set-Content -LiteralPath $cfg -Value 'template' }
  foreach ($name in 'data-token','control-token','session-hmac-key') {
    if ($env:TEST_MISSING -ne $name) { Set-Content -LiteralPath (Join-Path $state $name) -Value 'synthetic' }
  }
  $global:LASTEXITCODE = [int]$env:TEST_INIT_EXIT; return
}
Write-Output 'configuration OK'
$global:LASTEXITCODE = [int]$env:TEST_CHECK_EXIT
`
			writeFile(t, fixture, []byte(body))
			script := filepath.Join(root, "gate.ps1")
			writeFile(t, script, []byte(`$ErrorActionPreference = 'Stop'
$Version = 'v1.2+3'
$run = $env:TEST_ROOT
$exe = $env:TEST_EXE
`+section+`
if ($Version -cne 'v1.2+3') { throw 'expected version clobbered' }
Write-Output 'GATES_OK'
`))
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, pwsh, "-NoProfile", "-NonInteractive", "-File", script)
			cmd.Env = append(os.Environ(), "TEST_ROOT="+root, "TEST_EXE="+fixture,
				"TEST_VERSION="+tc.output, "TEST_MISSING="+tc.missing,
				"TEST_VERSION_EXIT="+strconv.Itoa(tc.versionExit), "TEST_INIT_EXIT="+strconv.Itoa(tc.initExit), "TEST_CHECK_EXIT="+strconv.Itoa(tc.checkExit))
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantOK || (strings.Contains(string(out), "GATES_OK") != tc.wantOK) {
				t.Fatalf("command gate success=%v want %v: %s", err == nil, tc.wantOK, out)
			}
			if !tc.wantOK && !strings.Contains(string(out), tc.reason) {
				t.Fatalf("gate rejected for wrong reason, want %q: %s", tc.reason, out)
			}
		})
	}
}

// The compiled Bun executable must launch from the extracted package, not the
// workflow checkout: the latter contains a development-only bunfig preload.
func TestPowerShellControlSelftestWorkingDirectory(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("NOT_RUN: requires native Windows process launch")
	}
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Fatal("native control selftest regression requires pwsh")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "    $start = [System.Diagnostics.ProcessStartInfo]::new($tui)")
	if !ok {
		t.Fatal("control selftest launch missing")
	}
	section, _, ok = strings.Cut("    $start = [System.Diagnostics.ProcessStartInfo]::new($tui)"+section,
		"    $controlProc = [System.Diagnostics.Process]::Start($start)")
	if !ok {
		t.Fatal("control selftest process start missing")
	}
	root := t.TempDir()
	pkg := filepath.Join(root, "package 测试")
	if err := os.Mkdir(pkg, 0o700); err != nil {
		t.Fatal(err)
	}
	cmdBytes, err := os.ReadFile(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(pkg, "router-tui.exe")
	if err := os.WriteFile(exe, cmdBytes, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "working-directory.ps1")
	writeFile(t, script, []byte(`$ErrorActionPreference = 'Stop'
$tui = $env:TEST_EXE
$controlToken = 'synthetic'
`+section+`
$start.StandardOutputEncoding = [Text.Encoding]::Unicode
$start.ArgumentList.Add('/u')
$start.ArgumentList.Add('/c')
$start.ArgumentList.Add('cd')
$controlProc = [System.Diagnostics.Process]::Start($start)
$actual = $controlProc.StandardOutput.ReadToEnd().Trim()
if (-not $controlProc.WaitForExit(5000) -or $controlProc.ExitCode -ne 0) { throw 'child launch failed' }
if (-not [string]::Equals($actual, $env:TEST_PKG, [StringComparison]::OrdinalIgnoreCase)) {
  throw 'control child did not start from package directory'
}
Write-Output 'CWD_OK'
`))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, pwsh, "-NoProfile", "-NonInteractive", "-File", script)
	command.Dir = filepath.Dir(root) // deliberately different from the package
	command.Env = append(os.Environ(), "TEST_EXE="+exe, "TEST_PKG="+pkg)
	out, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "CWD_OK") {
		t.Fatalf("control child working directory: %v: %s", err, out)
	}
}

// extractPowerShellFunction returns a top-level `function Name ... { ... }` from
// the package smoke script, brace-balanced, so a native test can execute the
// exact helper without copying it.
func extractPowerShellFunction(text, name string) (string, error) {
	marker := "function " + name
	start := strings.Index(text, marker)
	if start < 0 {
		return "", errors.New("powerShell function not found: " + name)
	}
	brace := strings.Index(text[start:], "{")
	if brace < 0 {
		return "", errors.New("powerShell function body missing: " + name)
	}
	body, _, ok := matchBraces(text, start+brace)
	if !ok {
		return "", errors.New("powerShell function body unbalanced: " + name)
	}
	return text[start:start+brace] + "{" + body + "}", nil
}

// Execute the real cleanup finally against launch-owned Process handles. These
// fixtures do not impersonate Job accounting: only the production supervisor
// can return zero after proving its private Job empty. The fixture checks the
// caller's fail-closed treatment of that result, without ever reopening a PID.
func TestPowerShellSmokeIndependentObserverCleanup(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("NOT_RUN: requires native Windows process semantics")
	}
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Fatal("native observer cleanup regression requires pwsh")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	section, _, ok := finallyBlockContaining(string(raw), "$serveReopen")
	if !ok {
		t.Fatal("cleanup finally with the reopened observer not found")
	}
	var helpers string
	for _, name := range []string{"Test-OwnedCoreCleanExit", "Stop-OwnedCore", "Stop-OwnedControl"} {
		helper, err := extractPowerShellFunction(string(raw), name)
		if err != nil {
			t.Fatal(err)
		}
		helpers += helper + "\n"
	}
	for _, kind := range []string{"clean", "unknown", "lookup", "survivor", "force", "hung", "control-hung", "control-uncertain"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			runDir := filepath.Join(root, "run root 测试")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(root, "cleanup.ps1")
			body := `$ErrorActionPreference = 'Stop'
$originalPath = $env:PATH
$run = $env:TEST_RUN
$runCreated = $true
$stopFile = $env:TEST_STOPFILE
$primaryError = $null
$serveAttempted = $true
$serveReopenAttempted = $true
$serveStopFailed = $false
$serveReopenStopFailed = $false
$serveCleanConfirmed = $false
$serveReopenCleanConfirmed = $false
$controlStopFailed = $false
$controlAttempted = $false
$controlCleanConfirmed = $true
$controlProc = $null
$tuiAttempted = $false
$tuiCleanConfirmed = $false
$serveClock = [Diagnostics.Stopwatch]::StartNew()
$serveReopenClock = [Diagnostics.Stopwatch]::StartNew()
` + helpers + `
$fixture1 = $null
$fixture2 = $null
$decoy = $null
$controlFixture = $null
$global:secondChecked = $false
function Start-Fixture([string]$exe, [string]$arguments) {
  $start = [Diagnostics.ProcessStartInfo]::new($exe, $arguments)
  $start.UseShellExecute = $false
  $start.CreateNoWindow = $true
  return [Diagnostics.Process]::Start($start)
}
function Own-Fixture($fixture, [bool]$markSecond = $false) {
  # The smoke owns this facade; the test retains the actual Process until its
  # own teardown. No script property ever accesses a disposed Process wrapper.
  $owned = New-Object psobject -Property @{ Fixture = $fixture; MarkSecond = $markSecond }
  Add-Member -InputObject $owned -MemberType ScriptProperty -Name HasExited -Value { return $this.Fixture.HasExited }
  Add-Member -InputObject $owned -MemberType ScriptProperty -Name ExitCode -Value { return $this.Fixture.ExitCode }
  Add-Member -InputObject $owned -MemberType ScriptMethod -Name WaitForExit -Value {
    param($ms)
    if ($this.MarkSecond) { $global:secondChecked = $true }
    return $this.Fixture.WaitForExit($ms)
  }
  Add-Member -InputObject $owned -MemberType ScriptMethod -Name Kill -Value { $this.Fixture.Kill() }
  Add-Member -InputObject $owned -MemberType ScriptMethod -Name Dispose -Value { }
  return $owned
}
try {
  $fixture2 = Start-Fixture "$env:SystemRoot\System32\cmd.exe" '/c exit 0'
  if (-not $fixture2.WaitForExit(5000)) { throw 'second fixture stuck' }
  Set-Content -LiteralPath (Join-Path $run 'serve-reopen.out') -Value 'CORE_CLEAN_EXIT Ctrl+Break zero_exit'
  $serveReopen = Own-Fixture $fixture2 $true
  if ($env:TEST_CASE -eq 'unknown') {
    $serve = $null
  } elseif ($env:TEST_CASE -in @('clean', 'survivor', 'force', 'control-hung', 'control-uncertain')) {
    $code = if ($env:TEST_CASE -eq 'force') { 7 } else { 0 }
    $fixture1 = Start-Fixture "$env:SystemRoot\System32\cmd.exe" "/c exit $code"
    if (-not $fixture1.WaitForExit(5000)) { throw 'first fixture stuck' }
    $serve = Own-Fixture $fixture1
    if ($env:TEST_CASE -ne 'survivor') {
      Set-Content -LiteralPath (Join-Path $run 'serve.out') -Value 'CORE_CLEAN_EXIT Ctrl+Break zero_exit'
    }
  } else {
    $fixture1 = Start-Fixture "$env:SystemRoot\System32\ping.exe" '-n 60 127.0.0.1'
    if ($env:TEST_CASE -eq 'lookup') {
      $serve = New-Object psobject
      Add-Member -InputObject $serve -MemberType ScriptProperty -Name HasExited -Value { throw 'lookup-boom' }
      Add-Member -InputObject $serve -MemberType ScriptMethod -Name Dispose -Value { }
    } else {
      $serve = Own-Fixture $fixture1
      # Test-only shorter normal/absolute bounds exercise real WaitForExit on
      # the still-live handle without making the runner sleep five minutes.
      if (Stop-OwnedCore -Process $serve -Attempted $true -LogPath (Join-Path $run 'serve.out') -StopFile $stopFile -Clock $serveClock -WaitMilliseconds 30 -DeadlineMilliseconds 90) {
        throw 'hung supervisor was incorrectly accepted'
      }
      $serveStopFailed = $true
      $serve = $null # uncertain launch/timeout must not turn clean in finally
    }
  }
  if ($env:TEST_CASE -eq 'survivor' -or $env:TEST_CASE -eq 'force') {
    $decoy = Start-Fixture "$env:SystemRoot\System32\ping.exe" '-n 60 127.0.0.1'
  }
  if ($env:TEST_CASE -eq 'control-hung') {
    $controlAttempted = $true
    $controlFixture = Start-Fixture "$env:SystemRoot\System32\ping.exe" '-n 60 127.0.0.1'
    $controlProc = Own-Fixture $controlFixture
    # Exact launch-owned handle only. The test's short wait does not imply
    # ownership over unrelated children or a numeric process identifier.
    $controlCleanConfirmed = Stop-OwnedControl -Process $controlProc -Attempted $true -WaitMilliseconds 2000
    if (-not $controlCleanConfirmed) { $controlStopFailed = $true }
  }
  if ($env:TEST_CASE -eq 'control-uncertain') { $controlAttempted = $true }
  $caught = $null
  try {
` + section + `
  } catch { $caught = "$_" }
  $wantClean = $env:TEST_CASE -in @('clean', 'control-hung')
  if (($null -eq $caught) -ne $wantClean) { throw 'cleanup success/error mismatch' }
  if (-not $wantClean -and $caught -notmatch 'failed to stop router serve|failed to stop control selftest') { throw 'uncertain cleanup was not rejected' }
  if ((Test-Path -LiteralPath $env:TEST_RUN) -eq $wantClean) { throw 'wrong run root retention' }
  if (-not $fixture2.HasExited) { throw 'second observer was not cleaned' }
  if (-not $global:secondChecked) { throw 'second observer cleanup was skipped' }
  if ($null -ne $decoy -and $decoy.HasExited) { throw 'unrelated decoy was terminated' }
  if ($env:TEST_CASE -eq 'hung' -and $fixture1.HasExited) { throw 'hung fixture unexpectedly terminated' }
  if ($env:TEST_CASE -eq 'control-hung' -and -not $controlProc.HasExited) { throw 'control handle cleanup incomplete' }
  if ($env:PATH -ne $originalPath) { throw 'PATH not restored' }
  Write-Output 'CLEANUP_INDEPENDENT_OK'
} finally {
  $teardownFailed = $false
  foreach ($fixture in @($fixture1, $fixture2, $decoy, $controlFixture)) {
    if ($null -eq $fixture) { continue }
    try {
      if (-not $fixture.HasExited) { $fixture.Kill() }
      if (-not $fixture.WaitForExit(2000)) { $teardownFailed = $true }
      $fixture.Dispose()
    } catch { $teardownFailed = $true }
  }
  if ($teardownFailed) { throw 'test-owned fixture teardown incomplete' }
}
`
			writeFile(t, script, []byte(body))
			ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, pwsh, "-NoProfile", "-NonInteractive", "-File", script)
			cmd.Env = append(os.Environ(), "TEST_RUN="+runDir,
				"TEST_CASE="+kind, "TEST_STOPFILE="+filepath.Join(root, "core.stop"))
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "CLEANUP_INDEPENDENT_OK") {
				t.Fatalf("independent observer cleanup %s failed: %v: %s", kind, err, out)
			}
			if kind != "clean" && kind != "control-hung" && !strings.Contains(string(out), "owned process exit unconfirmed; protected run root retained") {
				t.Fatalf("missing fixed retention diagnostic in %s: %s", kind, out)
			}
		})
	}
}

// Regression guard for uncertainty in launch, child exit and force termination.
func TestWindowsSmokeRequiresCleanChildProof(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, needle := range []string{
		"$serveAttempted = $true", "$serveReopenAttempted = $true",
		"function Stop-OwnedCore", "CORE_CLEAN_EXIT Ctrl+Break zero_exit",
		"$cleanExitsConfirmed", "owned process exit unconfirmed; protected run root retained",
		"320000", "110000", "60000", "function Stop-OwnedControl", "$controlCleanConfirmed",
		"$tuiAttempted = $true", "$tuiCleanConfirmed = $true",
		"(-not $tuiAttempted -or $tuiCleanConfirmed)",
	} {
		if !strings.Contains(text, needle) {
			t.Fatalf("Windows smoke lacks fail-closed cleanup evidence %q", needle)
		}
	}
	for _, forbidden := range []string{"Invoke-OwnedTaskkill", "taskkill.exe", "Get-Process", ".Kill($true)", "'/PID'", "'/T'", "'/F'"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("PID-tree termination cannot prove an empty Job: %q", forbidden)
		}
	}
}

// Execute the actual TUI gate and outer cleanup, with Core/control already
// positively stopped. A plausible restoration marker alone must not authorize
// deleting the private root after a nonzero/unknown supervisor result.
func TestPowerShellTUIRootRetention(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Fatal("native retention regression requires pwsh")
		}
		t.Skip("NOT_RUN: pwsh unavailable")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	_, gate, ok := strings.Cut(string(raw), `  Write-Output "== packaged router-tui selftest while Core runs =="`)
	if !ok {
		t.Fatal("TUI gate missing")
	}
	gate, _, ok = strings.Cut(gate, `  Write-Output "== frozen v2 router-tui control self-test rejects v3 Core =="`)
	if !ok {
		t.Fatal("TUI gate end missing")
	}
	cleanup, _, ok := finallyBlockContaining(string(raw), "$serveReopen")
	if !ok {
		t.Fatal("cleanup missing")
	}
	helper, err := extractPowerShellFunction(string(raw), "Stop-OwnedControl")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"clean", "not-attempted", "nonzero-25", "nonzero-60", "nonzero-1", "nonzero-100", "exit-unknown", "bad-marker", "extra-marker", "launch-unknown"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			run := filepath.Join(root, "private 测试")
			if err := os.Mkdir(run, 0o700); err != nil {
				t.Fatal(err)
			}
			fixture := filepath.Join(root, "observer.ps1")
			writeFile(t, fixture, []byte(`$index = $global:calls.Count
$expected = @('25,1', '60,0', '1,1', '100,0')
if ($args.Count -ne 5 -or $args[0] -cne '--cursor-baseline' -or $args[3] -cne 'tui' -or $args[4] -cne 'synthetic 测试.exe' -or $index -ge 4 -or ($args[1..2] -join ',') -cne $expected[$index]) { throw 'wrong seed command arguments' }
$global:calls.Add(($args[1..2] -join ','))
$fail = $env:TEST_CASE -eq ('nonzero-' + $args[1]) -or ($index -eq 3 -and $env:TEST_CASE -ne 'clean')
if ($fail -and $env:TEST_CASE -eq 'launch-unknown') { throw 'fixture launch unknown' }
if ($fail -and $env:TEST_CASE -eq 'bad-marker') { Write-Output 'TUI_RESTORED' } else {
  Write-Output 'TUI_RESTORED zero_exit modes main_buffer cursor product_frame native_library'
}
if ($fail -and $env:TEST_CASE -eq 'extra-marker') { Write-Output 'synthetic extra output' }
$global:LASTEXITCODE = if ($fail -and $env:TEST_CASE.StartsWith('nonzero-')) { 7 } elseif ($fail -and $env:TEST_CASE -eq 'exit-unknown') { $null } else { 0 }
`))
			script := filepath.Join(root, "retention.ps1")
			writeFile(t, script, []byte(`$ErrorActionPreference = 'Stop'
$originalPath = $env:PATH
$run = $env:TEST_RUN; $runCreated = $true
$serveCleanConfirmed = $true; $serveReopenCleanConfirmed = $true
$serveStopFailed = $false; $serveReopenStopFailed = $false
$controlAttempted = $false; $controlStopFailed = $false; $controlProc = $null
$tuiAttempted = $false; $tuiCleanConfirmed = $false
$primaryError = $null
$consoleHelper = $env:TEST_HELPER; $tui = 'synthetic 测试.exe'
$global:calls = [Collections.Generic.List[string]]::new()
`+helper+`
$caught = $null
try {
  try {
    if ($env:TEST_CASE -ne 'not-attempted') {
`+gate+`
    }
  } catch { $primaryError = $_ }
  finally {
`+cleanup+`
  }
} catch { $caught = "$_" }
$wantClean = $env:TEST_CASE -in @('clean', 'not-attempted')
if (($null -eq $caught) -ne $wantClean) { throw 'TUI cleanup result mismatch' }
if ((Test-Path -LiteralPath $run) -eq $wantClean) { throw 'TUI uncertainty deleted private root' }
if (-not $wantClean -and $tuiCleanConfirmed) { throw 'TUI uncertainty became confirmed' }
if ($env:TEST_CASE -eq 'clean' -and ($global:calls -join ';') -cne '25,1;60,0;1,1;100,0') { throw 'not all seeds proved' }
if ($env:TEST_CASE.StartsWith('nonzero-') -and ($global:calls[-1].Split(',')[0]) -cne $env:TEST_CASE.Substring(8)) { throw 'seed failure skipped' }
if ($env:TEST_CASE -in @('exit-unknown', 'bad-marker', 'extra-marker', 'launch-unknown') -and $global:calls.Count -ne 4) { throw 'late failure not exercised' }
if ($env:PATH -ne $originalPath) { throw 'PATH not restored' }
Write-Output 'TUI_RETENTION_OK'
`))
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, pwsh, "-NoProfile", "-NonInteractive", "-File", script)
			cmd.Env = append(os.Environ(), "TEST_CASE="+kind, "TEST_RUN="+run, "TEST_HELPER="+fixture)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "TUI_RETENTION_OK") {
				t.Fatalf("%s: %v: %s", kind, err, out)
			}
		})
	}
}

func TestWindowsSupervisorAbsoluteBackstopWiring(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/console/supervisor_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	_, body, ok := strings.Cut(text, "func supervise(args []string) (failure error) {")
	if !ok {
		t.Fatal("supervise missing")
	}
	arm := strings.Index(body, "armSupervisorBackstop(args)")
	create := strings.Index(body, "windows.CreateJobObject")
	if arm < 0 || arm > create {
		t.Fatal("absolute handle-independent backstop not armed before setup")
	}
	if strings.Index(body, "defer finishBackstop()") != strings.Index(body, "defer ") {
		t.Fatal("backstop must remain through all deferred closes")
	}
	if strings.Contains(body, `failure = errors.New("supervisor cleanup unproven")`) {
		t.Fatal("cleanup uncertainty overwrites primary failure")
	}
}
