@echo off
setlocal
cd /d "%~dp0"

where go >nul 2>nul
if errorlevel 1 (
  echo Go is not installed or not on PATH. Get it from https://go.dev/dl/
  pause
  exit /b 1
)

echo Building woa-server-list.exe ...
go build -o woa-server-list.exe .
if errorlevel 1 (
  echo Build failed.
  pause
  exit /b 1
)
echo Build OK: %~dp0woa-server-list.exe
endlocal
