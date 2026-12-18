@echo off
cd /d "%~dp0"
if exist "dist\mandarin-assistant.exe" (
    start "" "dist\mandarin-assistant.exe"
) else (
    echo Binary belum dikompilasi. Menjalankan build.ps1...
    powershell -ExecutionPolicy Bypass -File "build.ps1"
    if exist "dist\mandarin-assistant.exe" (
        start "" "dist\mandarin-assistant.exe"
    ) else (
        echo Build gagal.
        pause
    )
)
