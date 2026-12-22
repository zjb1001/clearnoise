@echo off
setlocal
cd /d "%~dp0"

where go >nul 2>nul
if errorlevel 1 (
  echo [ERROR] Go not found in PATH. Install Go 1.25.9 or newer from https://go.dev/dl/
  pause
  exit /b 1
)

echo Building ClearVoiceService.exe ...
go build -trimpath -buildvcs=false -ldflags="-s -w" -o "..\ClearVoiceService.exe" .\cmd\clearvoice-service
if errorlevel 1 goto :error

echo.
echo Build OK: %~dp0..\ClearVoiceService.exe
exit /b 0

:error
echo.
echo Build FAILED.
pause
exit /b 1
