<#
.SYNOPSIS
    Start proxyhop at logon via a Startup-folder shortcut.

.DESCRIPTION
    This is the recommended way to run proxyhop on Windows. It puts a shortcut
    in the per-user Startup folder that launches proxyhop with pythonw.exe, so
    there is no console window and no elevation.

    Why not a scheduled task? A Startup shortcut runs in the ordinary
    interactive logon session, which means it inherits the same environment any
    other app of yours does — shell folder variables included. A scheduled task
    runs in a context of the scheduler's making, and when it declines to run
    there is nothing to look at unless the Task Scheduler operational log has
    been enabled, which needs an administrator. install-task.ps1 is still here
    for anyone who wants the scheduler's automatic restart, but start with this.

    Also sets HTTP_PROXY, HTTPS_PROXY and NO_PROXY for your user, so apps
    launched from Explorer point at proxyhop. Those values never need to change
    again: proxyhop decides where traffic goes, not the environment variables.

.PARAMETER Listen
    The address proxyhop listens on. Must match the config file.

.PARAMETER Config
    The config file to pass. Defaults to the standard per-user location.

.PARAMETER NoEnvironment
    Do not touch HTTP_PROXY / HTTPS_PROXY / NO_PROXY.

.PARAMETER NoStart
    Install the shortcut but do not start proxyhop now.

.PARAMETER Uninstall
    Remove the shortcut, stop proxyhop, and clear the variables.

.EXAMPLE
    .\install-startup.ps1

.EXAMPLE
    .\install-startup.ps1 -Uninstall
#>
[CmdletBinding()]
param(
    [string]$Listen = "127.0.0.1:3128",
    [string]$Config = (Join-Path $env:APPDATA "proxyhop\proxyhop.toml"),
    [switch]$NoEnvironment,
    [switch]$NoStart,
    [switch]$Uninstall
)

$ErrorActionPreference = "Stop"
$EnvVars = @("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY")
$ShortcutPath = Join-Path ([Environment]::GetFolderPath("Startup")) "proxyhop.lnk"

function Get-Interpreters {
    # python.exe to check things with, pythonw.exe to run with. The difference
    # matters: pythonw.exe is a GUI-subsystem binary, so PowerShell does not
    # wait for it and $LASTEXITCODE is whatever an earlier command left behind.
    $console = Get-Command python -ErrorAction SilentlyContinue
    if (-not $console) { $console = Get-Command python3 -ErrorAction SilentlyContinue }
    if (-not $console) { throw "python is not on PATH. Install Python 3.11+ first." }
    $windowless = Join-Path (Split-Path $console.Source) "pythonw.exe"
    if (-not (Test-Path $windowless)) {
        Write-Warning "pythonw.exe not found next to python.exe; a console window will appear."
        $windowless = $console.Source
    }
    return [pscustomobject]@{ Console = $console.Source; Windowless = $windowless }
}

function Stop-Proxyhop {
    $running = Get-CimInstance Win32_Process -Filter "Name = 'pythonw.exe' OR Name = 'python.exe'" |
        Where-Object { $_.CommandLine -and $_.CommandLine -match "-m\s+proxyhop\s+run" }
    foreach ($process in $running) {
        Write-Output "Stopping proxyhop (pid $($process.ProcessId))."
        try { Stop-Process -Id $process.ProcessId -Force -ErrorAction Stop } catch {}
    }
    if ($running) { Start-Sleep -Milliseconds 500 }
}

if ($Uninstall) {
    Stop-Proxyhop
    if (Test-Path $ShortcutPath) {
        Remove-Item $ShortcutPath
        Write-Output "Removed $ShortcutPath."
    }
    else {
        Write-Output "No shortcut at $ShortcutPath."
    }
    if (-not $NoEnvironment) {
        foreach ($name in $EnvVars) {
            if ($null -ne [Environment]::GetEnvironmentVariable($name, "User")) {
                [Environment]::SetEnvironmentVariable($name, $null, "User")
                Write-Output "Cleared user environment variable $name."
            }
        }
        Write-Output "Sign out and back in for apps to stop seeing the old values."
    }
    return
}

$python = Get-Interpreters
& $python.Console -c "import proxyhop" 2>$null
if ($LASTEXITCODE -ne 0) {
    throw "That interpreter cannot import proxyhop. Install it first: pip install git+https://github.com/MayugeStudio/proxyhop"
}
Write-Output "Using interpreter: $($python.Windowless)"

if (-not (Test-Path $Config)) {
    Write-Warning "No config file at $Config."
    Write-Warning "Run 'proxyhop init', edit it, then re-run this script. Until then everything goes direct."
}

$arguments = "-m proxyhop run --quiet --config `"$Config`""
$shell = New-Object -ComObject WScript.Shell
$shortcut = $shell.CreateShortcut($ShortcutPath)
$shortcut.TargetPath = $python.Windowless
$shortcut.Arguments = $arguments
$shortcut.WorkingDirectory = Split-Path $python.Windowless
$shortcut.Description = "Local proxy that picks the right upstream for the current network."
$shortcut.WindowStyle = 7
$shortcut.Save()
Write-Output "Installed $ShortcutPath."

if (-not $NoStart) {
    Stop-Proxyhop
    Start-Process -FilePath $python.Windowless -ArgumentList @(
        "-m", "proxyhop", "run", "--quiet", "--config", $Config
    ) | Out-Null

    # Confirm it came up. Started windowless and quiet, a failure to bind would
    # otherwise be completely silent.
    $answered = $false
    $deadline = (Get-Date).AddSeconds(10)
    while ((Get-Date) -lt $deadline) {
        try {
            $previous = $ErrorActionPreference
            $ErrorActionPreference = "Continue"
            $status = & $python.Console -m proxyhop status --listen $Listen 2>$null
            $code = $LASTEXITCODE
            $ErrorActionPreference = $previous
            if ($code -eq 0) {
                $answered = $true
                Write-Output ""
                Write-Output "proxyhop is answering on ${Listen}:"
                $status | Write-Output
                break
            }
        }
        catch {
            $ErrorActionPreference = $previous
        }
        Start-Sleep -Milliseconds 500
    }
    if (-not $answered) {
        Write-Warning "proxyhop did not answer on $Listen within 10s."
        Write-Warning "Run it in the foreground to see why:"
        Write-Warning "  proxyhop run --config `"$Config`""
    }
}

if (-not $NoEnvironment) {
    $url = "http://$Listen"
    [Environment]::SetEnvironmentVariable("HTTP_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("HTTPS_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("NO_PROXY", "localhost,127.0.0.1,::1,.local", "User")
    Write-Output ""
    Write-Output "Set HTTP_PROXY, HTTPS_PROXY and NO_PROXY for your user to $url."
    Write-Output "Sign out and back in so apps launched from Explorer inherit them."
    Write-Output "That is the only time you need to do this."
}
