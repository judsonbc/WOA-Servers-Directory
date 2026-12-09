@echo off
setlocal
cd /d "%~dp0"

rem ==================== CONFIG ====================
rem Port the list server listens on
set PORT=8888

rem The GitHub repository that holds the server list (owner/name) and the JSON file inside it
set GITHUB_REPO=YOUR_GITHUB_USER/woa-servers
set GITHUB_FILE=servers.json
rem set GITHUB_BRANCH=main

rem No background polling (keeps GitHub API use low). The GitHub file is read only when a visitor opens the page and the list is older than CACHE_TTL.
rem 0 = read once after start, then only when you press "Refresh now" in /admin. STALE_AFTER = when a server with a last-seen time counts as offline.
set CACHE_TTL=10m
set STALE_AFTER=2m

rem The admin password and GitHub token are entered on the website (/admin).
rem This file stores the password hash (and the token, only if you tick "remember").
set ADMIN_FILE=admin.json

rem Ask every listed game server for its live status (GET /api/status): live player count, version, reachable. true / false
set PROBE_STATUS=true
set PROBE_TIMEOUT=3s
rem Every page load re-asks the game servers for live players (never reads the directory), at most this often:
set PROBE_MIN_INTERVAL=5s

rem Optional overrides, normally leave these unset:
rem set ADMIN_TOKEN=
rem set GITHUB_TOKEN=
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
