$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest
. "$PSScriptRoot/msi-command.ps1"

$pwsh = (Get-Process -Id $PID).Path
$options = @("-NoProfile", "-NoLogo", "-NonInteractive", "-Command")
$result = Invoke-MSICommand $pwsh ($options + 'Write-Output ''{"healthy": true}''') -Capture | ConvertFrom-Json
if (-not $result.healthy) { throw "service status output was lost" }
try {
    Invoke-MSICommand $pwsh ($options + "exit 17")
    throw "non-zero exit code was accepted"
}
catch {
    if ($_.Exception.Message -notmatch "exit code 17") { throw }
}
try {
    Invoke-MSICommand $pwsh ($options + "Start-Sleep -Seconds 30") -TimeoutSeconds 1
    throw "command did not time out"
}
catch [TimeoutException] {
    if ($_.Exception.Message -notmatch "exceeded 1 seconds") { throw }
}
