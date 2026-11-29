# Native qualification only: the hosted Windows runner owns this disposable
# ordinary account and the test owns every helper process and public fixture.
$ErrorActionPreference = 'Stop'
if (-not $IsWindows) { throw 'This qualification script requires Windows.' }

$testUser = 'goplsd-' + [Guid]::NewGuid().ToString('N').Substring(0, 10)
$testPassword = [Convert]::ToBase64String([System.Security.Cryptography.RandomNumberGenerator]::GetBytes(32)) + 'aA1!'
Write-Output "::add-mask::$testPassword"
$testPath = Join-Path $env:RUNNER_TEMP ('goplsd-foreign-' + [Guid]::NewGuid().ToString('N') + '.test.exe')
$accountCreated = $false
$savedEnvironment = @{}
foreach ($name in @('GOPLSD_TEST_FOREIGN_USER', 'GOPLSD_FOREIGN_USERNAME', 'GOPLSD_FOREIGN_PASSWORD', 'GOPLSD_REQUIRE_PRIVATE_IPC')) {
    $savedEnvironment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}

try {
    $securePassword = ConvertTo-SecureString $testPassword -AsPlainText -Force
    New-LocalUser -Name $testUser -Password $securePassword -Description 'Disposable goplsd native IPC qualification account' -AccountNeverExpires -PasswordNeverExpires | Out-Null
    $accountCreated = $true
    $ordinaryUsers = Get-LocalGroup -SID 'S-1-5-32-545'
    Add-LocalGroupMember -Group $ordinaryUsers -Member $testUser
    Start-Service -Name seclogon

    & go test -c -o $testPath ./internal/localipc
    if ($LASTEXITCODE -ne 0) { throw 'Compiling native Windows IPC qualification failed.' }

    $env:GOPLSD_TEST_FOREIGN_USER = '1'
    $env:GOPLSD_FOREIGN_USERNAME = $testUser
    $env:GOPLSD_FOREIGN_PASSWORD = $testPassword
    $env:GOPLSD_REQUIRE_PRIVATE_IPC = '1'
    & $testPath '-test.run=^TestWindowsForeignUserBoundary$' '-test.count=2' '-test.v' '-test.timeout=3m'
    if ($LASTEXITCODE -ne 0) { throw 'Native Windows foreign-user IPC qualification failed.' }
}
finally {
    try {
        foreach ($name in $savedEnvironment.Keys) {
            [Environment]::SetEnvironmentVariable($name, $savedEnvironment[$name], 'Process')
        }
        if (Test-Path -LiteralPath $testPath) { Remove-Item -LiteralPath $testPath -Force }
    }
    finally {
        # An environment/file cleanup error must not skip removal of the account.
        try {
            if ($accountCreated) { Remove-LocalUser -Name $testUser }
        }
        finally {
            $testPassword = $null
            $securePassword = $null
        }
    }
}
