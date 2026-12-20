@echo off
setlocal
cd /d "%~dp0"

where python >nul 2>nul
if errorlevel 1 (
  echo [ERROR] Python 3 not found in PATH. Install Python 3.10+ first.
  pause
  exit /b 1
)

echo ============================================
echo  ClearVoice test suite
echo ============================================

if not exist "speech.wav" (
  echo [1/4] Generating speech sample with Windows TTS...
  powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0tts.ps1"
  if errorlevel 1 goto :error
)

echo [1/4] Offline denoise pipeline test...
python make_test_audio.py
if errorlevel 1 goto :error
python run_pipeline_test.py
if errorlevel 1 goto :error

echo.
echo [2/4] Realtime DSP test (Node.js)...
where node >nul 2>nul
if errorlevel 1 (
  echo   [skip] Node.js not found in PATH
) else (
  node rt_denoise_test.mjs
  if errorlevel 1 goto :error
)

echo.
echo [3/4] Extension end-to-end test (headless Edge)...
echo Requirement: pip install -r ..\service\requirements-dev.txt
python e2e_extension.py
if errorlevel 1 goto :error

echo.
echo [4/4] Incognito mode test (headless Edge)...
python incognito_test.py
if errorlevel 1 goto :error

echo.
echo ALL TESTS PASSED
pause
exit /b 0

:error
echo.
echo TEST FAILED
pause
exit /b 1
