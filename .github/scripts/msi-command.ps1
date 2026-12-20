# For short-lived checks on the isolated installer runner only. Long-running
# proxy processes and msiexec have their own lifecycle and cleanup rules.
function Invoke-MSICommand {
    param(
        [string]$Executable,
        [string[]]$Arguments,
        [switch]$Capture,
        [int]$TimeoutSeconds = 45
    )
    # Only log the operation. Later arguments may contain fixture credentials.
    $stage = "$(Split-Path -Leaf $Executable) $($Arguments[0])"
    if ($Arguments[0] -in @("proxy", "service")) { $stage += " $($Arguments[1])" }
    $start = [Diagnostics.ProcessStartInfo]::new($Executable)
    $start.UseShellExecute = $false
    $start.RedirectStandardOutput = $Capture.IsPresent
    $start.WorkingDirectory = $PWD.Path
    foreach ($arg in $Arguments) { $start.ArgumentList.Add($arg) }

    Write-Host "Starting $stage."
    $process = [Diagnostics.Process]::Start($start)
    try {
        if ($Capture) { $output = $process.StandardOutput.ReadToEndAsync() }
        if (-not $process.WaitForExit($TimeoutSeconds * 1000)) {
            $process.Kill($true)
            throw [TimeoutException]::new("$stage exceeded $TimeoutSeconds seconds (PID $($process.Id)).")
        }
        if ($process.ExitCode -ne 0) { throw "$stage failed with exit code $($process.ExitCode)." }
        if ($Capture) {
            if (-not $output.Wait(1000)) { throw [TimeoutException]::new("$stage output did not close.") }
            return $output.Result.TrimEnd()
        }
    }
    finally {
        $process.Dispose()
    }
}
