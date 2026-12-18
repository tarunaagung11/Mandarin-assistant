$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
$asrDir = Join-Path $root "dist\asr"
$modelDest = Join-Path $asrDir "model"
New-Item -ItemType Directory -Path $modelDest -Force | Out-Null

$tmpDir = Join-Path $env:TEMP "sherpa_dl"
New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null

$binTar = Join-Path $tmpDir "sherpa-bin.tar.bz2"
$modTar = Join-Path $tmpDir "sherpa-model.tar.bz2"

Write-Host "[1/3] Downloading sherpa-onnx Windows x64 runtime..." -ForegroundColor Cyan
curl.exe -L --silent --show-error -o $binTar "https://github.com/k2-fsa/sherpa-onnx/releases/download/v2.0.4/sherpa-onnx-v2.0.4-win-x64-shared-MD-MinSizeRel-no-tts.tar.bz2"

Write-Host "[2/3] Downloading Mandarin Zipformer-Small-CTC int8 model (~20 MB)..." -ForegroundColor Cyan
curl.exe -L --silent --show-error -o $modTar "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-streaming-zipformer-small-ctc-zh-int8-2025-04-01.tar.bz2"

Write-Host "[3/3] Extracting into dist\asr..." -ForegroundColor Cyan
tar -xjf $binTar -C $tmpDir
tar -xjf $modTar -C $tmpDir

$binSrc = Join-Path $tmpDir "sherpa-onnx-v2.0.4-win-x64-shared-MD-MinSizeRel-no-tts\bin"
$modSrc = Join-Path $tmpDir "sherpa-onnx-streaming-zipformer-small-ctc-zh-int8-2025-04-01"

Copy-Item (Join-Path $binSrc "sherpa-onnx.exe") $asrDir -Force
Copy-Item (Join-Path $binSrc "*.dll") $asrDir -Force
Copy-Item (Join-Path $modSrc "*.onnx") $modelDest -Force
Copy-Item (Join-Path $modSrc "tokens.txt") $modelDest -Force

Remove-Item $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
Write-Host "Selesai! Engine pengenalan suara Mandarin offline siap dipakai." -ForegroundColor Green
