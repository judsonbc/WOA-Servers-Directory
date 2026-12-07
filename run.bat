@echo off
setlocal
cd /d "%~dp0"

rem ==================== CONFIG ====================
rem Port the list server listens on
set PORT=8888

rem Your Cloudflare Worker directory, and its public list route
set DIRECTORY_URL=https://world-of-ascension-server.judsonbc.workers.dev
set SERVERS_PATH=/directory

rem How often to poll the directory, and when a server with a last-seen time counts as offline
set REFRESH_EVERY=15s
set STALE_AFTER=2m

rem The admin password and directory token are entered on the website (/admin).
rem This file stores the password hash (and the token, only if you tick "remember").
set ADMIN_FILE=admin.json

rem Ask every listed game server for its live status (GET /api/status): live player count, version, reachable. true / false
set PROBE_STATUS=true
set PROBE_TIMEOUT=3s

rem Optional overrides, normally leave these unset:
rem set ADMIN_TOKEN=
rem set DIRECTORY_TOKEN=
rem ================================================

where go >nul 2>nul
if errorlevel 1 (
  if not exist woa-server-list.exe (
    echo Go is not installed or not on PATH. Get it from https://go.dev/dl/
    pause
    exit /b 1
  )
)

if not exist woa-server-list.exe (
  call build.bat
  if errorlevel 1 (
    pause
    exit /b 1
  )
)

echo.
echo Public: http://localhost:%PORT%/
echo Admin:  http://localhost:%PORT%/admin
echo Press Ctrl+C to stop.
echo.
start "" cmd /c "timeout /t 2 /nobreak >nul & start http://localhost:%PORT%/admin"
woa-server-list.exe
echo.
echo Server stopped.
pause
endlocal
