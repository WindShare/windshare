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
    # Only the packaging child should see the test key and output directory.
    $build = [Diagnostics.ProcessStartInfo]::new('node', 'desktop/package.mjs debug')
    $build.WorkingDirectory = (Resolve-Path "$PSScriptRoot/../../../..").Path
    $build.UseShellExecute = $false
    $build.Environment['WINDSHARE_DESKTOP_OUT'] = $signedOut
    $build.Environment['WINDSHARE_SIGNING_THUMBPRINT'] = $cert.Thumbprint
    # Unset selects development and keeps Cargo's option_env! inputs identical
    # to the unsigned builds, so changing the signer never relinks the runtime.
    foreach ($setting in 'WINDSHARE_INSTALL_CHANNEL', 'WINDSHARE_PACKAGE_VERSION', 'WINDSHARE_RELEASE_VERSION',
        'WINDSHARE_SIGNING_TIMESTAMP_URL', 'WINDSHARE_DESKTOP_CHECKSUM_MANIFEST') {
        [void]$build.Environment.Remove($setting)
    }
    foreach ($mode in 'sparse-msix', 'classic') {
        $build.Environment['WINDSHARE_WINDOWS_REGISTRATION_MODE'] = $mode
        if ($mode -eq 'sparse-msix') {
            $build.Environment['WINDSHARE_PACKAGE_PUBLISHER'] = $publisher
        } else {
            [void]$build.Environment.Remove('WINDSHARE_PACKAGE_PUBLISHER')
        }
        $process = [Diagnostics.Process]::Start($build)
        try {
            $process.WaitForExit()
            if ($process.ExitCode -ne 0) { throw "Signed $mode packaging failed with exit code $($process.ExitCode)" }
        } finally {
            $process.Dispose()
        }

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
    try {
        if ($cert) {
            Remove-Item -LiteralPath "Cert:\CurrentUser\My\$($cert.Thumbprint)" -DeleteKey
        }
    } finally {
        Remove-Item -LiteralPath $signedOut -Recurse -Force
    }
}
