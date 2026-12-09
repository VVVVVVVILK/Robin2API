@echo off
chcp 65001 >nul
setlocal EnableExtensions

cd /d "%~dp0"
title Robin2API (by VILK)

if not defined ROBIN_HOST set "ROBIN_HOST=127.0.0.1"
if not defined ROBIN_PORT set "ROBIN_PORT=8787"

if not exist "bin" mkdir "bin"
if not exist "data" mkdir "data"

echo [BUILD] Compiling latest Robin2API -^> bin\robin2api.exe ...
go build -o "bin\robin2api.exe" .\cmd\robin2api
if errorlevel 1 (
    echo [ERROR] Build failed! Please check Go installation and errors above.
    pause
    exit /b 1
)

echo [START] Launching bin\robin2api.exe (data dir: .\data) ...
"bin\robin2api.exe" serve --host "%ROBIN_HOST%" --port "%ROBIN_PORT%" --data-dir ".\data"
set "EXIT_CODE=%ERRORLEVEL%"

echo.
echo [Robin2API] Exited with code %EXIT_CODE%.
pause
exit /b %EXIT_CODE%
