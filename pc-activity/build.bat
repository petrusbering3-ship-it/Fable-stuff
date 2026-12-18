@echo off
rem Builds PCActivity.exe (logs everything that happens on this PC, with a dashboard) next to this file.
rem Needs Go (https://go.dev/dl).
cd /d "%~dp0"
where go >nul 2>nul
if errorlevel 1 (
  echo Go is not installed. Install it with:  winget install GoLang.Go
  echo Then close this window and run build.bat again.
  pause
  exit /b 1
)
set GOOS=windows
set GOARCH=amd64
go build -trimpath -ldflags "-s -w -H windowsgui" -o PCActivity.exe .
if errorlevel 1 (
  echo Build failed.
  pause
  exit /b 1
)
echo Built PCActivity.exe - starting it now.
start "" PCActivity.exe
