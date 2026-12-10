@echo off
cd /d "%~dp0"
where go >nul 2>nul || (echo Install Go first: winget install GoLang.Go & pause & exit /b 1)
set GOOS=windows
set GOARCH=amd64
go build -trimpath -ldflags "-s -w" -o CardSwap.exe .
if errorlevel 1 (echo Build failed. & pause & exit /b 1)
echo Built CardSwap.exe
