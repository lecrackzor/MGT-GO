@echo off
setlocal
cd /d "%~dp0"

copy /Y bin\market-terminal.exe market-terminal.exe >nul
if errorlevel 1 (
    echo copy failed. Close market-terminal.exe if it is running, then retry.
    exit /b 1
)

echo market-terminal.exe updated from bin\.
exit /b 0
