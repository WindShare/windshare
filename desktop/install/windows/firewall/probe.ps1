Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$launcher = [IO.Path]::Combine([Environment]::CurrentDirectory, 'windshare.exe')
Set-Location -LiteralPath $PSHOME
[Environment]::CurrentDirectory = $PSHOME

# The provider can stall during shutdown. This process owns only a read-only
# query, so it can exit at the deadline without waiting for runspace disposal.
$query = [PowerShell]::Create()
$null = $query.AddScript(${function:Read-WindShareRules}).AddArgument($launcher)
$pending = $query.BeginInvoke()
if (-not $pending.AsyncWaitHandle.WaitOne($queryTimeoutMilliseconds)) {
    [Environment]::Exit($timeoutExit)
}
try { $result = $query.EndInvoke($pending) } finally { $query.Dispose() }
if ($result.Count -ne 1 -or $result[0] -isnot [bool]) { exit 1 }
if ($result[0]) { exit 0 }
exit $absentExit
