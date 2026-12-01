# T17 native Windows package smoke. It runs ONLY the bytes of an extracted
# package with a minimal allowlisted Windows system PATH (no Bun, Node or Go)
# and proves those runtimes are unresolved before claiming runtime_required=false.
#
# Usage: scripts/smoke/package-smoke.ps1 -Archive <package.zip> -Version <v>
#
# Test-side supervisors own private Jobs and consoles; Core receives targeted
# Ctrl+Break and the TUI's terminal is observed before its Job is closed.
# The extraction/run/config/state root deliberately contains a space and CJK so
# the packaged EXEs, private state and lock paths are exercised under the same
# non-ASCII shape the release workflow uses.
param(
  [Parameter(Mandatory = $true)][string]$Archive,
  [Parameter(Mandatory = $true)][string]$Version
)

$ErrorActionPreference = 'Stop'

# Capture the caller's process PATH before the artifact run overwrites it with a
# stripped PATH, so the outermost cleanup finally can restore it unconditionally
# even when setup, a launch, parsing or cleanup fails.
$originalPath = [Environment]::GetEnvironmentVariable('PATH', [EnvironmentVariableTarget]::Process)

# Quote one argument for Start-Process, which joins its -ArgumentList with
# spaces and would otherwise split a path containing a space.
function Quote-Arg([string]$value) { return '"{0}"' -f $value }

function Test-OwnedCoreCleanExit([string]$LogPath) {
  $log = Get-Item -LiteralPath $LogPath -ErrorAction Stop
  if ($log.Length -gt 128 -or $log.Length -eq 0) { return $false }
  return ([IO.File]::ReadAllText($LogPath).Trim() -ceq 'CORE_CLEAN_EXIT Ctrl+Break zero_exit')
}

# Supervisor zero proves its private Job has zero active members. Its worker
# marker independently proves the Core child exited zero after Ctrl+Break.
# A normal stop must start within 110s of launch and complete within 60s;
# on timeout allow the supervisor's 300s watchdog plus cleanup/diagnostic grace
# to finish, but NEVER turn that abnormal path into a clean smoke result.
function Stop-OwnedCore($Process, [bool]$Attempted, [string]$LogPath, [string]$StopFile,
    [System.Diagnostics.Stopwatch]$Clock, [int]$WaitMilliseconds = 60000,
    [int]$DeadlineMilliseconds = 320000) {
  if (-not $Attempted) { return $true }
  if ($null -eq $Process -or $null -eq $Clock) { return $false }
  try {
    if (-not $Process.HasExited) { New-Item -ItemType File -Path $StopFile -Force | Out-Null }
    $withinPreStopBound = $Clock.ElapsedMilliseconds -le 110000
    $waitMilliseconds = if ($withinPreStopBound) { $WaitMilliseconds } else {
      [int][Math]::Max(0, $DeadlineMilliseconds - $Clock.ElapsedMilliseconds)
    }
    if (-not $Process.WaitForExit($waitMilliseconds)) {
      # A successful late watchdog cleanup is still a failed smoke. Waiting
      # only on the supervisor handle cannot be mistaken for Job proof.
      $remaining = [int][Math]::Max(0, $DeadlineMilliseconds - $Clock.ElapsedMilliseconds)
      if ($remaining -gt 0) { $Process.WaitForExit($remaining) | Out-Null }
      return $false
    }
    if (-not $withinPreStopBound -or $Process.ExitCode -ne 0) { return $false }
    return (Test-OwnedCoreCleanExit -LogPath $LogPath)
  } catch {
    # Lookup/launch/wait uncertainty cannot prove a clean Job exit. The
    # supervisor independently owns the Job and its absolute watchdog.
    return $false
  }
}

# The separate control selftest is childless. Only its launch-owned exact
# Process handle may be stopped; unlike Core, it has no descendant Job.
function Stop-OwnedControl($Process, [bool]$Attempted, [int]$WaitMilliseconds = 5000) {
  if (-not $Attempted) { return $true }
  if ($null -eq $Process) { return $false }
  try {
    if ($Process.WaitForExit(0)) { return $true }
    $Process.Kill()
    return $Process.WaitForExit($WaitMilliseconds)
  } catch { return $false }
}

$archivePath = (Resolve-Path -LiteralPath $Archive).Path
$base = if ([string]::IsNullOrWhiteSpace($env:RUNNER_TEMP)) { $env:TEMP } else { $env:RUNNER_TEMP }
# A unique run root per invocation under RUNNER_TEMP/TEMP. The previous fixed
# name was recursively pre-deleted, which could destroy unrelated work that
# happened to share it. The space+CJK shape is preserved, an occupied path fails
# closed, and cleanup removes only the directory this run created.
$run = Join-Path $base ("router package 测试 " + [Guid]::NewGuid().ToString('N'))
if (Test-Path -LiteralPath $run) {
  throw "package smoke run directory already exists: $run"
}
$runCreated = $false
New-Item -ItemType Directory -Path $run -ErrorAction Stop | Out-Null
$runCreated = $true

# Everything after creating the run root is wrapped to attempt bounded cleanup
# of both observers; private state is removed only after clean child-exit proof.
$serve = $null
$serveReopen = $null
$serveAttempted = $false
$serveReopenAttempted = $false
$serveClock = $null
$serveReopenClock = $null
$controlAttempted = $false
$controlCleanConfirmed = $true
$controlStopFailed = $false
$controlProc = $null
$tuiAttempted = $false
$tuiCleanConfirmed = $false
$serveStopFailed = $false
$serveReopenStopFailed = $false
$serveCleanConfirmed = $false
$serveReopenCleanConfirmed = $false
$passed = $false
$primaryError = $null
try {
  $extract = Join-Path $run "extract"
  Expand-Archive -LiteralPath $archivePath -DestinationPath $extract -Force
  $tops = @(Get-ChildItem -LiteralPath $extract)
  if ($tops.Count -ne 1 -or -not $tops[0].PSIsContainer) {
    throw "archive must contain exactly one top-level directory"
  }
  $pkg = $tops[0].FullName
  $exe = Join-Path $pkg "sluice.exe"
  $tui = Join-Path $pkg "router-tui.exe"
  foreach ($p in @($exe, $tui)) {
    if (-not (Test-Path -LiteralPath $p -PathType Leaf)) { throw "missing packaged executable: $p" }
  }

  # Build test tooling before stripping PATH, outside the archive/payload.
  $consoleHelper = Join-Path $run 'console-observer.exe'
  Push-Location -LiteralPath (Join-Path $PSScriptRoot '../..')
  try {
    & go build -o $consoleHelper ./scripts/smoke/console
    if ($LASTEXITCODE -ne 0) { throw 'console observer build failed' }
  } finally { Pop-Location }

  # A minimal, allowlisted Windows system PATH for the smoke children. This is
  # intentionally not a substring filter: setup-go adds a versioned toolchain bin
  # directory that such a filter would miss.
  $systemPath = @(
    (Join-Path $env:SystemRoot 'System32'),
    (Join-Path $env:SystemRoot 'System32\Wbem'),
    (Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0'),
    $env:SystemRoot
  ) | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -Unique
  if ($systemPath.Count -eq 0) { throw "no Windows system PATH entries available" }
  $env:PATH = ($systemPath -join ';')
  foreach ($tool in 'bun', 'node', 'go') {
    if (Get-Command $tool -ErrorAction SilentlyContinue) {
      throw "development runtime '$tool' is still resolvable on the stripped PATH"
    }
  }

  $stateDir = Join-Path $run "state"
  # init must create its own private parent, not inherit the run root's DACL.
  $cfgPath = Join-Path $run "config/config.toml"

  Write-Output "== version =="
  $actualVersion = & $exe version | Out-String
  if ($LASTEXITCODE -ne 0) { throw "packaged version failed" }
  if (-not $actualVersion.StartsWith("sluice $Version ", [StringComparison]::Ordinal)) {
    throw "unexpected version output"
  }
  $actualVersion | Out-File -FilePath (Join-Path $run "version.log") -Encoding utf8

  Write-Output "== init =="
  $initArgs = @('--config', $cfgPath, '--state-dir', $stateDir, 'init')
  & $exe @initArgs | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "packaged init failed" }
  foreach ($artifact in @($cfgPath, (Join-Path $stateDir 'data-token'),
      (Join-Path $stateDir 'control-token'), (Join-Path $stateDir 'session-hmac-key'))) {
    if (-not (Test-Path -LiteralPath $artifact -PathType Leaf) -or
        (Get-Item -LiteralPath $artifact).Length -eq 0) { throw "missing init artifact" }
  }

  $env:SMOKE_A_KEY = 'smoke-a'
  $env:SMOKE_B_KEY = 'smoke-b'
  @"
schema_version = 4

[server]
data_addr = "127.0.0.1:18787"
control_addr = "127.0.0.1:18788"

"@ | Set-Content -LiteralPath $cfgPath -Encoding utf8NoBOM
  # init owns the private state DACL; replace only its newly created router.json.
  @'
{"version":1,"models":[{"id":"same-model","context_limit":8192,"output_limit":1024}],"providers":[{"id":"a","preset":null,"base_url":"http://127.0.0.1:18881/v1","auth":{"type":"env","env":"SMOKE_A_KEY"},"models":[{"model":"same-model","upstream":"same-model"}]},{"id":"b","preset":null,"base_url":"http://127.0.0.1:18882/v1","auth":{"type":"env","env":"SMOKE_B_KEY"},"models":[{"model":"same-model","upstream":"same-model"}]},{"id":"c","preset":null,"base_url":"http://127.0.0.1:18883/v1","auth":{"type":"api","key":"T12_SYNTHETIC_C_KEY"},"models":[{"model":"same-model","upstream":"same-model"}]}],"links":[{"id":"smoke","models":["same-model"],"model":"same-model","providers":["a","b","c"]}],"retired":{"providers":[]}}
'@ | Set-Content -LiteralPath (Join-Path $stateDir 'router.json') -Encoding utf8NoBOM
  $checkArgs = @('--config', $cfgPath, '--state-dir', $stateDir, 'config', 'check')
  & $exe @checkArgs | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "packaged config check failed" }

  Write-Output "== serve + health =="
  $stopFile = Join-Path $run 'core.stop'
  $serveArgs = @('core', (Quote-Arg $stopFile), '--synthetic-upstreams', (Quote-Arg $run), (Quote-Arg $exe), '--config', (Quote-Arg $cfgPath), '--state-dir', (Quote-Arg $stateDir), 'serve')
  $serveClock = [System.Diagnostics.Stopwatch]::StartNew()
  $serveAttempted = $true
  $serve = Start-Process -FilePath $consoleHelper -PassThru -NoNewWindow `
    -ArgumentList $serveArgs `
    -RedirectStandardOutput (Join-Path $run "serve.out") -RedirectStandardError (Join-Path $run "serve.err")

  $ready = $false
  for ($i = 0; $i -lt 60; $i++) {
    try {
      $health = Invoke-RestMethod -Uri "http://127.0.0.1:18787/healthz" -TimeoutSec 2
      if ($health.ready) { $ready = $true; break }
    } catch { Start-Sleep -Milliseconds 500 }
  }
  if (-not $ready) { throw "health never became ready" }
  # Health can only be served after the Job is assigned and its watchdog armed.
  # Keep the pre-launch clock on readiness failure; reset only on proven ready.
  $serveClock.Restart()

  Write-Output "== packaged router status --json against the running Core =="
  $statusArgs = @('--config', $cfgPath, '--state-dir', $stateDir, 'status', '--json')
  # Native status byte capture
  $script:statusStopFailed = $false
  $script:statusOwnedProcesses = [Collections.Generic.List[object]]::new()
  # Status is childless. Keep every launch-owned handle until exit/reap is
  # positively confirmed; failure is sticky across initial and reopen captures.
  function Stop-OwnedStatus($Process) {
    $confirmed = $false
    try {
      if ($null -ne $Process) {
        if (-not $Process.HasExited) { $Process.Kill() }
        $confirmed = $Process.WaitForExit(5000)
      }
    } catch { $confirmed = $false }
    if (-not $confirmed) { $script:statusStopFailed = $true }
    if ($confirmed) { $Process.Dispose() }
    return $confirmed
  }
  function Get-NativeStatusBytes([string]$Executable, [string[]]$Arguments) {
    $process = $null
    $bytes = [IO.MemoryStream]::new()
    try {
      $start = [Diagnostics.ProcessStartInfo]::new($Executable)
      $start.UseShellExecute = $false
      $start.CreateNoWindow = $true
      $start.RedirectStandardOutput = $true
      $start.RedirectStandardError = $true
      foreach ($argument in $Arguments) { $start.ArgumentList.Add($argument) }
      $process = [Diagnostics.Process]::Start($start)
      $script:statusOwnedProcesses.Add($process)
      # Never read either TextReader: preserve invalid UTF-8 for strict decoding.
      $streams = @($process.StandardOutput.BaseStream, $process.StandardError.BaseStream)
      $buffers = @([byte[]]::new(8192), [byte[]]::new(8192))
      $reads = @($streams[0].ReadAsync($buffers[0], 0, 8192), $streams[1].ReadAsync($buffers[1], 0, 8192))
      $done = @($false, $false)
      $counts = @(0, 0)
      $clock = [Diagnostics.Stopwatch]::StartNew()
      while (-not ($done[0] -and $done[1] -and $process.HasExited)) {
        if ($clock.ElapsedMilliseconds -ge 15000) { throw 'status deadline' }
        for ($i = 0; $i -lt 2; $i++) {
          if (-not $done[$i] -and $reads[$i].IsCompleted) {
            $count = $reads[$i].GetAwaiter().GetResult()
            if ($count -eq 0) { $done[$i] = $true; continue }
            $counts[$i] += $count
            if ($counts[$i] -gt 524288) { throw 'status size' }
            if ($i -eq 0) { $bytes.Write($buffers[$i], 0, $count) }
            $reads[$i] = $streams[$i].ReadAsync($buffers[$i], 0, 8192)
          }
        }
        Start-Sleep -Milliseconds 10
      }
      if ($process.ExitCode -ne 0) { throw 'status exit' }
      # Unary comma keeps byte[] intact across the PowerShell output pipeline.
      return ,$bytes.ToArray()
    } catch {
      throw 'package-smoke: API3 status check failed'
    } finally {
      try {
        if (-not (Stop-OwnedStatus $process)) {
          throw 'package-smoke: owned status exit unconfirmed; protected run root retained'
        }
      } finally {
        $bytes.Dispose()
      }
    }
  }
  # End native status byte capture
  $statusRaw = Get-NativeStatusBytes $exe $statusArgs
  # API3 status validator
  function Assert-API3Status([byte[]]$statusRaw, [string]$Provider = 'a', [string]$Generation = '1') {
  $statusDoc = $null
  try {
    if ($statusRaw.Length -gt 524288) { throw 'status size' }
    $statusText = [Text.UTF8Encoding]::new($false, $true).GetString($statusRaw)
    $options = [System.Text.Json.JsonDocumentOptions]::new()
    $options.MaxDepth = 64
    $statusDoc = [System.Text.Json.JsonDocument]::Parse($statusText, $options)
    function Assert-UniqueStatusKeys($element) {
      if ($element.ValueKind -eq [System.Text.Json.JsonValueKind]::Object) {
        $names = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
        foreach ($property in $element.EnumerateObject()) {
          if (-not $names.Add($property.Name)) { throw 'status duplicate' }
          Assert-UniqueStatusKeys $property.Value
        }
      } elseif ($element.ValueKind -eq [System.Text.Json.JsonValueKind]::Array) {
        foreach ($child in $element.EnumerateArray()) { Assert-UniqueStatusKeys $child }
      }
    }
    Assert-UniqueStatusKeys $statusDoc.RootElement
    $s = $statusDoc.RootElement
    $major = $s.GetProperty('api_version')
    if ($major.ValueKind -ne [System.Text.Json.JsonValueKind]::Number -or $major.GetRawText() -cne '3') { throw 'status major' }
    if ($s.GetProperty('data_state').GetString() -cne 'ready' -or -not $s.GetProperty('status').GetProperty('ready').GetBoolean()) { throw 'status readiness' }
    if ($s.GetProperty('server_epoch').GetString() -cnotmatch '\A[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}\z') { throw 'status epoch' }
    $seq = $s.GetProperty('sequence').GetString()
    if ($seq -cnotmatch '\A(0|[1-9][0-9]{0,18})\z' -or ($seq.Length -eq 19 -and [StringComparer]::Ordinal.Compare($seq, '9223372036854775807') -gt 0)) { throw 'status sequence' }
    foreach ($property in $s.EnumerateObject()) {
      if ($property.Name -cin @('routing_mode','configured','registry','legacy_settings')) { throw 'removed status field' }
    }
    if ($s.GetProperty('providers').GetArrayLength() -ne 3 -or $s.GetProperty('endpoints').GetArrayLength() -ne 1 -or $s.GetProperty('selections').GetArrayLength() -ne 1) { throw 'status config shape' }
    $selection = $s.GetProperty('selections')[0]
    if ($selection.GetProperty('endpoint').GetString() -cne 'smoke' -or $selection.GetProperty('current').GetString() -cne $Provider -or $selection.GetProperty('generation').GetString() -cne $Generation) { throw 'status selection' }
  } catch {
    throw 'package-smoke: API3 status check failed'
  } finally {
    if ($null -ne $statusDoc) { $statusDoc.Dispose() }
  }
  }
  Assert-API3Status $statusRaw
  # End API3 status validator

  Write-Output "== authenticated GET /v1/models with the generated data token =="
  $dataToken = (Get-Content -LiteralPath (Join-Path $stateDir 'data-token') -Raw).Trim()
  $models = Invoke-RestMethod -Uri "http://127.0.0.1:18787/v1/models" `
    -Headers @{ Authorization = "Bearer $dataToken" } -TimeoutSec 5
  if ($models.data[0].id -ne 'smoke') { throw "authenticated models returned an unexpected model" }

  Write-Output "== wrong data token is rejected with 401 =="
  # A different well-formed 43-byte base64url token; it stays in memory and is
  # never written to a log.
  $wrongToken = 'A' * 43
  $wrongStatus = 0
  try {
    Invoke-WebRequest -Uri "http://127.0.0.1:18787/v1/models" `
      -Headers @{ Authorization = "Bearer $wrongToken" } -TimeoutSec 5 -UseBasicParsing | Out-Null
    $wrongStatus = 200
  } catch {
    if ($null -ne $_.Exception.Response) { $wrongStatus = [int]$_.Exception.Response.StatusCode } else { $wrongStatus = -1 }
  }
  if ($wrongStatus -ne 401) { throw "wrong data token returned $wrongStatus, want 401" }

  Write-Output '== same-model actual use + tool continuation/new-turn =='
  $chatHeaders = @{Authorization = "Bearer $dataToken"; 'X-Session-Id' = 'T12_SMOKE_PRIVATE_SESSION'}
  $first = @{model = 'smoke'; messages = @(@{role = 'user'; content = 'first'}); tools = @(@{type = 'function'; function = @{name = 'read'}})}
  $firstResponse = Invoke-RestMethod -Uri 'http://127.0.0.1:18787/v1/chat/completions' -Method Post -Headers $chatHeaders -ContentType 'application/json' -Body ($first | ConvertTo-Json -Depth 64 -Compress) -TimeoutSec 10
  $assistant = $firstResponse.choices[0].message
  if ($assistant.tool_calls[0].function.arguments -cne '{"value":9007199254740993}') { throw 'client tool arguments changed' }
  $useB = Get-NativeStatusBytes $exe @('--config', $cfgPath, '--state-dir', $stateDir, 'use', 'b', '--endpoint', 'smoke', '--json')
  $selectedB = [Text.UTF8Encoding]::new($false, $true).GetString($useB) | ConvertFrom-Json
  if ($selectedB.current -cne 'b' -or $selectedB.generation -ne 2 -or -not $selectedB.changed) { throw 'actual use B failed' }
  $continuation = @{model = 'smoke'; messages = @(@{role = 'user'; content = 'first'}, $assistant, @{role = 'tool'; tool_call_id = 'smoke-call'; content = 'synthetic result'})}
  Invoke-RestMethod -Uri 'http://127.0.0.1:18787/v1/chat/completions' -Method Post -Headers $chatHeaders -ContentType 'application/json' -Body ($continuation | ConvertTo-Json -Depth 64 -Compress) -TimeoutSec 10 | Out-Null
  $newTurn = @{model = 'smoke'; messages = @(@{role = 'user'; content = 'new'})}
  Invoke-RestMethod -Uri 'http://127.0.0.1:18787/v1/chat/completions' -Method Post -Headers $chatHeaders -ContentType 'application/json' -Body ($newTurn | ConvertTo-Json -Depth 64 -Compress) -TimeoutSec 10 | Out-Null
  $useC = Get-NativeStatusBytes $exe @('--config', $cfgPath, '--state-dir', $stateDir, 'use', 'c', '--endpoint', 'smoke', '--json')
  $selectedC = [Text.UTF8Encoding]::new($false, $true).GetString($useC) | ConvertFrom-Json
  if ($selectedC.current -cne 'c' -or $selectedC.generation -ne 3 -or -not $selectedC.changed) { throw 'actual use C failed' }
  Invoke-RestMethod -Uri 'http://127.0.0.1:18787/v1/chat/completions' -Method Post -Headers $chatHeaders -ContentType 'application/json' -Body ($newTurn | ConvertTo-Json -Depth 64 -Compress) -TimeoutSec 10 | Out-Null
  $counts = Get-Content -LiteralPath (Join-Path $run 'counts.json') -Raw | ConvertFrom-Json
  if ($counts.a -ne 2 -or $counts.b -ne 1 -or $counts.c -ne 1) { throw 'selected upstream counts/replay changed' }

  Write-Output "== packaged router-tui selftest while Core runs =="
  $tuiAttempted = $true
  # Same extracted TUI bytes and running Core for visible/hidden cursor sizes,
  # including both native boundaries. The helper seeds only BEFORE its baseline;
  # zero + exact marker proves initial equality AND read-only 50/250/500ms checks.
  foreach ($seed in @(@{size=25; visible=1}, @{size=60; visible=0}, @{size=1; visible=1}, @{size=100; visible=0})) {
    $tuiObservation = & $consoleHelper --cursor-baseline $seed.size $seed.visible tui $tui | Out-String
    if ($LASTEXITCODE -ne 0 -or $tuiObservation.Trim() -cne 'TUI_RESTORED zero_exit modes main_buffer cursor product_frame native_library') {
      throw 'packaged TUI lifecycle observation failed'
    }
  }
  # This latch stays false on ANY seed failure, including after earlier passes.
  $tuiCleanConfirmed = $true

  Write-Output "== frozen v2 router-tui control self-test rejects v3 Core =="
  $controlToken = (Get-Content -LiteralPath (Join-Path $stateDir 'control-token') -Raw).Trim()
  if ($dataToken -ceq $controlToken) { throw "generated data and control bearer tokens are equal" }
  $controlOut = Join-Path $run "tui-control.out"
  $controlErr = Join-Path $run "tui-control.err"
  try {
    $start = [System.Diagnostics.ProcessStartInfo]::new($tui)
    $start.WorkingDirectory = Split-Path -Parent $tui
    $start.UseShellExecute = $false
    $start.RedirectStandardOutput = $true
    $start.RedirectStandardError = $true
    $start.Environment.Clear()
    foreach ($name in @('SystemRoot','WINDIR','PATH','TEMP','TMP')) {
      $value = [Environment]::GetEnvironmentVariable($name, [EnvironmentVariableTarget]::Process)
      if ($null -ne $value) { $start.Environment[$name] = $value }
    }
    $start.Environment['ROUTER_TUI_CONTROL_SELFTEST'] = '1'
    $start.Environment['ROUTER_TUI_CONTROL_SELFTEST_TIMEOUT_MS'] = '5000'
    $start.Environment['ROUTER_CONTROL_URL'] = 'http://127.0.0.1:18788'
    $start.Environment['ROUTER_CONTROL_TOKEN'] = $controlToken
    $controlAttempted = $true
    $controlCleanConfirmed = $false
    $controlProc = [System.Diagnostics.Process]::Start($start)
    # Drain concurrently with a fixed cap; protocol has exactly one short line.
    $outBuffer = [char[]]::new(4096)
    $errBuffer = [char[]]::new(4096)
    $outRead = $controlProc.StandardOutput.ReadBlockAsync($outBuffer, 0, $outBuffer.Length)
    $errRead = $controlProc.StandardError.ReadBlockAsync($errBuffer, 0, $errBuffer.Length)
    if (-not $controlProc.WaitForExit(15000)) { throw 'control self-test timed out' }
    if (-not $outRead.Wait(2000) -or -not $errRead.Wait(2000)) { throw 'control output drain timed out' }
    if ($outRead.Result -eq $outBuffer.Length -or $errRead.Result -eq $errBuffer.Length) { throw 'control output exceeded bound' }
    [IO.File]::WriteAllText($controlOut, [string]::new($outBuffer, 0, $outRead.Result))
    [IO.File]::WriteAllText($controlErr, [string]::new($errBuffer, 0, $errRead.Result))
  } finally {
    $controlCleanConfirmed = Stop-OwnedControl -Process $controlProc -Attempted $controlAttempted
    if (-not $controlCleanConfirmed) { $controlStopFailed = $true }
  }
  if (-not $controlCleanConfirmed) { throw 'control cleanup unconfirmed' }
  if ($null -eq $controlProc) { throw "control self-test launch failed" }
  if ($controlProc.ExitCode -ne 1) { throw "frozen TUI must reject v3 Core with exit 1 (got $($controlProc.ExitCode))" }
  # Frozen TUI emits nothing on incompatibility. Keep exact-byte and no-leak gates.
  if ((Get-Item -LiteralPath $controlOut).Length -ne 0) { throw "control self-test wrote to stdout" }
  if ((Get-Item -LiteralPath $controlErr).Length -ne 0) { throw "frozen incompatible TUI stderr was not empty" }
  $controlErrText = [System.IO.File]::ReadAllText($controlErr)
  $controlOutText = [System.IO.File]::ReadAllText($controlOut)
  if ($controlErrText.Contains($controlToken) -or $controlErrText.Contains($dataToken) -or `
      $controlOutText.Contains($controlToken) -or $controlOutText.Contains($dataToken)) {
    throw "control self-test output leaked a token"
  }

  Write-Output "== health still succeeds after both TUI self-tests exit =="
  $health2 = Invoke-RestMethod -Uri "http://127.0.0.1:18787/healthz" -TimeoutSec 2
  if (-not $health2.ready) { throw "health failed after the TUI self-tests exited" }

  Write-Output '== Core Ctrl+Break clean shutdown =='
  if (-not (Stop-OwnedCore -Process $serve -Attempted $serveAttempted `
      -LogPath (Join-Path $run 'serve.out') -StopFile $stopFile -Clock $serveClock)) {
    $serveStopFailed = $true
    throw 'Core supervisor clean Job exit unconfirmed'
  }
  $serveCleanConfirmed = $true

  # Close/reopen gate: start the packaged Core again through the same
  # console-observer from the SAME extracted archive, config and private state.
  # stopFile is cleared first so the reopened Core is not signalled immediately.
  # The child inherits the already-stripped system PATH, so no Bun/Node/Go
  # runtime is resolvable; the outer cleanup finally always owns this observer.
  Write-Output '== reopen: packaged Core from the same extracted archive, config and private state =='
  Remove-Item -LiteralPath $stopFile -Force -ErrorAction SilentlyContinue
  $serveReopenArgs = @('core', (Quote-Arg $stopFile), '--synthetic-upstreams', (Quote-Arg $run), (Quote-Arg $exe), '--config', (Quote-Arg $cfgPath), '--state-dir', (Quote-Arg $stateDir), 'serve')
  $serveReopenClock = [System.Diagnostics.Stopwatch]::StartNew()
  $serveReopenAttempted = $true
  $serveReopen = Start-Process -FilePath $consoleHelper -PassThru -NoNewWindow `
    -ArgumentList $serveReopenArgs `
    -RedirectStandardOutput (Join-Path $run "serve-reopen.out") -RedirectStandardError (Join-Path $run "serve-reopen.err")

  $reopenReady = $false
  for ($i = 0; $i -lt 60; $i++) {
    try {
      $reopenHealth = Invoke-RestMethod -Uri "http://127.0.0.1:18787/healthz" -TimeoutSec 2
      if ($reopenHealth.ready) { $reopenReady = $true; break }
    } catch { Start-Sleep -Milliseconds 500 }
  }
  if (-not $reopenReady) { throw "reopened Core health never became ready" }
  $serveReopenClock.Restart()

  Write-Output "== reopened packaged router status --json =="
  $reopenStatusRaw = Get-NativeStatusBytes $exe $statusArgs
  Assert-API3Status $reopenStatusRaw c 3

  Write-Output "== reopened authenticated GET /v1/models with the original data token =="
  $reopenDataToken = (Get-Content -LiteralPath (Join-Path $stateDir 'data-token') -Raw).Trim()
  if ($reopenDataToken -cne $dataToken) { throw "reopened Core did not reuse the original data token" }
  $reopenModels = Invoke-RestMethod -Uri "http://127.0.0.1:18787/v1/models" `
    -Headers @{ Authorization = "Bearer $reopenDataToken" } -TimeoutSec 5
  if ($reopenModels.data[0].id -ne 'smoke') { throw "reopened models returned an unexpected model" }

  Write-Output '== reopened Core Ctrl+Break clean shutdown =='
  if (-not (Stop-OwnedCore -Process $serveReopen -Attempted $serveReopenAttempted `
      -LogPath (Join-Path $run 'serve-reopen.out') -StopFile $stopFile -Clock $serveReopenClock)) {
    $serveReopenStopFailed = $true
    throw 'reopened Core supervisor clean Job exit unconfirmed'
  }
  $serveReopenCleanConfirmed = $true

  $passed = $true
} catch {
  $primaryError = $_
} finally {
  # Delete private state only with positive clean-child evidence for EVERY
  # attempted launch. A forced/unknown exit retains the protected ephemeral
  # state; never unlink it under a possibly-live Core child.
  $stopError = $null
  $cleanupError = $null
  $pathError = $null
  $cleanExitsConfirmed = -not ($serveStopFailed -or $serveReopenStopFailed)
  try {
    try {
      if (-not $serveCleanConfirmed -and -not (Stop-OwnedCore -Process $serve -Attempted $serveAttempted `
          -LogPath (Join-Path $run 'serve.out') -StopFile $stopFile -Clock $serveClock)) {
        $cleanExitsConfirmed = $false
        $stopError = 'failed to stop router serve: clean Core exit unconfirmed'
      }
    } catch {
      $cleanExitsConfirmed = $false
      $stopError = 'failed to stop router serve: clean Core exit unconfirmed'
    }
    try {
      if (-not $serveReopenCleanConfirmed -and -not (Stop-OwnedCore -Process $serveReopen -Attempted $serveReopenAttempted `
          -LogPath (Join-Path $run 'serve-reopen.out') -StopFile $stopFile -Clock $serveReopenClock)) {
        $cleanExitsConfirmed = $false
        if ($null -eq $stopError) { $stopError = 'failed to stop reopened router serve: clean Core exit unconfirmed' }
      }
    } catch {
      $cleanExitsConfirmed = $false
      if ($null -eq $stopError) { $stopError = 'failed to stop reopened router serve: clean Core exit unconfirmed' }
    }
    try {
      $controlCleanConfirmed = Stop-OwnedControl -Process $controlProc -Attempted $controlAttempted
      if (-not $controlCleanConfirmed -and $null -eq $stopError) {
        $stopError = 'failed to stop control selftest: exit unconfirmed'
      }
    } catch {
      $controlCleanConfirmed = $false
      if ($null -eq $stopError) { $stopError = 'failed to stop control selftest: exit unconfirmed' }
    }
  } finally {
    try {
      if ($runCreated -and (Test-Path -LiteralPath $run)) {
        if ($cleanExitsConfirmed -and $controlCleanConfirmed -and -not $controlStopFailed -and -not $script:statusStopFailed -and
            (-not $tuiAttempted -or $tuiCleanConfirmed)) {
          Remove-Item -Recurse -Force -LiteralPath $run
        } else {
          Write-Output 'package-smoke: owned process exit unconfirmed; protected run root retained'
          if ($null -eq $stopError) { $stopError = 'owned process exit unconfirmed; protected run root retained' }
        }
      }
    } catch {
      $cleanupError = 'failed to remove the package smoke run root'
    }
    foreach ($owned in @($controlProc, $serve, $serveReopen)) {
      if ($null -ne $owned) {
        try { $owned.Dispose() } catch {
          if ($null -eq $cleanupError) { $cleanupError = 'failed to release an owned process handle' }
        }
      }
    }
  }
  # Restore the caller's original process PATH unconditionally, after the owned
  # process and run root are cleaned up. A restoration failure is reported last
  # so it never masks a primary, stop or cleanup error.
  try {
    [Environment]::SetEnvironmentVariable('PATH', $originalPath, [EnvironmentVariableTarget]::Process)
  } catch {
    $pathError = 'failed to restore the process PATH'
  }
  if ($null -ne $primaryError) { throw $primaryError }
  if ($null -ne $stopError) { throw $stopError }
  if ($null -ne $cleanupError) { throw $cleanupError }
  if ($null -ne $pathError) { throw $pathError }
}

if ($passed) { Write-Output "SMOKE_PASS windows" }
