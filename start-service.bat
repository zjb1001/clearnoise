@echo off
setlocal
cd /d "%~dp0"
if not exist "ClearVoiceService.exe" (
  echo [ERROR] ClearVoiceService.exe not found.
  echo Build it with: service-go\build_exe.bat
  pause
  exit /b 1
)
echo Starting ClearVoice local denoise service...
echo Keep this window open while using the Chrome extension.
echo Press Ctrl+C or close this window to stop the service.
echo.
"ClearVoiceService.exe"
pause
