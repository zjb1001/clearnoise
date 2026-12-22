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
  echo [1/6] Generating speech sample with Windows TTS...
  powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0tts.ps1"
  if errorlevel 1 goto :error
)

echo [1/6] Offline denoise pipeline test...
python make_test_audio.py
if errorlevel 1 goto :error
python run_pipeline_test.py
if errorlevel 1 goto :error

echo.
echo [2/6] Realtime DSP test (Node.js)...
where node >nul 2>nul
if errorlevel 1 (
  echo   [skip] Node.js not found in PATH
) else (
  node rt_denoise_test.mjs
  if errorlevel 1 goto :error
)

echo.
echo [3/6] Go service unit tests...
where go >nul 2>nul
if errorlevel 1 (
  echo   [skip] Go not found in PATH
) else (
  pushd ..\service-go
  go test ./...
  if errorlevel 1 (
    popd
    goto :error
  )
  popd
)

echo.
echo [4/6] Go service live test...
if not exist "..\ClearVoiceService.exe" (
  echo   [skip] ClearVoiceService.exe not found in repo root. Run build_exe.bat first.
) else (
  python go_service_test.py
  if errorlevel 1 goto :error
)

echo.
echo [5/6] Extension end-to-end test (headless Edge)...
echo Requirement: pip install -r ..\service\requirements-dev.txt
python e2e_extension.py
if errorlevel 1 goto :error

echo.
echo [6/6] Incognito mode test (headless Edge)...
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
