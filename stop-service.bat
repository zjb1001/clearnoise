@echo off
taskkill /IM ClearVoiceService.exe /F >nul 2>nul
if errorlevel 1 (
  echo ClearVoice service is not running.
) else (
  echo ClearVoice service stopped.
)
