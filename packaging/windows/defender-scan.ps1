# Scans Windows programs and installers with Microsoft Defender before a
# release (publish-release.sh and promote-release.sh run it).
#
#   powershell -NoProfile -ExecutionPolicy Bypass -File packaging/windows/defender-scan.ps1 FILE [FILE...]
#
# FILE may contain wildcards. Every file is scanned as a copy in the Temp
# folder, so that an exclusion for a build folder cannot hide a finding.
# Nothing is started, removed or uploaded.
# Exit code: 0 all clean, 1 the scan could not be done, 2 something reported.
param([Parameter(Mandatory = $true, ValueFromRemainingArguments = $true)][string[]]$Files)
$ErrorActionPreference = 'Stop'
$tmp = $null
try {
    $mp = Get-ChildItem 'C:\ProgramData\Microsoft\Windows Defender\Platform\*\MpCmdRun.exe' -ErrorAction SilentlyContinue |
        Sort-Object LastWriteTime | Select-Object -Last 1
    if (-not $mp) { throw 'Microsoft Defender was not found' }
    # The newest signatures, as far as this account may fetch them.
    & $mp.FullName -SignatureUpdate | Out-Null
    $st = Get-MpComputerStatus
    $age = ((Get-Date) - $st.AntivirusSignatureLastUpdated).TotalDays
    "Defender signatures $($st.AntivirusSignatureVersion) of $($st.AntivirusSignatureLastUpdated.ToString('yyyy-MM-dd HH:mm'))"
    if ($age -gt 3) { throw "the signatures are $([int]$age) days old" }
    $list = foreach ($f in $Files) {
        $x = @(Get-Item -Path $f -ErrorAction SilentlyContinue | Where-Object { -not $_.PSIsContainer })
        if ($x.Count -eq 0) { throw "no file matches $f" }
        $x
    }
    $tmp = Join-Path ([IO.Path]::GetTempPath()) ('defscan-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory $tmp | Out-Null
    $bad = 0; $n = 0
    foreach ($f in $list) {
        $n++
        $dir = New-Item -ItemType Directory (Join-Path $tmp $n)
        $copy = Join-Path $dir.FullName $f.Name
        $why = ''
        try {
            Copy-Item -LiteralPath $f.FullName $copy
            $o = & $mp.FullName -Scan -ScanType 3 -File $copy -DisableRemediation
            $code = $LASTEXITCODE
        } catch {
            # Real-time protection may block the copy before the scan.
            $o = @(); $code = -1; $why = $_.Exception.Message
        }
        $threat = ($o | Select-String 'Threat\s+:\s*(.+)$' | ForEach-Object { $_.Matches[0].Groups[1].Value.Trim() } | Select-Object -Unique) -join ', '
        if ($threat) { $bad++; "REPORTED  $($f.Name)  $threat" }
        elseif ($code -eq 0 -and ($o -match 'found no threats')) { "clean     $($f.Name)" }
        else { throw "$($f.Name) could not be scanned (exit $code) $why $($o -join ' ')" }
    }
    if ($bad -gt 0) { "$bad of $n reported: do not release before the reason is known"; exit 2 }
    "$n scanned, all clean"
    exit 0
} catch {
    "SCAN FAILED: $($_.Exception.Message)"
    exit 1
} finally {
    if ($tmp -and (Test-Path $tmp)) { Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue }
}
