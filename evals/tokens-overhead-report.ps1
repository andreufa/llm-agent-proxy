# Печатает proxy vs direct раскладку токенов из JSON-выхлопа promptfoo.
# CLI-сводка promptfoo группирует токены по id провайдера (имя модели) и
# схлопывает proxy/direct в одну строку — этот скрипт достаёт разбивку из
# results.prompts[], где каждый маршрут лежит своим элементом.
#
# Использование:
#   promptfoo eval -c evals/tokens-overhead.yaml --no-cache -o evals/tokens-overhead.json
#   .\evals\tokens-overhead-report.ps1
param(
    [string]$Json = "evals/tokens-overhead.json"
)

if (-not (Test-Path $Json)) {
    Write-Error "Не найден $Json. Сначала: promptfoo eval -c evals/tokens-overhead.yaml --no-cache -o $Json"
    exit 1
}

$j = Get-Content $Json -Raw | ConvertFrom-Json

$rows = foreach ($p in $j.results.prompts) {
    $tu = $p.metrics.tokenUsage
    $label = [string]$p.provider
    $route, $model = $label -split ':', 2
    [pscustomobject]@{
        Model      = $model
        Route      = $route
        Prompt     = [int]$tu.prompt
        Completion = [int]$tu.completion
        Reasoning  = [int]$tu.completionDetails.reasoning
        Total      = [int]$tu.total
        Requests   = [int]$tu.numRequests
    }
}

"Токены по маршруту:"
$rows | Sort-Object Model, Route |
    Format-Table Model, Route, Prompt, Completion, Reasoning, Total, Requests -AutoSize

"Оверхед прокси (proxy - direct), по модели:"
foreach ($g in ($rows | Group-Object Model)) {
    $proxy  = $g.Group | Where-Object { $_.Route -eq 'proxy' }
    $direct = $g.Group | Where-Object { $_.Route -eq 'direct' }
    if ($proxy -and $direct) {
        $dP = $proxy.Prompt     - $direct.Prompt
        $dC = $proxy.Completion - $direct.Completion
        $dR = $proxy.Reasoning  - $direct.Reasoning
        $dT = $proxy.Total      - $direct.Total
        "{0,-10} prompt {1,5} | completion {2,5} | reasoning {3,5} | total {4,5}" `
            -f $g.Name, $dP, $dC, $dR, $dT
    }
}
