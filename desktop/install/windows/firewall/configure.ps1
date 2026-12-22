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
# Only confirmed successes carry policy evidence. Leave native errors intact.
if ($result.Code -eq 0) {
    $status = if ($result.Changed) { 0 }
        elseif ($RuleAction -eq 'add-missing' -and $result.OwnedBefore -eq 0) { $preservedExit }
        else { $unchangedExit }
    if ($result.PreservedBlock) { $status = $status -bor $preservedBlockFlag }
    exit $status
}
if ($result.PSObject.Properties['Changed'] -and $result.Changed) { exit $partialExit }
exit $result.Code
