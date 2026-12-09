param(
    [Parameter(Mandatory = $true)]
    [string]$Executable,

    [Parameter(Mandatory = $true)]
    [string]$Version,

    [Parameter(Mandatory = $true)]
    [ValidateSet("amd64", "arm64")]
    [string]$Architecture,

    [Parameter(Mandatory = $true)]
    [string]$Output,

    [Parameter(Mandatory = $true)]
    [string]$Wix
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

if ($Version -notmatch '^[0-9]+\.[0-9]+\.[0-9]+$') {
    throw "MSI version must be stable semantic version"
}
$Executable = (Resolve-Path -LiteralPath $Executable).Path
$Wix = (Resolve-Path -LiteralPath $Wix).Path
$repositoryRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
$source = Join-Path $repositoryRoot "packaging\windows\cq.wxs"
$outputParent = Split-Path -Parent $Output
if (-not (Test-Path -LiteralPath $outputParent -PathType Container)) {
    New-Item -ItemType Directory -Path $outputParent -Force | Out-Null
}
$Output = [IO.Path]::GetFullPath($Output)

if ($Architecture -eq "amd64") {
    $wixArchitecture = "x64"
    $componentGuid = "{B40777D1-C8BB-45A5-99BF-135B47E89D28}"
}
else {
    $wixArchitecture = "arm64"
    $componentGuid = "{47757F03-FE29-43EC-BADB-567FB0D93125}"
}

$wixExtension = "WixToolset.Util.wixext/5.0.2"
& $Wix extension add $wixExtension
if ($LASTEXITCODE -ne 0) {
    throw "WiX utility extension installation failed with exit code $LASTEXITCODE"
}
# Deferred actions run before the installed CLI can be replaced. Embed a
# windowless helper built from the same checkout as the package.
$helper = Join-Path ([IO.Path]::GetTempPath()) ("cq-msi-service-" + [guid]::NewGuid().ToString("N") + ".exe")
$oldGOOS = $env:GOOS
$oldGOARCH = $env:GOARCH
$oldCGO = $env:CGO_ENABLED
Push-Location $repositoryRoot
try {
    $env:GOOS = "windows"
    $env:GOARCH = $Architecture
    $env:CGO_ENABLED = "0"
    & go build -ldflags "-H=windowsgui -s -w -X main.version=$Version" -o $helper ./cmd/cq
    if ($LASTEXITCODE -ne 0) {
        throw "Windows MSI service helper build failed"
    }
    & $Wix build $source -arch $wixArchitecture -ext $wixExtension `
        -d "CQVersion=$Version" `
        -d "CQExecutable=$Executable" `
        -d "CQMSIService=$helper" `
        -d "CQComponentGuid=$componentGuid" `
        -out $Output
    if ($LASTEXITCODE -ne 0) {
        throw "WiX build failed with exit code $LASTEXITCODE"
    }
}
finally {
    Pop-Location
    $env:GOOS = $oldGOOS
    $env:GOARCH = $oldGOARCH
    $env:CGO_ENABLED = $oldCGO
    Remove-Item -LiteralPath $helper -ErrorAction SilentlyContinue
}
& $Wix msi validate $Output
if ($LASTEXITCODE -ne 0) {
    throw "WiX validation failed with exit code $LASTEXITCODE"
}
if (-not (Test-Path -LiteralPath $Output -PathType Leaf)) {
    throw "WiX did not create MSI output"
}
