param(
    [Parameter(Mandatory = $true)][string]$CertificateBundle,
    [ValidateSet('amd64', 'arm64')][string]$Architecture = 'amd64'
)
$ErrorActionPreference = 'Stop'
$repoPath = Split-Path -Parent $PSScriptRoot
$bundlePath = (Resolve-Path -LiteralPath $CertificateBundle).Path
if (-not (Select-String -LiteralPath $bundlePath -SimpleMatch '-----BEGIN CERTIFICATE-----' -Quiet)) {
    throw 'Supply the trusted PEM CA bundle used by the target Linux hosts.'
}
$outputPath = Join-Path $repoPath "dist/egress-guard/$Architecture"
New-Item -ItemType Directory -Path $outputPath -Force | Out-Null
$previousOS, $previousArch, $previousCGO = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
Push-Location $repoPath
try {
    $env:GOOS = 'linux'; $env:GOARCH = $Architecture; $env:CGO_ENABLED = '0'
    go build -trimpath -ldflags '-s -w' -o (Join-Path $outputPath 'brimble') ./cmd/brimble
    if ($LASTEXITCODE -ne 0) { throw 'Guard binary build failed.' }
    Copy-Item -LiteralPath $bundlePath -Destination (Join-Path $outputPath 'ca-certificates.crt')
    Copy-Item -LiteralPath (Join-Path $repoPath 'deploy/egress-guard/Dockerfile') -Destination $outputPath
    Write-Output "Prepared guard build context: $outputPath"
    Write-Output 'Build and publish an OCI image in the approved registry, then configure CLUSTER_EGRESS_GUARD_IMAGE with its actual sha256 digest. This script does not publish anything.'
} finally {
    Pop-Location
    $env:GOOS = $previousOS; $env:GOARCH = $previousArch; $env:CGO_ENABLED = $previousCGO
}
