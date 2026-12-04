<#
.SYNOPSIS
    Register proxyhop as a per-user scheduled task that starts at logon.

.DESCRIPTION
    Runs proxyhop with pythonw.exe so no console window appears, under the
    current user, with no elevation. Also offers to set HTTP_PROXY, HTTPS_PROXY
    and NO_PROXY for the user so that apps started from Explorer pick proxyhop
    up. Those values never need to change again: proxyhop decides where traffic
    goes, not the environment variables.

.PARAMETER Listen
    The address proxyhop listens on. Must match the config file.

.PARAMETER Config
    The config file to pass to the task. The path is baked into the task
    arguments rather than left to proxyhop to rediscover, because a scheduled
    task does not reliably inherit the shell folder variables (%APPDATA%) that
    the default lookup is built on.

.PARAMETER SetEnvironment
    Also write HTTP_PROXY / HTTPS_PROXY / NO_PROXY to the user environment.

.PARAMETER Uninstall
    Remove the task (and the environment variables, with -SetEnvironment).

.EXAMPLE
    .\install-task.ps1 -SetEnvironment

.EXAMPLE
    .\install-task.ps1 -Uninstall -SetEnvironment
#>
[CmdletBinding()]
param(
    [string]$Listen = "127.0.0.1:3128",
    [string]$Config = (Join-Path $env:APPDATA "proxyhop\proxyhop.toml"),
    [switch]$SetEnvironment,
    [switch]$Uninstall
)

$ErrorActionPreference = "Stop"
$TaskName = "proxyhop"
$EnvVars = @("HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY")

function Get-Interpreters {
    # Returns both interpreters of one installation: python.exe to check things
    # with, pythonw.exe to run the task with.
    #
    # The distinction matters. pythonw.exe is a GUI-subsystem binary, so
    # PowerShell does not wait for it and $LASTEXITCODE is left over from an
    # earlier command. Any check run through pythonw silently reports whatever
    # happened before it.
    $console = Get-Command python -ErrorAction SilentlyContinue
    if (-not $console) {
        $console = Get-Command python3 -ErrorAction SilentlyContinue
    }
    if (-not $console) {
        throw "python is not on PATH. Install Python 3.11+ first."
    }
    $windowless = Join-Path (Split-Path $console.Source) "pythonw.exe"
    if (-not (Test-Path $windowless)) {
        Write-Warning "pythonw.exe not found next to python.exe; the task will show a console window."
        $windowless = $console.Source
    }
    return [pscustomobject]@{ Console = $console.Source; Windowless = $windowless }
}

function Stop-ProxyhopProcess {
    # Unregistering a task does not stop what it started, and a leftover
    # instance keeps the listen port — so the replacement fails to bind and
    # exits, leaving the old configuration serving. Stop the task, then make
    # sure nothing is left holding the port.
    $existing = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if ($existing) {
        try { Stop-ScheduledTask -TaskName $TaskName } catch {}
    }
    $deadline = (Get-Date).AddSeconds(10)
    while ((Get-Date) -lt $deadline) {
        $running = Get-CimInstance Win32_Process -Filter "Name = 'pythonw.exe' OR Name = 'python.exe'" |
            Where-Object { $_.CommandLine -and $_.CommandLine -match "-m\s+proxyhop\s+run" }
        if (-not $running) { return }
        foreach ($process in $running) {
            Write-Output "Stopping running proxyhop (pid $($process.ProcessId))."
            try { Stop-Process -Id $process.ProcessId -Force -ErrorAction Stop } catch {}
        }
        Start-Sleep -Milliseconds 400
    }
    Write-Warning "A proxyhop process is still running; the new one may fail to bind."
}

function Remove-ProxyhopTask {
    Stop-ProxyhopProcess
    $existing = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if ($existing) {
        Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
        Write-Output "Removed scheduled task '$TaskName'."
    }
    else {
        Write-Output "No scheduled task named '$TaskName'."
    }
}

if ($Uninstall) {
    Remove-ProxyhopTask
    if ($SetEnvironment) {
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
Write-Output "Using interpreter: $($python.Windowless)"

& $python.Console -c "import proxyhop" 2>$null
if ($LASTEXITCODE -ne 0) {
    throw "That interpreter cannot import proxyhop. Install it first: pip install git+https://github.com/MayugeStudio/proxyhop"
}

Remove-ProxyhopTask

if (-not (Test-Path $Config)) {
    Write-Warning "No config file at $Config. Run 'proxyhop init' and edit it, then re-run this script."
    Write-Warning "Until then proxyhop will send everything direct."
}
$arguments = "-m proxyhop run --quiet --config `"$Config`""
$action = New-ScheduledTaskAction -Execute $python.Windowless -Argument $arguments
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$principal = New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType Interactive -RunLevel Limited
$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -StartWhenAvailable `
    -RestartCount 3 `
    -RestartInterval (New-TimeSpan -Minutes 1) `
    -ExecutionTimeLimit (New-TimeSpan -Seconds 0)

Register-ScheduledTask `
    -TaskName $TaskName `
    -Action $action `
    -Trigger $trigger `
    -Principal $principal `
    -Settings $settings `
    -Description "Local proxy that picks the right upstream for the current network." | Out-Null

Write-Output "Registered scheduled task '$TaskName' (starts at logon)."

Start-ScheduledTask -TaskName $TaskName
Write-Output "Started it now as well."

# Confirm it actually came up. Started by pythonw with --quiet, a failure to
# bind would otherwise be completely silent.
$answered = $false
$deadline = (Get-Date).AddSeconds(10)
while ((Get-Date) -lt $deadline) {
    $status = & $python.Console -m proxyhop status --listen $Listen 2>$null
    if ($LASTEXITCODE -eq 0) {
        $answered = $true
        Write-Output ""
        Write-Output "It is answering on $Listen :"
        $status | Write-Output
        break
    }
    Start-Sleep -Milliseconds 500
}
if (-not $answered) {
    Write-Warning "proxyhop did not answer on $Listen within 10s."
    Write-Warning "Run it in the foreground to see why:  proxyhop run --config `"$Config`""
}

if ($SetEnvironment) {
    $url = "http://$Listen"
    [Environment]::SetEnvironmentVariable("HTTP_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("HTTPS_PROXY", $url, "User")
    [Environment]::SetEnvironmentVariable("NO_PROXY", "localhost,127.0.0.1,::1,.local", "User")
    Write-Output "Set HTTP_PROXY, HTTPS_PROXY and NO_PROXY for your user to $url."
    Write-Output "Sign out and back in so Explorer-launched apps inherit them."
}

Write-Output ""
Write-Output "Check it with:  proxyhop status"