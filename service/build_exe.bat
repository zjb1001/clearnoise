@echo off
setlocal
cd /d "%~dp0"

echo [1/4] Installing runtime dependencies...
python -m pip install --upgrade -r requirements.txt
if errorlevel 1 goto :error

echo [2/4] Installing PyInstaller...
python -m pip install --upgrade pyinstaller
if errorlevel 1 goto :error

echo [3/4] Building ClearVoiceService.exe ...
python -m PyInstaller --noconfirm --clean --onefile ^
  --name ClearVoiceService ^
  --collect-submodules scipy.signal ^
  --hidden-import noisereduce ^
  --exclude-module matplotlib ^
  --exclude-module tkinter ^
  --exclude-module PyQt5 ^
  --exclude-module demucs ^
  --exclude-module torch ^
  --exclude-module torchaudio ^
  --exclude-module torchvision ^
  --exclude-module soundfile ^
  --exclude-module pydantic ^
  app.py
if errorlevel 1 goto :error

echo [4/4] Copying exe to product root...
copy /y "dist\ClearVoiceService.exe" "..\ClearVoiceService.exe" >nul
if errorlevel 1 goto :error

echo.
echo Build OK: %~dp0..\ClearVoiceService.exe
exit /b 0

:error
echo.
echo Build FAILED.
exit /b 1
