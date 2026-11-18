#Requires -Version 5.1
[CmdletBinding()]
param(
    [ValidateRange(0, 65535)]
    [int]$Port = 0,
    [string]$ListenHost = ''
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
$OutputEncoding = [Console]::OutputEncoding
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

if (-not ('ChatGPT2API.ProcessJob' -as [type])) {
    Add-Type -TypeDefinition @"
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Threading;

namespace ChatGPT2API
{
    [StructLayout(LayoutKind.Sequential)]
    internal struct JOBOBJECT_BASIC_LIMIT_INFORMATION
    {
        public long PerProcessUserTimeLimit;
        public long PerJobUserTimeLimit;
        public uint LimitFlags;
        public UIntPtr MinimumWorkingSetSize;
        public UIntPtr MaximumWorkingSetSize;
        public uint ActiveProcessLimit;
        public UIntPtr Affinity;
        public uint PriorityClass;
        public uint SchedulingClass;
    }

    [StructLayout(LayoutKind.Sequential)]
    internal struct IO_COUNTERS
    {
        public ulong ReadOperationCount;
        public ulong WriteOperationCount;
        public ulong OtherOperationCount;
        public ulong ReadTransferCount;
        public ulong WriteTransferCount;
        public ulong OtherTransferCount;
    }

    [StructLayout(LayoutKind.Sequential)]
    internal struct JOBOBJECT_EXTENDED_LIMIT_INFORMATION
    {
        public JOBOBJECT_BASIC_LIMIT_INFORMATION BasicLimitInformation;
        public IO_COUNTERS IoInfo;
        public UIntPtr ProcessMemoryLimit;
        public UIntPtr JobMemoryLimit;
        public UIntPtr PeakProcessMemoryUsed;
        public UIntPtr PeakJobMemoryUsed;
    }

    public static class ProcessJob
    {
        private const int JobObjectExtendedLimitInformation = 9;
        private const uint JobObjectLimitKillOnJobClose = 0x00002000;

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern IntPtr CreateJobObject(IntPtr lpJobAttributes, string lpName);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool SetInformationJobObject(
            IntPtr hJob,
            int jobObjectInformationClass,
            IntPtr lpJobObjectInformation,
            uint cbJobObjectInformationLength);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool AssignProcessToJobObject(IntPtr hJob, IntPtr hProcess);

        [DllImport("kernel32.dll")]
        private static extern IntPtr GetCurrentProcess();

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool CloseHandle(IntPtr hObject);

        public static IntPtr CreateKillOnCloseJob()
        {
            IntPtr job = CreateJobObject(IntPtr.Zero, null);
            if (job == IntPtr.Zero)
            {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }

            var info = new JOBOBJECT_EXTENDED_LIMIT_INFORMATION();
            info.BasicLimitInformation.LimitFlags = JobObjectLimitKillOnJobClose;
            int length = Marshal.SizeOf(typeof(JOBOBJECT_EXTENDED_LIMIT_INFORMATION));
            IntPtr pointer = Marshal.AllocHGlobal(length);
            try
            {
                Marshal.StructureToPtr(info, pointer, false);
                if (!SetInformationJobObject(job, JobObjectExtendedLimitInformation, pointer, (uint)length))
                {
                    throw new Win32Exception(Marshal.GetLastWin32Error());
                }
                return job;
            }
            catch
            {
                CloseHandle(job);
                throw;
            }
            finally
            {
                Marshal.FreeHGlobal(pointer);
            }
        }

        public static void AssignProcess(IntPtr job, IntPtr processHandle)
        {
            if (!AssignProcessToJobObject(job, processHandle))
            {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }
        }

        public static void AssignCurrentProcessToJob(IntPtr job)
        {
            AssignProcess(job, GetCurrentProcess());
        }

        public static void CloseJob(IntPtr job)
        {
            if (job != IntPtr.Zero)
            {
                CloseHandle(job);
            }
        }
    }

    public sealed class ProcessJobGuard : IDisposable
    {
        private const uint SYNCHRONIZE = 0x00100000;
        private const uint INFINITE = 0xFFFFFFFF;
        private const uint WAIT_OBJECT_0 = 0;
        private const uint CTRL_CLOSE_EVENT = 2;
        private const uint CTRL_LOGOFF_EVENT = 5;
        private const uint CTRL_SHUTDOWN_EVENT = 6;

        private delegate bool ConsoleCtrlHandler(uint ctrlType);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern IntPtr OpenProcess(uint desiredAccess, bool inheritHandle, uint processId);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool TerminateJobObject(IntPtr hJob, uint uExitCode);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern uint WaitForMultipleObjects(uint count, IntPtr[] handles, bool waitAll, uint milliseconds);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern IntPtr CreateEvent(IntPtr eventAttributes, bool manualReset, bool initialState, string name);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool SetEvent(IntPtr hEvent);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool CloseHandle(IntPtr hObject);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern bool SetConsoleCtrlHandler(ConsoleCtrlHandler handler, bool add);

        private static readonly object SyncRoot = new object();
        private static readonly ConsoleCtrlHandler ConsoleHandler = HandleConsoleControl;
        private static ProcessJobGuard Current;

        private readonly IntPtr job;
        private IntPtr parentHandle;
        private IntPtr stopEvent;
        private Thread watcher;
        private bool disposed;

        public ProcessJobGuard(IntPtr jobHandle, int parentProcessId)
        {
            if (jobHandle == IntPtr.Zero)
            {
                throw new ArgumentException("Job 句柄无效。", "jobHandle");
            }
            if (parentProcessId <= 0)
            {
                throw new ArgumentOutOfRangeException("parentProcessId", "父进程 ID 无效。");
            }

            job = jobHandle;
            parentHandle = OpenProcess(SYNCHRONIZE, false, (uint)parentProcessId);
            if (parentHandle == IntPtr.Zero)
            {
                throw new Win32Exception(Marshal.GetLastWin32Error(), "无法监视启动器父进程。");
            }

            stopEvent = CreateEvent(IntPtr.Zero, true, false, null);
            if (stopEvent == IntPtr.Zero)
            {
                CloseHandle(parentHandle);
                parentHandle = IntPtr.Zero;
                throw new Win32Exception(Marshal.GetLastWin32Error(), "无法创建生命周期停止事件。");
            }

            lock (SyncRoot)
            {
                if (Current != null)
                {
                    CloseHandle(stopEvent);
                    stopEvent = IntPtr.Zero;
                    CloseHandle(parentHandle);
                    parentHandle = IntPtr.Zero;
                    throw new InvalidOperationException("已存在服务生命周期守卫。");
                }
                Current = this;
            }

            if (!SetConsoleCtrlHandler(ConsoleHandler, true))
            {
                lock (SyncRoot)
                {
                    if (ReferenceEquals(Current, this))
                    {
                        Current = null;
                    }
                }
                CloseHandle(stopEvent);
                stopEvent = IntPtr.Zero;
                CloseHandle(parentHandle);
                parentHandle = IntPtr.Zero;
                throw new Win32Exception(Marshal.GetLastWin32Error(), "无法注册控制台关闭处理程序。");
            }

            watcher = new Thread(WatchParent);
            watcher.IsBackground = true;
            watcher.Name = "ChatGPT2API 进程守卫";
            watcher.Start();
        }

        private void WatchParent()
        {
            IntPtr[] handles = new IntPtr[] { parentHandle, stopEvent };
            uint result = WaitForMultipleObjects((uint)handles.Length, handles, false, INFINITE);
            if (result == WAIT_OBJECT_0)
            {
                TerminateJobObject(job, 1);
            }
        }

        private static bool HandleConsoleControl(uint ctrlType)
        {
            if (ctrlType != CTRL_CLOSE_EVENT && ctrlType != CTRL_LOGOFF_EVENT && ctrlType != CTRL_SHUTDOWN_EVENT)
            {
                return false;
            }

            ProcessJobGuard guard;
            lock (SyncRoot)
            {
                guard = Current;
            }
            if (guard != null)
            {
                TerminateJobObject(guard.job, 1);
            }
            return true;
        }

        public void Dispose()
        {
            if (disposed)
            {
                return;
            }
            disposed = true;

            lock (SyncRoot)
            {
                if (ReferenceEquals(Current, this))
                {
                    Current = null;
                }
            }

            if (stopEvent != IntPtr.Zero)
            {
                SetEvent(stopEvent);
            }
            if (watcher != null && watcher.IsAlive && Thread.CurrentThread.ManagedThreadId != watcher.ManagedThreadId)
            {
                watcher.Join(5000);
            }

            SetConsoleCtrlHandler(ConsoleHandler, false);
            if (stopEvent != IntPtr.Zero)
            {
                CloseHandle(stopEvent);
                stopEvent = IntPtr.Zero;
            }
            if (parentHandle != IntPtr.Zero)
            {
                CloseHandle(parentHandle);
                parentHandle = IntPtr.Zero;
            }
        }
    }
}
"@
}

$ProjectRoot = Split-Path -Parent $PSScriptRoot
$EnvFile = Join-Path $ProjectRoot '.env'
$RuntimeRoot = Join-Path $ProjectRoot 'runtime'
$WebVueDir = Join-Path $ProjectRoot 'web-vue'
$WebDistDir = Join-Path $ProjectRoot 'web_dist'
$UpscaleDir = Join-Path $ProjectRoot 'scripts\image_upscale'

function Write-Step {
    param([string]$Message)
    Write-Host "[准备] $Message" -ForegroundColor Cyan
}

function Write-Ok {
    param([string]$Message)
    Write-Host "[完成] $Message" -ForegroundColor Green
}

function Fail {
    param([string]$Message)
    throw $Message
}

function Start-ProcessInKillOnCloseJob {
    param(
        [Parameter(Mandatory = $true)]
        [string]$FilePath,
        [Parameter(Mandatory = $true)]
        [string[]]$ArgumentList,
        [ValidateRange(0, 65535)]
        [int]$Port = 0,
        [ValidateRange(1, 120)]
        [int]$StartupTimeoutSecs = 30,
        [string]$ProbeHost = '127.0.0.1',
        [scriptblock]$OnReady = $null
    )

    # 启动器与服务必须处于同一个 Job；关闭窗口或启动器退出时强制清理整棵进程树。
    $jobHandle = [IntPtr]::Zero
    $guard = $null
    $process = $null
    $currentProcessAssigned = $false
    try {
        $jobHandle = [ChatGPT2API.ProcessJob]::CreateKillOnCloseJob()
        $parentProcess = Get-CimInstance Win32_Process -Filter "ProcessId = $PID" -ErrorAction Stop
        if ($null -eq $parentProcess -or [int]$parentProcess.ParentProcessId -le 0) {
            Fail '无法获取启动器父进程，不能建立窗口关闭清理守卫。'
        }
        $guard = New-Object ChatGPT2API.ProcessJobGuard($jobHandle, [int]$parentProcess.ParentProcessId)

        try {
            [ChatGPT2API.ProcessJob]::AssignCurrentProcessToJob($jobHandle)
            $currentProcessAssigned = $true
        }
        catch {
            # 受宿主 Job 限制时退化为直接加入服务进程；父进程守卫仍负责窗口关闭清理。
        }

        $process = Start-Process -FilePath $FilePath -ArgumentList $ArgumentList -NoNewWindow -PassThru
        if (-not $currentProcessAssigned) {
            try {
                [ChatGPT2API.ProcessJob]::AssignProcess($jobHandle, $process.Handle)
            }
            catch {
                if (-not $process.HasExited) {
                    Stop-Process -Id $process.Id -Force -ErrorAction SilentlyContinue
                }
                throw
            }
        }

        if ($Port -gt 0) {
            $deadline = [DateTime]::UtcNow.AddSeconds($StartupTimeoutSecs)
            $isListening = $false
            $probeAddress = ([string]$ProbeHost).Trim()
            if ([string]::IsNullOrWhiteSpace($probeAddress) -or $probeAddress -eq '0.0.0.0') {
                $probeAddress = '127.0.0.1'
            }
            elseif ($probeAddress -eq '::' -or $probeAddress -eq '[::]') {
                $probeAddress = '::1'
            }
            elseif ($probeAddress -eq 'localhost') {
                $probeAddress = '127.0.0.1'
            }

            while (-not $process.HasExited -and [DateTime]::UtcNow -lt $deadline) {
                if (Test-TcpPortOpen -HostName $probeAddress -PortNumber $Port) {
                    Start-Sleep -Milliseconds 150
                    if (-not $process.HasExited -and (Test-TcpPortOpen -HostName $probeAddress -PortNumber $Port)) {
                        $isListening = $true
                        break
                    }
                }
                Start-Sleep -Milliseconds 200
            }

            if (-not $isListening -and -not $process.HasExited) {
                if (-not $process.HasExited) {
                    Stop-Process -Id $process.Id -Force -ErrorAction SilentlyContinue
                }
                throw "服务未在 $StartupTimeoutSecs 秒内监听端口 $Port。"
            }
            if ($isListening -and $null -ne $OnReady) {
                & $OnReady $Port
            }
        }
        elseif ($null -ne $OnReady) {
            & $OnReady $Port
        }

        $process.WaitForExit()
        $process.Refresh()
        $exitCode = $process.ExitCode
        if ($null -eq $exitCode) {
            $exitCode = 1
        }
        return [int]$exitCode
    }
    finally {
        if ($null -ne $guard) {
            $guard.Dispose()
        }
        if ($null -ne $process) {
            $process.Dispose()
        }
        if (-not $currentProcessAssigned) {
            [ChatGPT2API.ProcessJob]::CloseJob($jobHandle)
        }
    }
}


function Get-EnvValue {
    param([string]$Name)
    $value = [Environment]::GetEnvironmentVariable($Name, [EnvironmentVariableTarget]::Process)
    if ($null -eq $value) {
        return ''
    }
    return [string]$value
}

function Test-ValidAuthKey {
    param([string]$Value)
    $normalized = ([string]$Value).Trim()
    if ([string]::IsNullOrWhiteSpace($normalized)) {
        return $false
    }
    $invalidValues = @(
        'your_secret_key_here',
        'your_real_auth_key',
        'change_me',
        'changeme'
    )
    return -not ($invalidValues -contains $normalized.ToLowerInvariant())
}

function New-AuthKey {
    $bytes = New-Object byte[] 32
    $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
    try {
        $rng.GetBytes($bytes)
    }
    finally {
        $rng.Dispose()
    }
    return [Convert]::ToBase64String($bytes).TrimEnd('=').Replace('+', '-').Replace('/', '_')
}

function Load-DotEnv {
    if (-not (Test-Path -LiteralPath $EnvFile -PathType Leaf)) {
        return
    }

    $lineNumber = 0
    foreach ($rawLine in @(Get-Content -LiteralPath $EnvFile -Encoding UTF8)) {
        $lineNumber++
        $line = ([string]$rawLine).TrimStart([char]0xFEFF)
        $trimmed = $line.Trim()
        if ($trimmed.Length -eq 0 -or $trimmed.StartsWith('#')) {
            continue
        }
        if ($trimmed.StartsWith('export ')) {
            $trimmed = $trimmed.Substring(7).Trim()
        }

        $separator = $trimmed.IndexOf('=')
        if ($separator -lt 1) {
            Fail ".env 第 $lineNumber 行格式无效，应为 KEY=VALUE。"
        }

        $name = $trimmed.Substring(0, $separator).Trim()
        $value = $trimmed.Substring($separator + 1).Trim()
        if ($name -notmatch '^[A-Za-z_][A-Za-z0-9_]*$') {
            Fail ".env 第 $lineNumber 行变量名无效：$name"
        }
        if ($value.Length -ge 2) {
            $first = $value[0]
            $last = $value[$value.Length - 1]
            if (($first -eq '"' -and $last -eq '"') -or ($first -eq "'" -and $last -eq "'")) {
                $value = $value.Substring(1, $value.Length - 2)
            }
        }

        $current = Get-EnvValue $name
        if ([string]::IsNullOrWhiteSpace($current)) {
            [Environment]::SetEnvironmentVariable($name, $value, [EnvironmentVariableTarget]::Process)
        }
    }
}

function Initialize-EnvFile {
    if (Test-Path -LiteralPath $EnvFile -PathType Leaf) {
        return
    }
    $lines = @(
        '# 由 start.bat 自动生成，请勿提交此文件',
        '# 首次启动会自动补充端口、线程容量和认证密钥'
    )
    [IO.File]::WriteAllLines(
        $EnvFile,
        $lines,
        (New-Object System.Text.UTF8Encoding($false))
    )
}

function Write-EnvFileValue {
    param(
        [string]$Name,
        [string]$Value
    )
    if ($Value -match '[\r\n]') {
        Fail "环境变量 $Name 的值不能包含换行。"
    }

    if (Test-Path -LiteralPath $EnvFile -PathType Leaf) {
        $lines = @(Get-Content -LiteralPath $EnvFile -Encoding UTF8)
    }
    else {
        $lines = @()
    }

    $pattern = '^\s*(?:export\s+)?' + [regex]::Escape($Name) + '\s*='
    $updated = New-Object 'System.Collections.Generic.List[string]'
    $found = $false
    foreach ($line in $lines) {
        if (([string]$line) -match $pattern) {
            if (-not $found) {
                $updated.Add("$Name=$Value")
                $found = $true
            }
            continue
        }
        $updated.Add([string]$line)
    }
    if (-not $found) {
        $updated.Add("$Name=$Value")
    }

    [IO.File]::WriteAllLines(
        $EnvFile,
        $updated,
        (New-Object System.Text.UTF8Encoding($false))
    )
}

function Get-ConfigAuthKey {
    $configPath = Join-Path $ProjectRoot 'config.json'
    if (-not (Test-Path -LiteralPath $configPath -PathType Leaf)) {
        return ''
    }

    try {
        $raw = Get-Content -LiteralPath $configPath -Raw -Encoding UTF8
        if ([string]::IsNullOrWhiteSpace($raw)) {
            return ''
        }
        $parsed = $raw | ConvertFrom-Json
        if ($null -eq $parsed) {
            return ''
        }
        $property = $parsed.PSObject.Properties | Where-Object { $_.Name -eq 'auth-key' } | Select-Object -First 1
        if ($null -eq $property) {
            return ''
        }
        return [string]$property.Value
    }
    catch {
        Fail "config.json 无法解析：$($_.Exception.Message)"
    }
}

function Resolve-AuthKey {
    $envValue = Get-EnvValue 'CHATGPT2API_AUTH_KEY'
    if (Test-ValidAuthKey $envValue) {
        return [pscustomobject]@{
            Value = $envValue.Trim()
            Source = 'environment'
        }
    }

    $configValue = Get-ConfigAuthKey
    if (Test-ValidAuthKey $configValue) {
        return [pscustomobject]@{
            Value = $configValue.Trim()
            Source = 'config'
        }
    }

    return [pscustomobject]@{
        Value = New-AuthKey
        Source = 'generated'
    }
}

function Add-UserToolPaths {
    $candidates = @(
        (Join-Path $HOME '.local\bin'),
        (Join-Path $HOME '.cargo\bin')
    )
    $pathItems = @($env:Path -split ';' | Where-Object { $_.Length -gt 0 })
    foreach ($candidate in $candidates) {
        if (Test-Path -LiteralPath $candidate -PathType Container) {
            if (-not ($pathItems -contains $candidate)) {
                $env:Path = "$candidate;$env:Path"
                $pathItems = @($env:Path -split ';' | Where-Object { $_.Length -gt 0 })
            }
        }
    }
}

function Ensure-Uv {
    Add-UserToolPaths
    $command = Get-Command uv.exe -ErrorAction SilentlyContinue
    if ($null -ne $command) {
        return $command.Source
    }

    Write-Step '未找到 uv，正在安装用户级 uv...'
    $installerPath = Join-Path $env:TEMP "chatgpt2api-uv-install-$PID.ps1"
    try {
        Invoke-WebRequest -UseBasicParsing -Uri 'https://astral.sh/uv/install.ps1' -OutFile $installerPath
        & powershell.exe -NoProfile -ExecutionPolicy Bypass -File $installerPath | Out-Host
        $installerExitCode = $LASTEXITCODE
        if ($installerExitCode -ne 0) {
            Fail "uv 安装失败，退出码：$installerExitCode"
        }
    }
    finally {
        if (Test-Path -LiteralPath $installerPath) {
            Remove-Item -LiteralPath $installerPath -Force
        }
    }

    Add-UserToolPaths
    $command = Get-Command uv.exe -ErrorAction SilentlyContinue
    if ($null -eq $command) {
        Fail 'uv 安装完成后仍未找到 uv.exe，请重新打开终端后重试。'
    }
    return $command.Source
}

function Invoke-CheckedCommand {
    param(
        [string]$FilePath,
        [string[]]$Arguments,
        [string]$Description
    )
    & $FilePath @Arguments | Out-Host
    $commandExitCode = $LASTEXITCODE
    if ($commandExitCode -ne 0) {
        Fail "$Description 失败，退出码：$commandExitCode"
    }
}

function Ensure-PythonEnvironment {
    $uv = Ensure-Uv
    Write-Step '检查 Python 3.13...'
    Invoke-CheckedCommand -FilePath $uv -Arguments @('python', 'install', '3.13') -Description 'Python 3.13 安装'

    Write-Step '同步 Python 依赖...'
    Invoke-CheckedCommand -FilePath $uv -Arguments @('sync', '--frozen', '--no-dev', '--python', '3.13') -Description 'Python 依赖安装'

    $python = Join-Path $ProjectRoot '.venv\Scripts\python.exe'
    if (-not (Test-Path -LiteralPath $python -PathType Leaf)) {
        Fail "Python 虚拟环境创建失败，未找到：$python"
    }
    return $python
}

function Get-NodeArchSuffix {
    $architecture = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
    if ($architecture -eq 'x64') {
        return 'win-x64'
    }
    if ($architecture -eq 'arm64') {
        return 'win-arm64'
    }
    Fail "不支持的 Windows 架构：$architecture"
}

function Get-NodeVersionInfo {
    param([string]$NodePath)

    for ($attempt = 0; $attempt -lt 3; $attempt++) {
        $stdoutPath = [IO.Path]::GetTempFileName()
        $stderrPath = [IO.Path]::GetTempFileName()
        try {
            $process = Start-Process `
                -FilePath $NodePath `
                -ArgumentList @('--version') `
                -NoNewWindow `
                -Wait `
                -PassThru `
                -RedirectStandardOutput $stdoutPath `
                -RedirectStandardError $stderrPath `
                -ErrorAction Stop
            if ($process.ExitCode -eq 0) {
                $versionText = [IO.File]::ReadAllText($stdoutPath).Trim()
                $match = [regex]::Match($versionText, '(?m)^\s*v?(\d+)\.(\d+)(?:\.(\d+))?')
                if ($match.Success) {
                    $major = [int]$match.Groups[1].Value
                    $minor = [int]$match.Groups[2].Value
                    return [pscustomobject]@{
                        Major = $major
                        Minor = $minor
                        Text = "$major.$minor.$($match.Groups[3].Value)"
                    }
                }
            }
        }
        catch {
            # 下载后杀毒扫描或磁盘刷新可能造成瞬时失败，短暂等待后重试。
        }
        finally {
            if (Test-Path -LiteralPath $stdoutPath) {
                Remove-Item -LiteralPath $stdoutPath -Force -ErrorAction SilentlyContinue
            }
            if (Test-Path -LiteralPath $stderrPath) {
                Remove-Item -LiteralPath $stderrPath -Force -ErrorAction SilentlyContinue
            }
        }
        Start-Sleep -Milliseconds 250
    }
    return $null
}


function Find-SystemNodeRuntime {
    $candidates = New-Object 'System.Collections.Generic.List[string]'
    foreach ($command in @(Get-Command node.exe -All -ErrorAction SilentlyContinue)) {
        $source = [string]$command.Source
        if (-not [string]::IsNullOrWhiteSpace($source) -and -not $candidates.Contains($source)) {
            $candidates.Add($source)
        }
    }
    foreach ($pathItem in @($env:Path -split ';')) {
        $directory = ([string]$pathItem).Trim().Trim('"')
        if ([string]::IsNullOrWhiteSpace($directory)) {
            continue
        }
        $candidate = Join-Path $directory 'node.exe'
        if ((Test-Path -LiteralPath $candidate -PathType Leaf) -and -not $candidates.Contains($candidate)) {
            $candidates.Add($candidate)
        }
    }

    foreach ($candidate in $candidates) {
        $npm = Join-Path (Split-Path -Parent $candidate) 'npm.cmd'
        if (-not (Test-Path -LiteralPath $npm -PathType Leaf)) {
            continue
        }
        $versionInfo = Get-NodeVersionInfo -NodePath $candidate
        if (Test-NodeVersionSupported -VersionInfo $versionInfo) {
            return [pscustomobject]@{
                Node = $candidate
                Npm = $npm
                Version = $versionInfo.Text
            }
        }
    }
    return $null
}

function Test-NodeVersionSupported {
    param($VersionInfo)
    if ($null -eq $VersionInfo) {
        return $false
    }
    $major = [int]$VersionInfo.Major
    $minor = [int]$VersionInfo.Minor
    if ($major -eq 20 -and $minor -ge 19) {
        return $true
    }
    if ($major -ge 22 -and ($major -gt 22 -or $minor -ge 12)) {
        return $true
    }
    return $false
}

function Find-PortableNode {
    $nodeRoot = Join-Path $RuntimeRoot 'node'
    if (-not (Test-Path -LiteralPath $nodeRoot -PathType Container)) {
        return $null
    }
    $archSuffix = Get-NodeArchSuffix
    $folders = @(Get-ChildItem -LiteralPath $nodeRoot -Directory -Filter "node-v22.*-$archSuffix" -ErrorAction SilentlyContinue | Sort-Object Name -Descending)
    foreach ($folder in $folders) {
        $node = Join-Path $folder.FullName 'node.exe'
        $npm = Join-Path $folder.FullName 'npm.cmd'
        if ((Test-Path -LiteralPath $node -PathType Leaf) -and (Test-Path -LiteralPath $npm -PathType Leaf)) {
            return [pscustomobject]@{
                Node = $node
                Npm = $npm
            }
        }
    }
    return $null
}

function Assert-PathWithin {
    param(
        [string]$Path,
        [string]$Parent
    )
    $fullPath = [IO.Path]::GetFullPath($Path).TrimEnd('\')
    $fullParent = [IO.Path]::GetFullPath($Parent).TrimEnd('\') + '\'
    if (-not $fullPath.StartsWith($fullParent, [StringComparison]::OrdinalIgnoreCase)) {
        Fail "拒绝操作项目范围外的路径：$fullPath"
    }
}

function Install-PortableNode {
    $archSuffix = Get-NodeArchSuffix
    Write-Step "未找到可用 Node.js，正在下载 Node.js 22 LTS（$archSuffix）..."

    $nodeRoot = Join-Path $RuntimeRoot 'node'
    New-Item -ItemType Directory -Path $nodeRoot -Force | Out-Null

    $shasumsResponse = Invoke-WebRequest -UseBasicParsing -Uri 'https://nodejs.org/dist/latest-v22.x/SHASUMS256.txt'
    if ($shasumsResponse.Content -is [byte[]]) {
        $shasums = [Text.Encoding]::UTF8.GetString($shasumsResponse.Content)
    }
    else {
        $shasums = [string]$shasumsResponse.Content
    }

    $zipLine = @(($shasums -split "`n") | Where-Object { $_ -match "-$archSuffix\.zip$" } | Select-Object -First 1)
    if ($zipLine.Count -eq 0) {
        Fail "Node.js 下载清单中未找到 $archSuffix 安装包。"
    }
    $parts = ([string]$zipLine[0]).Trim() -split '\s+', 2
    if ($parts.Count -ne 2) {
        Fail 'Node.js 下载清单格式无效。'
    }
    $expectedHash = $parts[0].ToUpperInvariant()
    $zipName = $parts[1]
    $baseName = [IO.Path]::GetFileNameWithoutExtension($zipName)
    $targetDir = Join-Path $nodeRoot $baseName

    if (Test-Path -LiteralPath (Join-Path $targetDir 'node.exe') -PathType Leaf) {
        return $targetDir
    }
    if (Test-Path -LiteralPath $targetDir) {
        Assert-PathWithin -Path $targetDir -Parent $nodeRoot
        Remove-Item -LiteralPath $targetDir -Recurse -Force
    }

    $downloadPath = Join-Path $env:TEMP "chatgpt2api-$PID-$zipName"
    $extractRoot = Join-Path $env:TEMP "chatgpt2api-node-$PID"
    try {
        Invoke-WebRequest -UseBasicParsing -Uri "https://nodejs.org/dist/latest-v22.x/$zipName" -OutFile $downloadPath
        $actualHash = (Get-FileHash -LiteralPath $downloadPath -Algorithm SHA256).Hash.ToUpperInvariant()
        if ($actualHash -ne $expectedHash) {
            Fail "Node.js 安装包 SHA-256 校验失败。期望 $expectedHash，实际 $actualHash。"
        }

        New-Item -ItemType Directory -Path $extractRoot -Force | Out-Null
        Expand-Archive -LiteralPath $downloadPath -DestinationPath $extractRoot -Force
        $extractedDir = Join-Path $extractRoot $baseName
        if (-not (Test-Path -LiteralPath (Join-Path $extractedDir 'node.exe') -PathType Leaf)) {
            Fail 'Node.js 安装包解压后缺少 node.exe。'
        }
        Move-Item -LiteralPath $extractedDir -Destination $targetDir
    }
    finally {
        if (Test-Path -LiteralPath $downloadPath) {
            Remove-Item -LiteralPath $downloadPath -Force
        }
        if (Test-Path -LiteralPath $extractRoot) {
            Assert-PathWithin -Path $extractRoot -Parent $env:TEMP
            Remove-Item -LiteralPath $extractRoot -Recurse -Force
        }
    }

    if (-not (Test-Path -LiteralPath (Join-Path $targetDir 'node.exe') -PathType Leaf)) {
        Fail 'Node.js 安装失败。'
    }
    return $targetDir
}

function Ensure-NodeRuntime {
    $systemRuntime = Find-SystemNodeRuntime
    if ($null -ne $systemRuntime) {
        $env:Path = "$(Split-Path -Parent $systemRuntime.Node);$env:Path"
        Write-Step "使用系统 Node.js $($systemRuntime.Version)"
        return [pscustomobject]@{
            Node = $systemRuntime.Node
            Npm = $systemRuntime.Npm
        }
    }
    Write-Step '未找到满足 Vite 7 要求的系统 Node.js，将使用便携版。'

    $portable = Find-PortableNode
    if ($null -eq $portable) {
        $portableDir = Install-PortableNode
        $portable = [pscustomobject]@{
            Node = Join-Path $portableDir 'node.exe'
            Npm = Join-Path $portableDir 'npm.cmd'
        }
    }

    $versionInfo = Get-NodeVersionInfo -NodePath $portable.Node
    if (-not (Test-NodeVersionSupported -VersionInfo $versionInfo)) {
        $portableVersionText = if ($null -eq $versionInfo) { '无法读取版本' } else { $versionInfo.Text }
        Fail "便携版 Node.js 版本无效：$portableVersionText"
    }
    $env:Path = "$(Split-Path -Parent $portable.Node);$env:Path"
    Write-Step "使用便携版 Node.js $($versionInfo.Text)"
    return $portable
}

function Test-NpmDependenciesCurrent {
    param([string]$ProjectDir)
    $nodeModules = Join-Path $ProjectDir 'node_modules'
    $lockFile = Join-Path $ProjectDir 'package-lock.json'
    $hiddenLock = Join-Path $nodeModules '.package-lock.json'
    if (-not (Test-Path -LiteralPath $nodeModules -PathType Container)) {
        return $false
    }
    if (-not (Test-Path -LiteralPath $hiddenLock -PathType Leaf)) {
        return $false
    }
    if (-not (Test-Path -LiteralPath $lockFile -PathType Leaf)) {
        return $false
    }
    return (Get-Item -LiteralPath $lockFile).LastWriteTimeUtc -le (Get-Item -LiteralPath $hiddenLock).LastWriteTimeUtc
}

function Get-LatestWriteTimeUtc {
    param([string[]]$Paths)
    $latest = [DateTime]::MinValue
    foreach ($path in $Paths) {
        if (-not (Test-Path -LiteralPath $path)) {
            continue
        }
        $item = Get-Item -LiteralPath $path
        if ($item.PSIsContainer) {
            foreach ($file in @(Get-ChildItem -LiteralPath $path -Recurse -File -Force)) {
                if ($file.FullName -match '\\node_modules\\' -or $file.FullName -match '\\dist\\') {
                    continue
                }
                if ($file.LastWriteTimeUtc -gt $latest) {
                    $latest = $file.LastWriteTimeUtc
                }
            }
        }
        elseif ($item.LastWriteTimeUtc -gt $latest) {
            $latest = $item.LastWriteTimeUtc
        }
    }
    return $latest
}

function Test-FrontendBuildNeeded {
    $indexFile = Join-Path $WebDistDir 'index.html'
    $stampFile = Join-Path $WebDistDir '.local-build-stamp'
    if (-not (Test-Path -LiteralPath $indexFile -PathType Leaf)) {
        return $true
    }
    if (-not (Test-Path -LiteralPath $stampFile -PathType Leaf)) {
        return $true
    }

    $sources = @(
        (Join-Path $WebVueDir 'src'),
        (Join-Path $WebVueDir 'public'),
        (Join-Path $WebVueDir 'index.html'),
        (Join-Path $WebVueDir 'package.json'),
        (Join-Path $WebVueDir 'package-lock.json'),
        (Join-Path $WebVueDir 'vite.config.ts'),
        (Join-Path $WebVueDir 'tsconfig.json'),
        (Join-Path $WebVueDir 'tailwind.config.js'),
        (Join-Path $WebVueDir 'postcss.config.js'),
        (Join-Path $ProjectRoot 'VERSION'),
        (Join-Path $ProjectRoot 'CHANGELOG.md')
    )
    $latestSource = Get-LatestWriteTimeUtc -Paths $sources
    $stampTime = (Get-Item -LiteralPath $stampFile).LastWriteTimeUtc
    return $latestSource -gt $stampTime
}

function Ensure-Frontend {
    param([string]$NpmPath)

    if (-not (Test-Path -LiteralPath (Join-Path $WebVueDir 'package.json') -PathType Leaf)) {
        Fail "未找到前端项目：$WebVueDir"
    }

    if (-not (Test-NpmDependenciesCurrent -ProjectDir $WebVueDir)) {
        Write-Step '安装前端依赖...'
        Push-Location $WebVueDir
        try {
            Invoke-CheckedCommand -FilePath $NpmPath -Arguments @('ci', '--no-audit', '--no-fund') -Description '前端依赖安装'
        }
        finally {
            Pop-Location
        }
    }

    if (-not (Test-FrontendBuildNeeded)) {
        Write-Step '前端构建已是最新，跳过构建。'
        return
    }

    Write-Step '构建前端控制台...'
    Push-Location $WebVueDir
    try {
        Invoke-CheckedCommand -FilePath $NpmPath -Arguments @('run', 'build') -Description '前端构建'
    }
    finally {
        Pop-Location
    }

    $distDir = Join-Path $WebVueDir 'dist'
    if (-not (Test-Path -LiteralPath (Join-Path $distDir 'index.html') -PathType Leaf)) {
        Fail '前端构建完成，但未生成 dist/index.html。'
    }

    if (Test-Path -LiteralPath $WebDistDir) {
        Assert-PathWithin -Path $WebDistDir -Parent $ProjectRoot
        Remove-Item -LiteralPath $WebDistDir -Recurse -Force
    }
    New-Item -ItemType Directory -Path $WebDistDir -Force | Out-Null
    foreach ($entry in @(Get-ChildItem -LiteralPath $distDir -Force)) {
        Copy-Item -LiteralPath $entry.FullName -Destination $WebDistDir -Recurse -Force
    }

    $stampFile = Join-Path $WebDistDir '.local-build-stamp'
    [IO.File]::WriteAllText(
        $stampFile,
        [DateTime]::UtcNow.ToString('o'),
        (New-Object System.Text.UTF8Encoding($false))
    )
    Write-Ok '前端控制台构建完成。'
}

function Ensure-UpscaleDependencies {
    param([string]$NpmPath)
    if (-not (Test-Path -LiteralPath (Join-Path $UpscaleDir 'package.json') -PathType Leaf)) {
        return
    }
    if (Test-NpmDependenciesCurrent -ProjectDir $UpscaleDir) {
        return
    }

    Write-Step '安装图片放大依赖...'
    Push-Location $UpscaleDir
    try {
        Invoke-CheckedCommand -FilePath $NpmPath -Arguments @('ci', '--omit=dev', '--no-audit', '--no-fund') -Description '图片放大依赖安装'
    }
    finally {
        Pop-Location
    }
}

function Get-ListeningPortLine {
    param([int]$PortNumber)
    $lines = @(& netstat.exe -ano -p TCP 2>$null)
    $pattern = ':' + $PortNumber + '\s+'
    foreach ($line in $lines) {
        if (([string]$line) -notmatch $pattern) {
            continue
        }
        $parts = @(([string]$line).Trim() -split '\s+')
        $candidateProcessId = 0
        if ($parts.Count -gt 0) {
            [void][int]::TryParse([string]$parts[$parts.Count - 1], [ref]$candidateProcessId)
        }
        if ($candidateProcessId -gt 0) {
            return ([string]$line).Trim()
        }
    }
    return ''
}

function Test-TcpPortOpen {
    param(
        [string]$HostName = '127.0.0.1',
        [int]$PortNumber,
        [int]$TimeoutMilliseconds = 500
    )

    $client = New-Object System.Net.Sockets.TcpClient
    try {
        $connectTask = $client.ConnectAsync($HostName, $PortNumber)
        if (-not $connectTask.Wait($TimeoutMilliseconds)) {
            return $false
        }
        return $client.Connected
    }
    catch {
        return $false
    }
    finally {
        $client.Dispose()
    }
}


function Get-PortOccupancy {
    param([int]$PortNumber)

    # Get-NetTCPConnection 能识别部分 netstat 文本未正确显示 LISTENING 的监听记录。
    $connection = $null
    try {
        $connections = @(Get-NetTCPConnection -LocalPort $PortNumber -ErrorAction Stop)
        if ($connections.Count -gt 0) {
            # Windows 过渡状态下 State 可能为空；以“真实 PID + RemotePort=0”识别监听端。
            $connection = $connections |
                Where-Object { [int]$_.OwningProcess -gt 0 -and [int]$_.RemotePort -eq 0 } |
                Select-Object -First 1
            if ($null -eq $connection) {
                $connection = $connections |
                    Where-Object { [int]$_.OwningProcess -gt 0 -and [string]$_.State -eq 'Listen' } |
                    Select-Object -First 1
            }
        }
    }
    catch {
        $connection = $null
    }

    if ($null -ne $connection) {
        $ownerProcessId = [int]$connection.OwningProcess
        $localAddress = [string]$connection.LocalAddress
        $displayAddress = if ($localAddress -like '*:*') { "[$localAddress]" } else { $localAddress }
        $line = "TCP ${displayAddress}:$($connection.LocalPort) LISTENING PID $ownerProcessId"
    }
    else {
        $line = Get-ListeningPortLine -PortNumber $PortNumber
        if ([string]::IsNullOrWhiteSpace($line)) {
            return $null
        }
        $ownerProcessId = 0
        $parts = @($line -split '\s+')
        if ($parts.Count -gt 0) {
            [void][int]::TryParse([string]$parts[$parts.Count - 1], [ref]$ownerProcessId)
        }
    }

    $ownerName = '未知进程'
    if ($ownerProcessId -gt 0) {
        try {
            $ownerName = (Get-Process -Id $ownerProcessId -ErrorAction Stop).ProcessName
        }
        catch {
            $ownerName = '进程已退出或无权限读取'
        }
    }

    return [pscustomobject]@{
        Line = $line
        ProcessId = $ownerProcessId
        ProcessName = $ownerName
        Display = if ($ownerProcessId -gt 0) {
            "$ownerName (PID $ownerProcessId)"
        }
        else {
            'PID 未知'
        }
    }
}

function Stop-PortOccupancy {
    param(
        [int]$PortNumber,
        [int]$TimeoutSeconds = 8
    )

    $occupancy = Get-PortOccupancy -PortNumber $PortNumber
    if ($null -eq $occupancy) {
        return
    }

    if ($occupancy.ProcessId -le 4) {
        Fail "端口 $PortNumber 被系统进程占用：$($occupancy.Display)，无法自动释放。"
    }
    if ($occupancy.ProcessId -eq $PID) {
        Fail "端口 $PortNumber 被当前启动器进程占用，无法自动释放。"
    }

    Write-Step "端口 $PortNumber 被 $($occupancy.Display) 占用，正在释放..."
    try {
        Stop-Process -Id $occupancy.ProcessId -Force -ErrorAction Stop
    }
    catch {
        # 进程可能在读取占用后自然退出；若端口已释放，则视为成功。
        if ($null -eq (Get-PortOccupancy -PortNumber $PortNumber)) {
            Write-Ok "端口 $PortNumber 已由进程自行释放。"
            return
        }
        $taskkill = Get-Command taskkill.exe -ErrorAction SilentlyContinue
        if ($null -eq $taskkill) {
            Fail "无法终止占用端口的进程 $($occupancy.Display)：$($_.Exception.Message)"
        }
        & $taskkill.Source /PID $occupancy.ProcessId /T /F 2>$null | Out-Null
        if ($LASTEXITCODE -ne 0) {
            # taskkill 报“进程不存在”也属于竞态成功：只要端口已释放就继续启动。
            if ($null -eq (Get-PortOccupancy -PortNumber $PortNumber)) {
                Write-Ok "端口 $PortNumber 已由进程自行释放。"
                return
            }
            Fail "无法终止占用端口的进程 $($occupancy.Display)，taskkill 退出码：$LASTEXITCODE"
        }
    }

    $deadline = [DateTime]::UtcNow.AddSeconds($TimeoutSeconds)
    while ([DateTime]::UtcNow -lt $deadline) {
        if ($null -eq (Get-PortOccupancy -PortNumber $PortNumber)) {
            Write-Ok "端口 $PortNumber 已释放。"
            return
        }
        Start-Sleep -Milliseconds 200
    }

    $latest = Get-PortOccupancy -PortNumber $PortNumber
    $latestDisplay = if ($null -eq $latest) { '未知进程' } else { $latest.Display }
    Fail "端口 $PortNumber 在终止进程后仍未释放，当前占用：$latestDisplay。"
}


function Invoke-Main {
    Set-Location -LiteralPath $ProjectRoot

    if (-not (Test-Path -LiteralPath (Join-Path $ProjectRoot 'pyproject.toml') -PathType Leaf)) {
        Fail "项目根目录无效：$ProjectRoot"
    }
    if (-not (Test-Path -LiteralPath (Join-Path $ProjectRoot 'uv.lock') -PathType Leaf)) {
        Fail '缺少 uv.lock，无法按锁定版本安装 Python 依赖。'
    }

    $initialProcessAuthKey = Get-EnvValue 'CHATGPT2API_AUTH_KEY'
    if (-not [string]::IsNullOrWhiteSpace($initialProcessAuthKey) -and -not (Test-ValidAuthKey $initialProcessAuthKey)) {
        Fail '系统环境变量 CHATGPT2API_AUTH_KEY 是占位值，请删除或改为真实密钥后重试。'
    }

    Load-DotEnv
    Initialize-EnvFile
    $envAuthBeforeResolve = Get-EnvValue 'CHATGPT2API_AUTH_KEY'
    $auth = Resolve-AuthKey
    [Environment]::SetEnvironmentVariable('CHATGPT2API_AUTH_KEY', $auth.Value, [EnvironmentVariableTarget]::Process)

    if ($auth.Source -eq 'generated' -or ($auth.Source -eq 'config' -and -not [string]::IsNullOrWhiteSpace($envAuthBeforeResolve))) {
        Write-EnvFileValue -Name 'CHATGPT2API_AUTH_KEY' -Value $auth.Value
    }

    if ($Port -eq 0) {
        $portText = Get-EnvValue 'CHATGPT2API_PORT'
        if ([string]::IsNullOrWhiteSpace($portText)) {
            $portText = '3000'
        }
        $parsedPort = 0
        if (-not [int]::TryParse($portText, [ref]$parsedPort) -or $parsedPort -lt 1 -or $parsedPort -gt 65535) {
            Fail "CHATGPT2API_PORT 无效：$portText"
        }
        $Port = $parsedPort
    }
    if ($Port -lt 1 -or $Port -gt 65535) {
        Fail "端口无效：$Port"
    }
    [Environment]::SetEnvironmentVariable('CHATGPT2API_PORT', [string]$Port, [EnvironmentVariableTarget]::Process)
    Write-EnvFileValue -Name 'CHATGPT2API_PORT' -Value ([string]$Port)

    $threadTokensText = Get-EnvValue 'CHATGPT2API_THREAD_TOKENS'
    if ([string]::IsNullOrWhiteSpace($threadTokensText)) {
        $threadTokensText = '120'
    }
    $threadTokens = 0
    if (-not [int]::TryParse($threadTokensText, [ref]$threadTokens) -or $threadTokens -lt 1) {
        Fail "CHATGPT2API_THREAD_TOKENS 必须是正整数：$threadTokensText"
    }
    [Environment]::SetEnvironmentVariable('CHATGPT2API_THREAD_TOKENS', [string]$threadTokens, [EnvironmentVariableTarget]::Process)
    Write-EnvFileValue -Name 'CHATGPT2API_THREAD_TOKENS' -Value ([string]$threadTokens)

    if ([string]::IsNullOrWhiteSpace((Get-EnvValue 'TZ'))) {
        [Environment]::SetEnvironmentVariable('TZ', 'Asia/Shanghai', [EnvironmentVariableTarget]::Process)
        Write-EnvFileValue -Name 'TZ' -Value 'Asia/Shanghai'
    }

    if ([string]::IsNullOrWhiteSpace($ListenHost)) {
        $ListenHost = Get-EnvValue 'CHATGPT2API_HOST'
        if ([string]::IsNullOrWhiteSpace($ListenHost)) {
            $ListenHost = '127.0.0.1'
        }
    }

    # 先快速检查并释放旧服务，避免在端口占用时继续安装依赖或构建前端。
    Stop-PortOccupancy -PortNumber $Port

    $python = Ensure-PythonEnvironment
    $node = Ensure-NodeRuntime
    Ensure-Frontend -NpmPath $node.Npm
    Ensure-UpscaleDependencies -NpmPath $node.Npm

    # 依赖和前端准备可能耗时，启动前再次检查并释放端口，避免竞态导致 10048。
    Stop-PortOccupancy -PortNumber $Port

    $authSource = [string]$auth.Source
    $authValue = [string]$auth.Value
    $onServiceReady = {
        param([int]$ReadyPort)
        Write-Host ''
        Write-Host "控制台：http://localhost:$ReadyPort" -ForegroundColor Green
        Write-Host "API：http://localhost:$ReadyPort/v1" -ForegroundColor Green
        if ($authSource -eq 'generated') {
            Write-Host "管理密钥：$authValue" -ForegroundColor Yellow
            Write-Host '该密钥已写入 .env，请妥善保存。'
        }
        elseif ($authSource -eq 'config') {
            Write-Host '管理密钥：已从 config.json 读取。'
        }
        else {
            Write-Host '管理密钥：已从环境变量或 .env 读取。'
        }
        Write-Host '按 Ctrl+C 或关闭窗口停止服务。'
        Write-Host ''
    }

    Write-Step '启动 ChatGPT2API...'
    $serviceExitCode = Start-ProcessInKillOnCloseJob -FilePath $python -ArgumentList @(
        '-m',
        'uvicorn',
        'main:app',
        '--host',
        $ListenHost,
        '--port',
        [string]$Port,
        '--access-log'
    ) -Port $Port -ProbeHost $ListenHost -OnReady $onServiceReady
    if ($serviceExitCode -ne 0) {
        Fail "服务异常退出，退出码：$serviceExitCode"
    }
}

try {
    Invoke-Main
}
catch {
    Write-Host ''
    Write-Host "[启动失败] $($_.Exception.Message)" -ForegroundColor Red
    exit 1
}
