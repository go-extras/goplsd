param(
    [Parameter(Mandatory)] [string] $DoneFile,
    [Parameter(Mandatory)] [string] $OutputPath
)

$ErrorActionPreference = 'Stop'
$processes = @{}
$sampleCount = 0
$output = [System.IO.StreamWriter]::new($OutputPath)
try {
    while ($sampleCount -lt 4096 -and -not (Test-Path -LiteralPath $DoneFile)) {
        foreach ($candidate in [System.Diagnostics.Process]::GetProcessesByName('gopls')) {
            try {
                $now = [DateTime]::UtcNow
                $started = $candidate.StartTime.ToUniversalTime()
                if (($now - $started).TotalSeconds -lt 1) {
                    continue
                }
                # Cache the classification by process identity, since a PID
                # can be reused. Keep the command line out of the evidence.
                $identity = "$($candidate.Id):$($started.Ticks)"
                if (-not $processes.ContainsKey($identity)) {
                    $kind = 'unknown'
                    $parent = $null
                    try {
                        $details = Get-CimInstance -ClassName Win32_Process -Filter "ProcessId=$($candidate.Id)" `
                            -Property ParentProcessId, CommandLine -OperationTimeoutSec 1
                        if ($details) {
                            $parent = $details.ParentProcessId
                            if ($details.CommandLine -match '^\s*(?:"[^"]+"|\S+)\s+version\s*$') {
                                $kind = 'version'
                            } elseif ($details.CommandLine) {
                                $kind = 'other'
                            }
                        }
                    } catch {
                        # CPU and thread samples are useful without CIM.
                    }
                    $processes[$identity] = @{ kind = $kind; parent = $parent }
                }
                $states = @{}
                foreach ($thread in $candidate.Threads) {
                    $state = [string] $thread.ThreadState
                    if ($state -eq 'Wait') {
                        $state = "Wait:$($thread.WaitReason)"
                    }
                    $states[$state] = [int] $states[$state] + 1
                }
                $sample = [ordered] @{
                    at = [DateTime]::UtcNow.ToString('o')
                    started = $started.ToString('o')
                    pid = $candidate.Id
                    parent = $processes[$identity].parent
                    kind = $processes[$identity].kind
                    userMs = $candidate.UserProcessorTime.TotalMilliseconds
                    kernelMs = $candidate.PrivilegedProcessorTime.TotalMilliseconds
                    threads = $states
                }
                $output.WriteLine(($sample | ConvertTo-Json -Compress))
                $sampleCount++
            } catch [System.InvalidOperationException], [System.ComponentModel.Win32Exception] {
                # The process or a thread can exit during sampling.
            } finally {
                $candidate.Dispose()
            }
        }
        Start-Sleep -Milliseconds 250
    }
} finally {
    $output.Dispose()
}
