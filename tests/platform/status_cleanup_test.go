package platform_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPowerShellStatusCleanupOwnershipContract(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	source := strings.ReplaceAll(string(raw), "\r\n", "\n")
	for _, needle := range []string{
		"$script:statusStopFailed = $false", "$script:statusOwnedProcesses.Add($process)",
		"function Stop-OwnedStatus", "$Process.Kill()", "$Process.WaitForExit(5000)",
		"$script:statusStopFailed = $true", "if ($confirmed) { $Process.Dispose() }",
		"if (-not (Stop-OwnedStatus $process))", "-not $script:statusStopFailed",
	} {
		if !strings.Contains(source, needle) {
			t.Errorf("missing status ownership contract %q", needle)
		}
	}
	if strings.Count(source, "$script:statusStopFailed = $false") != 1 {
		t.Fatal("sticky failure latch reset")
	}
	helper := extractStatusScript(t, source, "  # Native status byte capture\n", "  # End native status byte capture")
	if strings.Contains(helper, "$process.Dispose()") {
		t.Fatal("capture disposes unconfirmed handle")
	}
	t.Log("STATIC ONLY; no PowerShell runtime PASS inferred")
}

func TestPowerShellStatusCleanupFailureLatch(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("NOT_RUN: pwsh unavailable; Kill/Wait fake-process runtime oracle untested")
	}
	raw, err := os.ReadFile("../../scripts/smoke/package-smoke.ps1")
	if err != nil {
		t.Fatal(err)
	}
	helper := extractStatusScript(t, string(raw), "  # Native status byte capture\n", "  # End native status byte capture")
	script := `$ErrorActionPreference = 'Stop'
` + helper + `
class FakeStatus {
  [bool] $HasExited = $false
  [string] $Mode
  [bool] $Disposed = $false
  [bool] $Killed = $false
  FakeStatus([string]$mode) { $this.Mode = $mode }
  [void] Kill() { if ($this.Mode -eq 'kill-throw') { throw 'private sentinel' }; $this.Killed = $true }
  [bool] WaitForExit([int]$milliseconds) {
    if ($this.Mode -eq 'wait-throw') { throw 'private sentinel' }
    if ($this.Mode -eq 'wait-false') { return $false }
    $this.HasExited = $true
    return $true
  }
  [void] Dispose() { $this.Disposed = $true }
}
foreach ($mode in @('kill-throw','wait-throw','wait-false')) {
  $script:statusStopFailed = $false
  $bad = [FakeStatus]::new($mode)
  if ((Stop-OwnedStatus $bad) -or -not $script:statusStopFailed -or $bad.Disposed) { throw 'cleanup oracle failed' }
  $good = [FakeStatus]::new('good')
  if (-not (Stop-OwnedStatus $good) -or -not $good.Disposed -or -not $script:statusStopFailed) { throw 'sticky latch oracle failed' }
}
$script:statusStopFailed = $false
$normal = [FakeStatus]::new('good')
if (-not (Stop-OwnedStatus $normal) -or $script:statusStopFailed -or -not $normal.Disposed) { throw 'normal cleanup oracle failed' }
`
	path := filepath.Join(t.TempDir(), "cleanup.ps1")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-File", path).CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatal("status cleanup oracle failed (output withheld)")
	}
}
