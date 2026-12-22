Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

# Setup passes the published directory as the process working directory. A path
# can contain PowerShell metacharacters and smart quotes, even inside literals.
$launcher = [IO.Path]::Combine([Environment]::CurrentDirectory, 'windshare.exe')
if ($RuleAction -eq 'add-missing' -and -not [IO.File]::Exists($launcher)) { exit 2 }
Set-Location -LiteralPath $PSHOME
[Environment]::CurrentDirectory = $PSHOME
$encodedPath = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($launcher))
$compressed = [IO.MemoryStream]::new([Convert]::FromBase64String($packedWriter))
$reader = [IO.StreamReader]::new([IO.Compression.GZipStream]::new($compressed, [IO.Compression.CompressionMode]::Decompress))
try { $writer = $reader.ReadToEnd() } finally { $reader.Dispose() }
$RulesScript = @"
`$Executable = [Text.Encoding]::Unicode.GetString([Convert]::FromBase64String('$encodedPath'))
`$RuleAction = '$RuleAction'
$writer
"@

# The CLI consumes JSON. Setup needs the writer's exit code, including UAC cancellation.
try {
    $result = Invoke-WindShareElevation -RulesScript $RulesScript | ConvertFrom-Json
    if ($null -eq $result.Code) { exit $unknownExit }
} catch { exit $unknownExit }
# Inno receives a single exit status. Preserve the difference between a no-op,
# an ordinary failure, and a failure after a persistent change.
if ($result.Code -eq 0) {
    if ($result.Changed) { exit 0 }
    if ($RuleAction -eq 'add-missing' -and $result.OwnedBefore -eq 0) { exit $preservedExit }
    exit $unchangedExit
}
if ($result.PSObject.Properties['Changed'] -and $result.Changed) { exit $partialExit }
exit $result.Code
