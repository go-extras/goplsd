param(
    [Parameter(Mandatory)]
    [ValidateSet('Start', 'Finish')]
    [string] $Phase
)

$ErrorActionPreference = 'Stop'
$provider = 'Microsoft-Windows-Kernel-Process'
$traceSession = "goplsd-native-$env:GITHUB_RUN_ID-$env:GITHUB_RUN_ATTEMPT"
$traceDirectory = Join-Path $env:RUNNER_TEMP $traceSession
$traceFile = Join-Path $traceDirectory 'processes.etl'

if ($Phase -eq 'Start') {
    New-Item -ItemType Directory -Path $traceDirectory | Out-Null
    # Process start/exit events only; omit thread and image-load events.
    & logman.exe start $traceSession -p $provider 0x10 4 -bs 64 -nb 32 64 -o $traceFile -ets
    if ($LASTEXITCODE -ne 0) {
        throw 'Could not start the native process trace.'
    }
    return
}

# Record a known version process after the tests. This validates decoding
# without warming the test's backend first.
$probePID = 0
$probeExit = $null
$savedGoDebug = $env:GODEBUG
try {
    $env:GODEBUG = 'inittrace=1'
    $probe = Start-Process -FilePath $env:GOPLSD_TEST_PRIVATE_GOPLS -ArgumentList 'version' -PassThru -NoNewWindow `
        -RedirectStandardOutput (Join-Path $traceDirectory 'probe.out') `
        -RedirectStandardError (Join-Path $traceDirectory 'probe.err')
    $probePID = $probe.Id
    if ($probe.WaitForExit(10000)) {
        $probeExit = $probe.ExitCode
    } else {
        $probe.Kill()
        $probe.WaitForExit(1000) | Out-Null
    }
} finally {
    $env:GODEBUG = $savedGoDebug
    & logman.exe stop $traceSession -ets
    if ($LASTEXITCODE -ne 0) {
        throw 'Could not stop the native process trace.'
    }
}
$packageMarkers = @(Select-String -LiteralPath (Join-Path $traceDirectory 'probe.err') -Pattern '^init [A-Za-z0-9._/-]+ @').Count

$roles = @{
    'userdaemon.test.exe' = 'userdaemon-test'
    'service.test.exe' = 'service-test'
    'backend.test.exe' = 'backend-test'
    'goplsd.exe' = 'broker'
    'goplsd-version-progress.exe' = 'diagnostic-broker'
    'gopls.exe' = 'backend'
    'go.exe' = 'go'
}
$started = @{}
$rows = [System.Collections.Generic.List[object]]::new()
try {
    Get-WinEvent -Path $traceFile -Oldest | ForEach-Object {
        if ($_.ProviderName -ne $provider -or $_.Id -notin 1, 2) {
            return
        }
        $eventXml = [xml] $_.ToXml()
        $fields = @{}
        foreach ($field in $eventXml.Event.EventData.Data) {
            $fields[$field.GetAttribute('Name')] = $field.InnerText
        }
        if (-not $fields.ContainsKey('ProcessID')) {
            return
        }
        $processID = [uint32] $fields['ProcessID']
        $utc = $_.TimeCreated.ToUniversalTime().ToString('o')
        if ($_.Id -eq 1) {
            $parentID = [uint32] $fields['ParentProcessID']
            $role = $roles[[System.IO.Path]::GetFileName([string] $fields['ImageName']).ToLowerInvariant()]
            if (-not $role -or ($role -eq 'go' -and -not $started.ContainsKey($parentID))) {
                return
            }
            $started[$processID] = $role
            $rows.Add([ordered] @{ at = $utc; event = 'start'; pid = $processID; parent = $parentID; role = $role })
        } elseif ($started.ContainsKey($processID)) {
            $rows.Add([ordered] @{ at = $utc; event = 'stop'; pid = $processID; role = $started[$processID] })
            $started.Remove($processID)
        }
    }

    # Publish only the allowlisted roles and process relationships. Raw ETL
    # and command lines never leave the ephemeral runner.
    [ordered] @{ calibrationPID = $probePID; calibrationExit = $probeExit; calibrationInitMarkers = $packageMarkers; events = $rows } |
        ConvertTo-Json -Depth 4 | Set-Content -Encoding utf8NoBOM 'dist/native-windows-processes.json'
    $probeEvents = @($rows | Where-Object { $_.pid -eq $probePID -and $_.role -eq 'backend' })
    if ($probeExit -ne 0 -or $packageMarkers -eq 0 -or @($probeEvents | Where-Object event -eq 'start').Count -ne 1 -or
        @($probeEvents | Where-Object event -eq 'stop').Count -ne 1) {
        throw 'The post-test calibration did not produce both expected backend events.'
    }
    Write-Output "Verified process trace with $($rows.Count) scoped events."
} finally {
    Remove-Item -LiteralPath $traceFile, (Join-Path $traceDirectory 'probe.out'), (Join-Path $traceDirectory 'probe.err') `
        -Force -ErrorAction SilentlyContinue
}
