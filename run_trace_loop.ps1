param(
    [string]$ProjectDir = "C:\Golang\TRAINIG\Agents\llm-agent-proxy",
    [string]$CheckDir   = "$ProjectDir\check_trace",
    [string]$ProxyPort  = "8080",
    [int]$MaxIterations = 5
)

$TaskPrompt = "How many packages are in this project? Use the tools available to you."

function Stop-PortListener([int]$port) {
    Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue |
        Select-Object -ExpandProperty OwningProcess -Unique |
        ForEach-Object { Stop-Process -Id $_ -Force -ErrorAction SilentlyContinue }
}

function Wait-PortReady([int]$port, [int]$timeoutSec = 15) {
    $deadline = (Get-Date).AddSeconds($timeoutSec)
    while ((Get-Date) -lt $deadline) {
        if (Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue) {
            return $true
        }
        Start-Sleep -Milliseconds 300
    }
    return $false
}

Set-Location $ProjectDir

for ($i = 1; $i -le $MaxIterations; $i++) {
    Write-Host "`n=== Iteration $i of $MaxIterations ===" -ForegroundColor Cyan

    # 1. Rebuild the proxy. Compiler output is captured and passed to CodeWhale.
    $buildOut = go build -o agent-proxy.exe . 2>&1 | Out-String
    if ($LASTEXITCODE -ne 0) {
        Write-Host "Build failed - handing compiler errors to CodeWhale" -ForegroundColor Yellow
        Write-Host $buildOut
        codewhale exec --continue "go build failed with these errors: $buildOut Fix the Go code so it compiles. Do not run the server."
        continue
    }

    # 2. Restart the proxy with logs to files, then wait until the port is ready.
    Stop-PortListener $ProxyPort
    Start-Sleep -Milliseconds 500
    Start-Process -FilePath ".\agent-proxy.exe" -NoNewWindow `
        -RedirectStandardOutput "proxy_stdout.log" -RedirectStandardError "proxy_stderr.log"

    if (-not (Wait-PortReady $ProxyPort)) {
        Write-Host "FAIL: proxy did not start within 15 seconds - checking stderr" -ForegroundColor Yellow
        $stderrLog = Get-Content "proxy_stderr.log" -Raw -ErrorAction SilentlyContinue
        codewhale exec --continue "The proxy failed to start (port $ProxyPort not listening after 15s). Its stderr log: $stderrLog Diagnose and fix. Do not run the server."
        continue
    }

    # 3. Run CodeWhale with provider=proxy. Its LLM calls flow through the
    #    proxy and generate the traces we are about to validate.
    $env:CODEWHALE_PROVIDER = "proxy"
    Write-Host "Running CodeWhale task through the proxy..." -ForegroundColor Cyan
    codewhale exec $TaskPrompt
    if ($LASTEXITCODE -ne 0) {
        Write-Host "CodeWhale task session exited with code $LASTEXITCODE" -ForegroundColor Yellow
    }

    # 4. Trace validation. After the session, last_trace_id.txt holds the
    #    trace of the LAST LLM call CodeWhale made.
    $checkOut = & powershell.exe -NoProfile -ExecutionPolicy Bypass `
        -File "$CheckDir\check_trace.ps1" 2>&1 | Out-String
    Write-Host $checkOut

    if ($LASTEXITCODE -eq 0) {
        Write-Host "`nGOAL ACHIEVED: all spans have valid parents" -ForegroundColor Green
        break
    }

    # 5. Feedback loop to CodeWhale: same session, FAIL log attached.
    $prompt = @"
The trace validation script failed on iteration $i. Its output:
$checkOut

The trace id under test is in check_trace\last_trace_id.txt.
Fix the Go code so every span has a valid parent in the trace. Rebuild is not your job: the driver builds and runs.
"@
    codewhale exec --continue $prompt
}
