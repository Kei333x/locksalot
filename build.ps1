# Builds Locksalot.exe after running vet and the tests. Stops at the first failure.
$ErrorActionPreference = "Stop"
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = "amd64"

# Native commands do not honor $ErrorActionPreference: check every exit code.
function Invoke-Step([string]$name, [scriptblock]$cmd) {
    & $cmd
    if ($LASTEXITCODE -ne 0) {
        throw "$name failed (exit code $LASTEXITCODE): build stopped"
    }
}

Push-Location "$PSScriptRoot\app"
try {
    Invoke-Step "go vet" { go vet ./... }
    Invoke-Step "go test" { go test ./... }
    Invoke-Step "go build" { go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w" -o "$PSScriptRoot\build\Locksalot.exe" . }
    $hash = (Get-FileHash "$PSScriptRoot\build\Locksalot.exe" -Algorithm SHA256).Hash
    Set-Content "$PSScriptRoot\build\Locksalot.exe.sha256" "$hash  Locksalot.exe"
    Write-Host "OK: build\Locksalot.exe  SHA-256 $hash"
} finally {
    Pop-Location
}
