Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

# Never publish builds signed with the test certificate.
$signedOut = [IO.Directory]::CreateTempSubdirectory('windshare-ci-signed-').FullName
$publisher = 'CN=WindShare CI Test'
$cert = $null
try {
    $cert = New-SelfSignedCertificate -Type Custom -Subject $publisher `
        -KeyUsage DigitalSignature -KeyExportPolicy NonExportable `
        -CertStoreLocation 'Cert:\CurrentUser\My' -NotAfter (Get-Date).AddHours(2) `
        -TextExtension @('2.5.29.37={text}1.3.6.1.5.5.7.3.3')
    $env:WINDSHARE_DESKTOP_OUT = $signedOut
    $env:WINDSHARE_SIGNING_THUMBPRINT = $cert.Thumbprint
    foreach ($mode in 'sparse-msix', 'classic') {
        $env:WINDSHARE_WINDOWS_REGISTRATION_MODE = $mode
        $env:WINDSHARE_PACKAGE_PUBLISHER = if ($mode -eq 'sparse-msix') { $publisher }
        node desktop/package.mjs debug
        if ($LASTEXITCODE -ne 0) { throw "Signed $mode packaging failed with exit code $LASTEXITCODE" }

        $suffix = if ($mode -eq 'sparse-msix') { '-sparse-msix' } else { '' }
        $installer = Join-Path $signedOut "windshare-desktop-windows-amd64-debug$suffix.exe"
        $signature = Get-AuthenticodeSignature -LiteralPath $installer
        if (-not $signature.SignerCertificate -or $signature.SignerCertificate.Thumbprint -ne $cert.Thumbprint -or
            $signature.Status -eq 'HashMismatch') {
            throw "Unexpected $mode signature ($($signature.Status)), expected signer $($cert.Thumbprint)"
        }
    }
    node "$PSScriptRoot/signed-recovery.mjs" $cert.Thumbprint
    if ($LASTEXITCODE -ne 0) { throw "Signed recovery failed with exit code $LASTEXITCODE" }
} finally {
    Remove-Item Env:WINDSHARE_DESKTOP_OUT, Env:WINDSHARE_PACKAGE_PUBLISHER, Env:WINDSHARE_SIGNING_THUMBPRINT, `
        Env:WINDSHARE_WINDOWS_REGISTRATION_MODE -ErrorAction SilentlyContinue
    if ($cert) {
        Remove-Item -LiteralPath "Cert:\CurrentUser\My\$($cert.Thumbprint)" -DeleteKey
    }
    Remove-Item -LiteralPath $signedOut -Recurse -Force
}
