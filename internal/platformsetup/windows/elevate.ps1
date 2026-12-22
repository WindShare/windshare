param(
    [Parameter(Mandatory)][string]$PackedWriter,
    [string]$WriterBindings,
    [scriptblock]$StartWriter = { param($Info) [Diagnostics.Process]::Start($Info) },
    [int]$WriterTimeoutMilliseconds = 30000
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$pipe = $null
$process = $null
$connection = $null
$exited = $null
$resultTimeoutMilliseconds = 5000
$pipeBufferBytes = 4096
try {
    # Both callers embed the writer to avoid loading code from a writable directory.
    $compressed = [IO.MemoryStream]::new([Convert]::FromBase64String($PackedWriter))
    $reader = [IO.StreamReader]::new([IO.Compression.GZipStream]::new($compressed, [IO.Compression.CompressionMode]::Decompress))
    try { $rulesScript = $reader.ReadToEnd() } finally { $reader.Dispose() }
    $pipeName = 'windshare-network-' + [Guid]::NewGuid().ToString('N')
    $security = [IO.Pipes.PipeSecurity]::new()
    $security.SetAccessRuleProtection($true, $false)
    $user = [Security.Principal.WindowsIdentity]::GetCurrent()
    try { $userSid = $user.User } finally { $user.Dispose() }
    # A standard user may authorize with a different administrator account.
    $administratorSid = [Security.Principal.SecurityIdentifier]::new([Security.Principal.WellKnownSidType]::BuiltinAdministratorsSid, $null)
    foreach ($sid in @($userSid, $administratorSid)) {
        $security.AddAccessRule([IO.Pipes.PipeAccessRule]::new($sid, [IO.Pipes.PipeAccessRights]::ReadWrite, [Security.AccessControl.AccessControlType]::Allow))
    }
    $pipe = [IO.Pipes.NamedPipeServerStream]::new($pipeName, [IO.Pipes.PipeDirection]::In, 1,
        [IO.Pipes.PipeTransmissionMode]::Byte, [IO.Pipes.PipeOptions]::Asynchronous, $pipeBufferBytes, $pipeBufferBytes, $security)
    $connection = $pipe.BeginWaitForConnection($null, $null)
    # Process creation excludes UAC consent but counts a stalled PowerShell startup.
    $childScript = @"
`$ErrorActionPreference = 'Stop'
`$ResultPipe = '$pipeName'
`$WriterDeadline = [Diagnostics.Process]::GetCurrentProcess().StartTime.ToUniversalTime().AddMilliseconds($WriterTimeoutMilliseconds)
$WriterBindings
$rulesScript
"@
    $encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($childScript))
    # Windows PowerShell's Start-Process discards the native error on ShellExecute
    # failure. Process.Start preserves ERROR_CANCELLED even on localized systems.
    $info = [Diagnostics.ProcessStartInfo]::new((Join-Path $PSHOME 'powershell.exe'))
    $info.UseShellExecute = $true
    $info.Verb = 'runas'
    $info.WindowStyle = [Diagnostics.ProcessWindowStyle]::Hidden
    $info.WorkingDirectory = $PSHOME
    $info.Arguments = "-NoLogo -NoProfile -NonInteractive -EncodedCommand $encoded"
    $process = & $StartWriter $info
    if ($null -eq $process) { throw 'The firewall rule writer did not start.' }
    # A child can fail before it opens the pipe. Borrow its handle so Process
    # retains ownership, and prefer a delivered result when both are signalled.
    $exited = [Threading.ManualResetEvent]::new($false)
    $exited.SafeWaitHandle = [Microsoft.Win32.SafeHandles.SafeWaitHandle]::new($process.Handle, $false)
    $ready = [Threading.WaitHandle]::WaitAny(@($connection.AsyncWaitHandle, $exited), $WriterTimeoutMilliseconds)
    if ($ready -eq [Threading.WaitHandle]::WaitTimeout) { throw 'Timed out waiting for the firewall rule writer.' }
    if ($ready -eq 1 -and -not $connection.IsCompleted) {
        throw "Firewall rule writer exited before reporting a result (exit $($process.ExitCode))."
    }
    $pipe.EndWaitForConnection($connection)
    $reader = [IO.StreamReader]::new($pipe, [Text.UTF8Encoding]::new($false))
    try {
        $read = $reader.ReadLineAsync()
        if (-not $read.Wait($resultTimeoutMilliseconds)) { throw 'Timed out reading the firewall rule result.' }
        $result = $read.Result | ConvertFrom-Json
        if (-not $process.WaitForExit($resultTimeoutMilliseconds)) { throw 'The firewall rule writer did not exit.' }
        if ($result.Code -isnot [int] -or $result.Changed -isnot [bool] -or $result.Code -ne $process.ExitCode) {
            throw 'The firewall rule writer returned an inconsistent result.'
        }
        $result | ConvertTo-Json -Compress
    } finally { $reader.Dispose() }
} catch {
    # An already submitted change can commit after the pipe closes.
    $code = $null
    if ($null -eq $process) {
        $code = 1
        $exception = $_.Exception
        while ($null -ne $exception) {
            if ($exception -is [ComponentModel.Win32Exception]) { $code = $exception.NativeErrorCode; break }
            $exception = $exception.InnerException
        }
    }
    @{ Code = $code; Detail = $_.Exception.Message } | ConvertTo-Json -Compress
} finally {
    if ($null -ne $exited) { $exited.Dispose() }
    if ($null -ne $process) { $process.Dispose() }
    if ($null -ne $pipe) { $pipe.Dispose() }
    if ($null -ne $connection) { $connection.AsyncWaitHandle.Dispose() }
}
