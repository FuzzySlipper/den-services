# Read-only Windows probe, run through ordinary SSH; no desktop lease needed.
param([string]$OptionsBase64 = "e30=")
$ErrorActionPreference = "Stop"
$options = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($OptionsBase64)) | ConvertFrom-Json
$os = Get-CimInstance Win32_OperatingSystem
$cpu = Get-CimInstance Win32_PerfFormattedData_PerfOS_Processor -Filter "Name='_Total'"
$usage = @{}
Get-CimInstance Win32_PerfFormattedData_PerfProc_Process | ForEach-Object {
    $usage[[int]$_.IDProcess] = [double]$_.PercentProcessorTime
}
$all = @(Get-CimInstance Win32_Process | ForEach-Object {
    if ($_.ProcessId -gt 0) {
        $line = [string]$_.CommandLine
        if (-not $line) { $line = [string]$_.Name }
        if ($line.Length -gt 400) { $line = $line.Substring(0, 400) }
        # Sort-Object finds no fields in a plain hashtable.
        [pscustomobject]@{pid=[int]$_.ProcessId; command=$line; cwd=""; rss_bytes=[double]$_.WorkingSetSize; cpu_percent=$usage[[int]$_.ProcessId]}
    }
})
$selected = @($all | Sort-Object rss_bytes -Descending | Select-Object -First 10)
$selected += @($all | Sort-Object cpu_percent -Descending | Select-Object -First 10)
$gpus = @()
$warnings = @()
$smi = Get-Command nvidia-smi.exe -ErrorAction SilentlyContinue
if ($smi) {
    $lines = & $smi.Source --query-gpu=name,utilization.gpu,memory.total,memory.used --format=csv,noheader,nounits
    foreach ($line in $lines) {
        $parts = $line -split ','
        $used = $null
        $util = $null
        if ($parts[3].Trim() -match '^[\d.]+$') { $used = [double]$parts[3] * 1MB }
        if ($parts[1].Trim() -match '^[\d.]+$') { $util = [double]$parts[1] }
        $gpus += @{name=$parts[0].Trim(); utilization_percent=$util; memory_total_bytes=[double]$parts[2]*1MB; memory_used_bytes=$used; memory_note="Dedicated VRAM; WDDM may omit memory usage"}
    }
} else { $warnings += "nvidia-smi unavailable; GPU usage unknown" }
# nvidia-smi knows only NVIDIA's cards; Windows counts the use of any other
# itself, except of Microsoft's software renderer (0x1414).
try {
    $others = @(Get-ChildItem HKLM:\SOFTWARE\Microsoft\DirectX | ForEach-Object { Get-ItemProperty $_.PSPath } |
        Where-Object { $_.AdapterLuid -and $_.VendorId -notin 0x10DE, 0x1414 })
    if ($others) {
        $engines = @(Get-CimInstance Win32_PerfFormattedData_GPUPerformanceCounters_GPUEngine)
        $memory = @(Get-CimInstance Win32_PerfFormattedData_GPUPerformanceCounters_GPUAdapterMemory)
    }
    foreach ($adapter in $others) {
        $luid = 'luid_0x{0:X8}_0x{1:X8}_' -f ($adapter.AdapterLuid -shr 32), ($adapter.AdapterLuid -band 0xFFFFFFFFL)
        $used = $memory | Where-Object Name -like "$luid*" | Select-Object -First 1
        if (-not $used) { continue } # an adapter from before the last start
        # An engine is as busy as all its processes together, the chip as its busiest engine.
        $busy = @{}
        $engines | Where-Object Name -like "*$luid*" | ForEach-Object { $busy[$_.Name -replace '^pid_\d+_'] += [double]$_.UtilizationPercentage }
        $gpus += @{
            name=$adapter.Description; utilization_percent=[Math]::Min(100, [double]($busy.Values | Measure-Object -Maximum).Maximum)
            memory_total_bytes=[double]$adapter.DedicatedVideoMemory + $adapter.SharedSystemMemory
            memory_used_bytes=[double]$used.DedicatedUsage + $used.SharedUsage; memory_note="Shares the machine's memory"
        }
    }
} catch { $warnings += "Windows' own graphics counters unavailable: $($_.Exception.Message)" }
$paths = @{}
foreach ($path in $options.paths) { $paths[$path] = [bool](Test-Path -LiteralPath $path) }
$disks = @(Get-CimInstance Win32_LogicalDisk -Filter "DriveType=3" | ForEach-Object {
    @{path=$_.DeviceID; total_bytes=[double]$_.Size; free_bytes=[double]$_.FreeSpace}
})
@{
    sampled_at=([DateTimeOffset]::UtcNow.ToUnixTimeSeconds()); platform=$os.Caption
    cpu_count=[Environment]::ProcessorCount; cpu_percent=[double]$cpu.PercentProcessorTime
    memory=@{total_bytes=[double]$os.TotalVisibleMemorySize*1KB; available_bytes=[double]$os.FreePhysicalMemory*1KB}
    processes=@($selected | Sort-Object pid -Unique); gpus=$gpus; disks=$disks
    containers=@(); paths=$paths; warnings=$warnings
} | ConvertTo-Json -Depth 7 -Compress
