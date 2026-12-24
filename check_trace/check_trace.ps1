param(
    [string]$Project = "llm-agent-proxy",
    [string]$PhoenixUrl = "http://localhost:6006"
)

# The proxy writes last_trace_id.txt to the repo root (parent of this script's dir).
$traceFile = Join-Path (Split-Path $PSScriptRoot -Parent) "last_trace_id.txt"

if (-not (Test-Path $traceFile)) {
    Write-Host "FAIL: last_trace_id.txt not found at $traceFile - proxy did not write a trace_id"
    exit 1
}
$traceId = (Get-Content $traceFile -Raw).Trim()
$traceId = (Get-Content $traceFile -Raw).Trim()

if ($traceId -notmatch '^[0-9a-fA-F]{16}([0-9a-fA-F]{16})?$') {
    Write-Host "FAIL: last_trace_id.txt is not a hex string (16 or 32 chars): '$traceId'"
    exit 1
}

Start-Sleep -Seconds 2

try {
    $response = Invoke-RestMethod -Uri "$PhoenixUrl/v1/projects/$Project/spans?trace_id=$traceId&limit=1000" -Method Get
} catch {
    Write-Host "FAIL: Phoenix not reachable at $PhoenixUrl - check that the container is running ($_)"
    exit 1
}

$spans = $response.data

if (-not $spans -or @($spans).Count -eq 0) {
    Write-Host "FAIL: no spans found for trace_id=$traceId (check the project name)"
    exit 1
}

$spanIds = $spans | ForEach-Object { $_.context.span_id }
$rootCount = 0
$bad = @()

foreach ($s in $spans) {
    $parentId = $s.parent_id
    if ([string]::IsNullOrEmpty($parentId)) {
        $rootCount++
    } elseif ($spanIds -notcontains $parentId) {
        $bad += [PSCustomObject]@{
            Name          = $s.name
            SpanId        = $s.context.span_id
            MissingParent = $parentId
        }
    }
}

if ($rootCount -ne 1) {
    Write-Host "FAIL: $rootCount root spans found (expected 1) in trace $traceId"
    exit 1
}
if ($bad.Count -gt 0) {
    Write-Host "FAIL: spans with a parent outside the trace:"
    $bad | ConvertTo-Json | Write-Host
    exit 1
}

# --- Session coherence: one CodeWhale session must live in one trace. ---
# The proxy stamps every span with session.id = the trace id of the root turn.
# If the proxy loses the parent span context between turns, later turns open a
# NEW trace but keep the OLD session.id — the session scatters across traces.
$sessionIds = @($spans | ForEach-Object { $_.attributes.'session.id' } |
    Where-Object { -not [string]::IsNullOrEmpty($_) } | Sort-Object -Unique)

if ($sessionIds.Count -gt 1) {
    Write-Host "FAIL: $($sessionIds.Count) distinct session.id values inside trace $traceId - spans of several sessions mixed"
    exit 1
}

$sessionId = $null
if ($sessionIds.Count -eq 1) {
    $sessionId = $sessionIds[0]

    # Invariant: a correctly correlated session keeps every span in its root
    # trace, so session.id must equal the trace id under test.
    if ($sessionId -ne $traceId) {
        Write-Host "FAIL: spans of session $sessionId ended up in trace $traceId - session spans scattered across traces"
        exit 1
    }

    # Direct check: no span of this session may live in any other trace.
    try {
        $allResponse = Invoke-RestMethod -Uri "$PhoenixUrl/v1/projects/$Project/spans?limit=1000" -Method Get
    } catch {
        Write-Host "FAIL: could not list project spans to check for scattered spans ($_)"
        exit 1
    }
    $stray = @($allResponse.data | Where-Object {
        $_.attributes.'session.id' -eq $sessionId -and $_.context.trace_id -ne $traceId
    })
    if ($stray.Count -gt 0) {
        Write-Host "FAIL: session $sessionId has $($stray.Count) span(s) outside trace ${traceId}:"
        $stray | ForEach-Object {
            Write-Host ("  trace={0} span={1} name={2} step={3}" -f $_.context.trace_id, $_.context.span_id, $_.name, $_.attributes.'agent.step')
        }
        exit 1
    }
}

Write-Host "OK: $(@($spans).Count) spans, all parents intact"
exit 0
