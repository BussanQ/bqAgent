@echo off
setlocal

cd /d "%~dp0"

echo [1/3] Building bqagent.exe...
for /f %%i in ('powershell -NoProfile -Command "[DateTime]::UtcNow.AddHours(8).ToString('yyyyMMdd')"') do set "BUILD_DAY=%%i"
if not defined BUILD_DAY exit /b 1
set "BUILD_COMMIT=unknown"
for /f %%i in ('git rev-parse --short^=7 HEAD 2^>nul') do set "BUILD_COMMIT=%%i"
go build -trimpath -ldflags "-X bqagent/internal/version.build=v%BUILD_DAY%-%BUILD_COMMIT%" -o bqagent.exe .\cmd\agent
if errorlevel 1 (
    echo Build failed.
    exit /b 1
)

echo [2/3] Killing bqagent.exe if running...
taskkill /F /IM bqagent.exe
echo [3/3] Running bqagent.exe
.\bqagent.exe -d
if errorlevel 1 (
    echo Failed to run bqagent.exe.
    exit /b 1
)

echo Build and run completed successfully.
endlocal
 