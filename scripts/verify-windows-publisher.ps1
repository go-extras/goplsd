param(
    [Parameter(Mandatory)] [string] $BinDirectory,
    [Parameter(Mandatory)] [ValidateNotNullOrEmpty()] [string] $PublisherSubject
)

$ErrorActionPreference = 'Stop'
if (-not $IsWindows) {
    throw 'Publisher verification requires PowerShell 7 on Windows.'
}

$binaries = [ordered]@{}
foreach ($name in 'goplsd.exe', 'gopls.exe') {
    $item = Get-Item -LiteralPath (Join-Path $BinDirectory $name)
    if ($item -isnot [IO.FileInfo] -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw "$name must be a regular executable file."
    }
    # Keep the executable open for shared reads only throughout both checks.
    $file = [IO.File]::Open($item.FullName, 'Open', 'Read', 'Read')
    try {
        $signature = Get-AuthenticodeSignature -LiteralPath $item.FullName
        if ($signature.Status -ne 'Valid' -or $signature.SignatureType -ne 'Authenticode' -or
            $null -eq $signature.SignerCertificate) {
            throw "$name requires a valid embedded Authenticode signature (status: $($signature.Status))."
        }
        if ($signature.SignerCertificate.Subject -cne $PublisherSubject) {
            throw "$name has an unexpected Authenticode publisher."
        }
        if ($null -eq $signature.TimeStamperCertificate) {
            throw "$name requires a trusted Authenticode timestamp."
        }
        $sha256 = [Security.Cryptography.HashAlgorithmName]::SHA256
        $binaries[$name] = [ordered]@{
            sha256 = (Get-FileHash -InputStream $file -Algorithm SHA256).Hash.ToLowerInvariant()
            signerSHA256 = $signature.SignerCertificate.GetCertHashString($sha256).ToLowerInvariant()
            timestampSignerSHA256 = $signature.TimeStamperCertificate.GetCertHashString($sha256).ToLowerInvariant()
        }
    } finally {
        $file.Dispose()
    }
}

[ordered]@{ publisherSubject = $PublisherSubject; binaries = $binaries } | ConvertTo-Json -Depth 4
