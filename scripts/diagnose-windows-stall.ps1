# Diagnostic for issue #183, used only on a temporary branch. It records
# Microsoft Defender's own performance trace and system-wide CPU, disk, and
# memory counters while the native tests run, without changing any
# protection setting, test, or deadline.
param(
    [Parameter(Mandatory)] [string] $Directory,
    [Parameter(Mandatory)] [int] $Seconds,
    [Parameter(Mandatory)] [string] $DoneFile
)

$ErrorActionPreference = 'Stop'
$etl = Join-Path $Directory 'defender.etl'
$recording = Start-Job -ScriptBlock {
    param($Path, $Duration)
    New-MpPerformanceRecording -RecordTo $Path -Seconds $Duration
} -ArgumentList $etl, $Seconds
$counters = '\Processor(_Total)\% Processor Time', '\System\Processor Queue Length',
    '\PhysicalDisk(_Total)\Current Disk Queue Length', '\PhysicalDisk(_Total)\% Disk Time',
    '\Memory\Available MBytes'
$output = [System.IO.StreamWriter]::new((Join-Path $Directory 'counters.csv'))
try {
    $output.WriteLine('utc,counter,value')
    $deadline = [DateTime]::UtcNow.AddSeconds($Seconds)
    while ([DateTime]::UtcNow -lt $deadline -and -not (Test-Path -LiteralPath $DoneFile)) {
        $sample = Get-Counter -Counter $counters -SampleInterval 1 -MaxSamples 1
        foreach ($value in $sample.CounterSamples) {
            # Drop the machine name from the counter path.
            $name = $value.Path -replace '^\\\\[^\\]+', ''
            $output.WriteLine(('{0:o},{1},{2}' -f $sample.Timestamp.ToUniversalTime(), $name, $value.CookedValue))
        }
        $output.Flush()
    }
} finally {
    $output.Dispose()
}
Wait-Job $recording | Out-Null
Receive-Job $recording *>&1 | Out-File -LiteralPath (Join-Path $Directory 'recorder.log')
Write-Host ("recording state {0}, {1} bytes" -f $recording.State,
    $(if (Test-Path -LiteralPath $etl) { (Get-Item -LiteralPath $etl).Length } else { 0 }))
