param(
    [string]$ProjectDir = "C:\Golang\TRAINIG\Agents\llm-agent-proxy",
    [string]$CheckDir   = "$ProjectDir\check_trace",
    [string]$ProxyPort  = "8080",
    [string]$AskUrl     = "http://localhost:8080/ask",
    [string]$AskBody    = '{"message":"Сложи 2 и 2"}',
    [int]$MaxIterations = 5
)

function Stop-PortListener([int]$port) {
    Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue |
        Select-Object -ExpandProperty OwningProcess -Unique |
        ForEach-Object { Stop-Process -Id $_ -Force -ErrorAction SilentlyContinue }
}

Set-Location $ProjectDir

for ($i = 1; $i -le $MaxIterations; $i++) {
    Write-Host "`n=== Итерация $i из $MaxIterations ===" -ForegroundColor Cyan

    # 1. Пересборка прокси. Ошибка компиляции -> сразу в CodeWhale.
    go build -o agent-proxy.exe .
    if ($LASTEXITCODE -ne 0) {
        Write-Host "Сборка упала — отправляю компилятор CodeWhale" -ForegroundColor Yellow
        codewhale exec --continue "go build failed with errors above in this repo. Fix the Go code so it compiles. Do not run the server."
        continue
    }

    # 2. Перезапуск прокси с логами в файл.
    Stop-PortListener $ProxyPort
    Start-Sleep -Milliseconds 500
    Start-Process -FilePath ".\agent-proxy.exe" -NoNewWindow `
        -RedirectStandardOutput "proxy_stdout.log" -RedirectStandardError "proxy_stderr.log"
    Start-Sleep -Seconds 2

    # 3. Тестовый запрос: рождает новый трейс и обновляет last_trace_id.txt.
    try {
        $resp = Invoke-RestMethod -Uri $AskUrl -Method Post -Body $AskBody `
            -ContentType "application/json" -TimeoutSec 120
        Write-Host "Запрос прошёл, ответ: $($resp | ConvertTo-Json -Compress -Depth 3)"
    } catch {
        Write-Host "FAIL: прокси не ответил на тестовый запрос: $_" -ForegroundColor Yellow
        codewhale exec --continue "The proxy at /ask returned an error: $_. Diagnose and fix. Do not run the server."
        continue
    }

    # 4. Валидация трейса.
    $checkOut = & powershell.exe -NoProfile -ExecutionPolicy Bypass `
        -File "$CheckDir\check_trace.ps1" 2>&1 | Out-String
    Write-Host $checkOut

    if ($LASTEXITCODE -eq 0) {
        Write-Host "`nGOAL ACHIEVED: все спаны с корректным родительством" -ForegroundColor Green
        break
    }

    # 5. Фидбек в CodeWhale: продолжаем ту же сессию с логом FAIL.
    $prompt = @"
The trace validation script failed on iteration $i. Its output:
$checkOut

The trace id under test is in check_trace\last_trace_id.txt.
Fix the Go code so every span has a valid parent in the trace. Rebuild is not your job: the driver builds and runs.
"@
    codewhale exec --continue $prompt
}
