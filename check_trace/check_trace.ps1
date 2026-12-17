param(
    [string]$Project = "llm-agent-proxy",
    [string]$PhoenixUrl = "http://localhost:6006"
)

if (-not (Test-Path "last_trace_id.txt")) {
    Write-Host "FAIL: файл last_trace_id.txt не найден — прокси не записал trace_id"
    exit 1
}
$traceId = (Get-Content "last_trace_id.txt" -Raw).Trim()

if ($traceId -notmatch '^[0-9a-fA-F]{16}([0-9a-fA-F]{16})?$') {
    Write-Host "FAIL: в last_trace_id.txt не hex-строка (16 или 32 символа): '$traceId'"
    exit 1
}

Start-Sleep -Seconds 2

try {
    $response = Invoke-RestMethod -Uri "$PhoenixUrl/v1/projects/$Project/spans?trace_id=$TraceId&limit=1000" -Method Get
} catch {
    Write-Host "FAIL: Phoenix не отвечает на $PhoenixUrl — проверь, что контейнер запущен ($_)"
    exit 1
}

$spans = $response.data

if (-not $spans -or @($spans).Count -eq 0) {
    Write-Host "FAIL: спанов для trace_id=$TraceId не найдено (проверь имя проекта)"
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
    Write-Host "FAIL: корневых спанов $rootCount (ожидался 1) в трейсе $TraceId"
    exit 1
}
if ($bad.Count -gt 0) {
    Write-Host "FAIL: спаны с родителем вне трейса:"
    $bad | ConvertTo-Json | Write-Host
    exit 1
}

Write-Host "OK: $(@($spans).Count) спанов, все родители на месте"
exit 0
