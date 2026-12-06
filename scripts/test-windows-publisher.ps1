param([Parameter(Mandatory)] [string] $UnsignedExecutable)

$ErrorActionPreference = 'Stop'
$verifier = Join-Path $PSScriptRoot 'verify-windows-publisher.ps1'
$fixture = Join-Path $PSHOME 'pwsh.exe'
$publisher = (Get-AuthenticodeSignature -LiteralPath $fixture).SignerCertificate.Subject
if (-not $publisher) {
    throw 'The Windows runner needs an Authenticode-signed PowerShell executable for this check.'
}

$directory = [IO.Directory]::CreateTempSubdirectory('goplsd publisher ')
function Assert-Rejected([string] $Subject, [string] $Reason) {
    try {
        $null = & $verifier -BinDirectory $directory.FullName -PublisherSubject $Subject
    } catch {
        if ($_.Exception.Message.Contains($Reason)) {
            return
        }
        throw
    }
    throw "Expected Authenticode verification to fail with: $Reason"
}

try {
    foreach ($name in 'goplsd.exe', 'gopls.exe') {
        Copy-Item -LiteralPath $fixture -Destination (Join-Path $directory.FullName $name)
    }
    $evidence = & $verifier -BinDirectory $directory.FullName -PublisherSubject $publisher | ConvertFrom-Json
    $hash = (Get-FileHash -LiteralPath $fixture -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($evidence.publisherSubject -cne $publisher -or $evidence.binaries.'goplsd.exe'.sha256 -cne $hash -or
        $evidence.binaries.'gopls.exe'.sha256 -cne $hash) {
        throw 'Verification evidence must identify the publisher and exact file bytes for both executables.'
    }
    Assert-Rejected -Subject 'CN=Unrelated Test Publisher' -Reason 'unexpected Authenticode publisher'

    $backend = Join-Path $directory.FullName 'gopls.exe'
    Copy-Item -LiteralPath $UnsignedExecutable -Destination $backend -Force
    Assert-Rejected -Subject $publisher -Reason 'gopls.exe requires a valid embedded Authenticode signature'
} finally {
    $directory.Delete($true)
}
