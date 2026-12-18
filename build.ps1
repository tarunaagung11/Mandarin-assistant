$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
$dist = Join-Path $root "dist"
New-Item -ItemType Directory -Path $dist -Force | Out-Null

Write-Host "[1/2] Building Go engine (mandarin-engine.exe)..." -ForegroundColor Cyan
Push-Location (Join-Path $root "go-engine")
go build -ldflags="-s -w" -o (Join-Path $dist "mandarin-engine.exe") .
Pop-Location

Write-Host "[2/2] Building Rust desktop app (mandarin-assistant.exe)..." -ForegroundColor Cyan
Push-Location (Join-Path $root "rust-app")
cargo build --release
Copy-Item "target\release\mandarin-assistant.exe" (Join-Path $dist "mandarin-assistant.exe") -Force
Pop-Location

Write-Host "Build selesai! Jalankan dist\mandarin-assistant.exe atau Jalankan-MandarinAssistant.bat" -ForegroundColor Green
