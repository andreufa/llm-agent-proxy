param(
    [string]$Project = "llm-agent-proxy",
    [string]$PhoenixUrl = "http://localhost:6006"
)

# Resolve the trace file relative to THIS script's location, not the caller's cwd.
$traceFile = Join-Path $PSScriptRoot "last_trace_id.txt"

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

Write-Host "OK: $(@($spans).Count) spans, all parents intact"
exit 0
