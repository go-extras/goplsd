param(
    [Parameter(Mandatory)] [string] $DoneFile,
    [Parameter(Mandatory)] [string] $OutputPath
)

$ErrorActionPreference = 'Stop'
$output = [System.IO.StreamWriter]::new($OutputPath)
try {
    while (-not (Test-Path -LiteralPath $DoneFile)) {
        foreach ($candidate in [System.Diagnostics.Process]::GetProcessesByName('gopls')) {
            try {
                $now = [DateTime]::UtcNow
                if (($now - $candidate.StartTime.ToUniversalTime()).TotalSeconds -lt 1) {
                    continue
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
                    at = $now.ToString('o')
                    pid = $candidate.Id
                    userMs = $candidate.UserProcessorTime.TotalMilliseconds
                    kernelMs = $candidate.PrivilegedProcessorTime.TotalMilliseconds
                    threads = $states
                }
                $output.WriteLine(($sample | ConvertTo-Json -Compress))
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
