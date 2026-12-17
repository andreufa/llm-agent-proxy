# mock_upstream.ps1
# Фейковый апстрим для проверки починки голых glob в llm-agent-proxy.
#
# На любой POST /v1/chat/completions возвращает стрим с tool_calls,
# где в arguments голый glob: {"pattern":"TODO","include":["*.js"]}.
# Прокси должен переписать его в ["./*.js"] перед отдачей клиенту.
#
# Запуск:   pwsh -File mock_upstream.ps1 [-Port 19999]

param(
    [int]$Port = 19999
)

$ErrorActionPreference = 'Stop'

# SSE-тело. Аргументы намеренно разбиты на две дельты, чтобы проверить
# склейку фрагментов в реврайтере.
$sseBody = @'
data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_mock_1","type":"function","function":{"name":"grep_files","arguments":"{\"pattern\":\"TODO\",\"include\":[\"*.js"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"]}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

'@

# Нормализуем переносы строк к LF, чтобы стрим был ровным.
$sseBody = $sseBody -replace "`r`n", "`n"
$bytes = [System.Text.Encoding]::UTF8.GetBytes($sseBody)

$listener = New-Object System.Net.HttpListener
$listener.Prefixes.Add("http://localhost:$Port/")
$listener.Start()
Write-Host "Mock upstream listening on http://localhost:$Port/ (Ctrl+C to stop)"

try {
    while ($listener.IsListening) {
        $ctx = $listener.GetContext()
        try {
            # Полностью читаем тело запроса, чтобы прокси не упёрся в reset
            # в середине отправки истории.
            $null = $ctx.Request.InputStream.CopyTo([System.IO.Stream]::Null)

            $resp = $ctx.Response
            $resp.StatusCode = 200
            $resp.ContentType = "text/event-stream"
            $resp.ContentLength64 = $bytes.Length
            $resp.OutputStream.Write($bytes, 0, $bytes.Length)
            $resp.OutputStream.Flush()
            $resp.Close()
        }
        catch {
            Write-Host "request error: $_"
        }
    }
}
finally {
    $listener.Stop()
    $listener.Close()
}
