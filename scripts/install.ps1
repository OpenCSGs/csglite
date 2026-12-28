# csghub-lite runs this script with -EngineOnly at start-up to align llama-server
# after replacing its own binary: only the engine needs to be installed then.
# Pass -NoEngine (or set CSGHUB_LITE_NO_ENGINE=1) to install csghub-lite only
# and skip native llama-server installation.
Param(
    [string]$InstallDir = "$HOME\bin",
    [switch]$EngineOnly,
    [switch]$NoEngine
)

$ErrorActionPreference = "Stop"

$Repo = "OpenCSGs/csglite"
$BinaryName = "csghub-lite.exe"
$LlamaCppRepo = "ggml-org/llama.cpp"
$LlamaCppDefaultTag = if ($env:CSGHUB_LITE_LLAMA_CPP_TAG) { $env:CSGHUB_LITE_LLAMA_CPP_TAG } else { "b11541" }

$GitHubApi = "https://api.github.com/repos"
$ScionHost = if ($env:CSGHUB_LITE_SCION_HOST) { $env:CSGHUB_LITE_SCION_HOST.TrimEnd('/') } else { "https://scion.opencsg.com" }
$ScionRepo = if ($env:CSGHUB_LITE_SCION_REPO) { $env:CSGHUB_LITE_SCION_REPO.Trim('/') } else { "OpenCSG-Community/csglite" }
$ScionDlBase = "$ScionHost/hub/v1/dl/$ScionRepo"
$LlamaScionRepo = if ($env:CSGHUB_LITE_LLAMA_SCION_REPO) { $env:CSGHUB_LITE_LLAMA_SCION_REPO.Trim('/') } else { "OpenCSG-Community/llama-cpp" }
$LlamaMirrorBaseUrl = if ($env:CSGHUB_LITE_LLAMA_SCION_BASE_URL) { $env:CSGHUB_LITE_LLAMA_SCION_BASE_URL.TrimEnd('/') } else { "$ScionHost/hub/v1/dl/$LlamaScionRepo/download" }

function Info([string]$msg) { Write-Host "[INFO] $msg" -ForegroundColor Green }
function Warn([string]$msg) { Write-Host "[WARN] $msg" -ForegroundColor Yellow }
function Fail([string]$msg) { Write-Host "[ERROR] $msg" -ForegroundColor Red; exit 1 }

function Detect-Region {
    $region = $env:CSGHUB_LITE_REGION
    if ($region) { return $region }
    try {
        $country = (Invoke-WebRequest -Uri "https://ipinfo.io/country" -UseBasicParsing -TimeoutSec 5).Content.Trim()
        if ($country -eq "CN") { return "CN" }
        if ($country) { return "INTL" }
    } catch {}
    return "CN"
}

function Download-File([string]$Url, [string]$OutFile) {
    Invoke-WebRequest -Uri $Url -OutFile $OutFile -UseBasicParsing
}

function Try-Download {
    param([string]$OutFile, [string[]]$Urls)
    foreach ($url in $Urls) {
        try {
            Info "Trying $url"
            Download-File -Url $url -OutFile $OutFile
            Info "Downloaded from $url"
            return $true
        } catch {
            Warn "Failed: $url"
        }
    }
    return $false
}

function Try-DownloadText {
    param([string[]]$Urls)
    foreach ($url in $Urls) {
        try {
            return (Invoke-RestMethod -Uri $url -UseBasicParsing -TimeoutSec 30)
        } catch {
            continue
        }
    }
    return $null
}

function Region-Download {
    param([string]$OutFile, [string]$GitHubUrl, [string]$MirrorUrl)
    if ($script:Region -eq "CN") {
        return Try-Download -OutFile $OutFile -Urls @($MirrorUrl, $GitHubUrl)
    } else {
        return Try-Download -OutFile $OutFile -Urls @($GitHubUrl, $MirrorUrl)
    }
}

function Region-DownloadText {
    param([string]$GitHubUrl, [string]$MirrorUrl)
    if ($script:Region -eq "CN") {
        return Try-DownloadText -Urls @($MirrorUrl, $GitHubUrl)
    } else {
        return Try-DownloadText -Urls @($GitHubUrl, $MirrorUrl)
    }
}

function Get-ReleaseAssetNames {
    param(
        [Parameter(Mandatory = $true)] $Release,
        [Parameter(Mandatory = $true)][string]$Pattern
    )

    if (-not $Release) {
        return @()
    }

    if ($Release -is [byte[]]) {
        $serialized = [System.Text.Encoding]::UTF8.GetString($Release)
    } elseif ($Release -is [string]) {
        $serialized = $Release
    } else {
        try {
            $serialized = $Release | ConvertTo-Json -Depth 10 -Compress
        } catch {
            $serialized = [string]$Release
        }
    }

    $regex = [regex]$Pattern
    $seen = @{}
    $assets = @()
    foreach ($match in $regex.Matches($serialized)) {
        if (-not $seen.ContainsKey($match.Value)) {
            $seen[$match.Value] = $true
            $assets += $match.Value
        }
    }

    return $assets
}

function Get-LatestVersionFromScion {
    try {
        $raw = (Invoke-WebRequest -Uri "$ScionDlBase/latest" -UseBasicParsing -TimeoutSec 30).Content
        if ($raw -is [byte[]]) {
            $raw = [System.Text.Encoding]::UTF8.GetString($raw)
        }
        $tag = ([string]$raw -split "`r?`n")[0].Trim()
        if ($tag -match '^v?\d+\.\d+\.\d+') {
            if ($tag.StartsWith("v")) { return $tag }
            return "v$tag"
        }
    } catch {}
    return $null
}

function Get-LatestVersionFromGitHub {
    try {
        $release = Invoke-RestMethod -Uri "$GitHubApi/$Repo/releases/latest" -UseBasicParsing -TimeoutSec 30
        if ($release -and $release.tag_name) { return $release.tag_name }
    } catch {}
    return $null
}

function Get-LatestVersion {
    if ($script:Region -eq "CN") {
        $v = Get-LatestVersionFromScion
        if ($v) { return $v }
        return Get-LatestVersionFromGitHub
    } else {
        $v = Get-LatestVersionFromGitHub
        if ($v) { return $v }
        return Get-LatestVersionFromScion
    }
}

function Ensure-PathContains([string]$dir) {
    $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $parts = @()
    if ($userPath) { $parts = $userPath.Split(';') }
    if ($parts -notcontains $dir) {
        $newPath = if ($userPath) { "$dir;$userPath" } else { $dir }
        [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
        if ($env:Path -notlike "*$dir*") {
            $env:Path = "$dir;$env:Path"
        }
        Info "Added $dir to PATH."
    }
}

function Resolve-NVIDIASMI {
    $cmd = Get-Command "nvidia-smi" -ErrorAction SilentlyContinue
    if ($cmd) {
        return $cmd.Source
    }

    $candidates = @()
    if ($env:ProgramFiles) {
        $candidates += Join-Path $env:ProgramFiles "NVIDIA Corporation\NVSMI\nvidia-smi.exe"
    }
    $programFilesX86 = ${env:ProgramFiles(x86)}
    if ($programFilesX86) {
        $candidates += Join-Path $programFilesX86 "NVIDIA Corporation\NVSMI\nvidia-smi.exe"
    }

    foreach ($candidate in $candidates) {
        if (Test-Path -LiteralPath $candidate -PathType Leaf) {
            return $candidate
        }
    }

    return $null
}

function Install-CsghubLite {
    $arch = $env:PROCESSOR_ARCHITECTURE
    switch ($arch) {
        "AMD64" { $archToken = "amd64" }
        "ARM64" { $archToken = "arm64" }
        default { Fail "Unsupported architecture: $arch" }
    }

    $version = if ($env:CSGHUB_LITE_VERSION) { $env:CSGHUB_LITE_VERSION.Trim() } else { Get-LatestVersion }
    if (-not $version) { Fail "Could not determine latest version. Set CSGHUB_LITE_VERSION manually." }
    if (-not $version.StartsWith("v")) { $version = "v$version" }
    Info "Version: $version"

    $versionNum = $version.TrimStart('v')
    $archiveName = "csghub-lite_${versionNum}_windows-${archToken}.zip"
    $githubUrl = "https://github.com/$Repo/releases/download/$version/$archiveName"
    $mirrorUrl = "$ScionDlBase/download/$version/$archiveName"

    $tmpDir = Join-Path ([IO.Path]::GetTempPath()) ("csghub-lite-install-" + [Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Force -Path $tmpDir | Out-Null
    $zipPath = Join-Path $tmpDir $archiveName

    if (-not (Region-Download -OutFile $zipPath -GitHubUrl $githubUrl -MirrorUrl $mirrorUrl)) {
        Fail "Failed to download csghub-lite."
    }

    Expand-Archive -Path $zipPath -DestinationPath $tmpDir -Force
    $bin = Get-ChildItem -Path $tmpDir -Recurse -Filter "csghub-lite.exe" | Select-Object -First 1
    if (-not $bin) { Fail "csghub-lite.exe not found in archive." }

    New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
    $target = Join-Path $InstallDir "csghub-lite.exe"
    Copy-Item -Path $bin.FullName -Destination $target -Force
    Ensure-PathContains -dir $InstallDir
    Info "Installed csghub-lite to $target"
}

function Install-LlamaServer {
    $existingLlama = Get-Command "llama-server.exe" -ErrorAction SilentlyContinue
    if ($existingLlama) {
        Info "llama-server found at $($existingLlama.Source)"
    } else {
        Warn "llama-server not found. It is required for model inference."
    }

    $customCmd = $env:CSGHUB_LITE_LLAMA_CPP_INSTALL_CMD
    if ($customCmd) {
        Info "Installing llama.cpp via custom command..."
        try {
            powershell -NoProfile -ExecutionPolicy Bypass -Command $customCmd | Out-Null
            if (Get-Command "llama-server.exe" -ErrorAction SilentlyContinue) {
                Info "llama-server installed."
                return
            }
        } catch {
            Warn "Custom install command failed: $customCmd"
        }
    }

    $llamaTag = $LlamaCppDefaultTag
    $ghUrl = "$GitHubApi/$LlamaCppRepo/releases/tags/$llamaTag"
    $scionManifestUrl = "$LlamaMirrorBaseUrl/$llamaTag/assets.txt"
    $release = Region-DownloadText -GitHubUrl $ghUrl -MirrorUrl $scionManifestUrl
    if (-not $release) {
        Warn "Failed to query llama.cpp release metadata for $llamaTag. Continuing with the pinned tag."
    }

    # Compare local and remote versions to skip unnecessary downloads.
    # b11541 and later print "version: <semver>-dev (build <n>, commit <hash>)";
    # older releases print "version: <n> (<hash>)". Both carry the build id in the
    # parenthesised group, so only read it from there: a bare "version: <semver>"
    # line has no build id and must not leak a version digit.
    # Upstream <n> is often git rev-list --count; shallow clones get small n — do not treat as official b-id.
    if ($existingLlama) {
        $localBuild = $null
        $llamaBinDir = Split-Path $existingLlama.Source -Parent
        $savedPath = $env:Path
        try {
            # Help loader find co-located DLLs when running --version
            if ($llamaBinDir -and $env:Path -notlike "*$llamaBinDir*") {
                $env:Path = "$llamaBinDir;$env:Path"
            }
            $verLines = @(& $existingLlama.Source --version 2>&1 | ForEach-Object { $_.ToString() })
            $verFooter = $verLines | Where-Object { $_ -match '^\s*version:\s+' } | Select-Object -Last 1
            if ($verFooter -match '\(build\s+(\d+)') {
                $localBuild = $Matches[1]
            } elseif ($verFooter -match '^\s*version:\s+(\d+)\s+\(') {
                $localBuild = $Matches[1]
            }
        } catch {
        } finally {
            $env:Path = $savedPath
        }

        $remoteBuild = $llamaTag.TrimStart('b')
        $rn = 0
        $ln = 0
        if ($localBuild -and [int]::TryParse($remoteBuild, [ref]$rn) -and [int]::TryParse($localBuild, [ref]$ln)) {
            if ($ln -le 100 -and $rn -ge 2000) {
                Info "Ignoring local llama-server build id $localBuild (not comparable to official $llamaTag; often from shallow git clone)."
                $localBuild = $null
            }
        }
        if ($localBuild -and $localBuild -eq $remoteBuild) {
            Info "llama-server is already up to date ($llamaTag)."
            return
        }
        if ($localBuild) {
            Info "Upgrading llama-server from b$localBuild to $llamaTag..."
        } else {
            Info "Upgrading llama-server to $llamaTag..."
        }
    }

    Info "llama.cpp release: $llamaTag (aligned with bundled converter)"

    $arch = $env:PROCESSOR_ARCHITECTURE
    $archToken = if ($arch -eq "AMD64") { "x64" } elseif ($arch -eq "ARM64") { "arm64" } else { $null }
    if (-not $archToken) {
        Warn "Unsupported architecture for llama-server: $arch"
        return
    }

    $nvidiaSmi = Resolve-NVIDIASMI
    $hasCuda = [bool]$nvidiaSmi

    # Build ordered list of candidate assets (best match first)
    $candidates = [System.Collections.Generic.List[object]]::new()
    $candidateAssets = @{}
    $cudartName = $null
    $escapedTag = [regex]::Escape($llamaTag)
    function Add-Candidate {
        param([string]$Asset, [string]$Cudart = $null)
        if (-not $Asset) {
            return
        }
        if ($candidateAssets.ContainsKey($Asset)) {
            return
        }
        $candidateAssets[$Asset] = $true
        [void]$candidates.Add(@{ Asset = $Asset; Cudart = $Cudart })
    }

    if ($hasCuda) {
        Info "NVIDIA GPU detected, trying CUDA build first."
        Add-Candidate -Asset "llama-${llamaTag}-bin-win-cuda-12.4-${archToken}.zip" -Cudart "cudart-llama-bin-win-cuda-12.4-${archToken}.zip"
        $cudaAssets = Get-ReleaseAssetNames -Release $release -Pattern "llama-${escapedTag}-bin-win-cuda-[0-9.]+-${archToken}\.zip"
        foreach ($asset in $cudaAssets) {
            $cudartAsset = $null
            if ($asset -match "^llama-${escapedTag}-bin-win-cuda-([0-9.]+)-${archToken}\.zip$") {
                $cudartAsset = "cudart-llama-bin-win-cuda-$($Matches[1])-${archToken}.zip"
            }
            Add-Candidate -Asset $asset -Cudart $cudartAsset
        }
        Add-Candidate -Asset "llama-${llamaTag}-bin-win-vulkan-${archToken}.zip"
    }
    Add-Candidate -Asset "llama-${llamaTag}-bin-win-cpu-${archToken}.zip"

    $tmpDir = Join-Path ([IO.Path]::GetTempPath()) ("llama-install-" + [Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Force -Path $tmpDir | Out-Null

    $downloaded = $false
    $assetName = $null
    foreach ($c in $candidates) {
        $tryAsset = $c.Asset
        $githubDl = "https://github.com/$LlamaCppRepo/releases/download/$llamaTag/$tryAsset"
        $mirrorDl = "$LlamaMirrorBaseUrl/$llamaTag/$tryAsset"
        $zipPath = Join-Path $tmpDir $tryAsset
        if (Region-Download -OutFile $zipPath -GitHubUrl $githubDl -MirrorUrl $mirrorDl) {
            $assetName = $tryAsset
            $cudartName = $c.Cudart
            $downloaded = $true
            break
        }
        Warn "Asset $tryAsset not available, trying next option..."
    }
    if (-not $downloaded) {
        Warn "Failed to download llama.cpp $llamaTag."
        return
    }
    Info "Downloaded $assetName"

    if ($cudartName) {
        $cudartGh = "https://github.com/$LlamaCppRepo/releases/download/$llamaTag/$cudartName"
        $cudartMirror = "$LlamaMirrorBaseUrl/$llamaTag/$cudartName"
        $cudartZip = Join-Path $tmpDir $cudartName
        if (Region-Download -OutFile $cudartZip -GitHubUrl $cudartGh -MirrorUrl $cudartMirror) {
            Expand-Archive -Path $cudartZip -DestinationPath $tmpDir -Force
        } else {
            Warn "Failed to download CUDA runtime. GPU acceleration may not work."
        }
    }

    Expand-Archive -Path $zipPath -DestinationPath $tmpDir -Force
    $server = Get-ChildItem -Path $tmpDir -Recurse -Filter "llama-server.exe" | Select-Object -First 1
    if (-not $server) {
        Warn "llama-server.exe not found in archive."
        return
    }

    $llamaInstallDir = $InstallDir
    if ($existingLlama) {
        $llamaInstallDir = Split-Path $existingLlama.Source -Parent
    }

    New-Item -ItemType Directory -Force -Path $llamaInstallDir | Out-Null
    # Recursively copy all DLLs from the extract tree (archives may place deps outside the exe folder).
    Get-ChildItem -Path $tmpDir -Recurse -Filter "*.dll" -File | ForEach-Object {
        Copy-Item -Path $_.FullName -Destination (Join-Path $llamaInstallDir $_.Name) -Force
    }
    Copy-Item -Path $server.FullName -Destination (Join-Path $llamaInstallDir "llama-server.exe") -Force
    Ensure-PathContains -dir $llamaInstallDir
    Info "Installed llama-server to $llamaInstallDir"
}

# Get-CsghubLiteCliProcesses returns running csghub-lite processes, leaving out
# desktop sidecars ("serve --desktop"). The CSGLite desktop app owns and
# respawns its own csghub-lite backend, so the installer must neither treat it
# as the CLI service nor kill it.
function Get-CsghubLiteCliProcesses {
    $procs = @(Get-Process -Name "csghub-lite" -ErrorAction SilentlyContinue)
    if ($procs.Count -eq 0) { return @() }
    $desktopIds = @()
    try {
        $desktopIds = @(Get-CimInstance Win32_Process -Filter "Name = 'csghub-lite.exe'" -ErrorAction Stop |
            Where-Object { $_.CommandLine -match '(^|\s)--desktop(\s|=|$)' } |
            ForEach-Object { $_.ProcessId })
    } catch {}
    return @($procs | Where-Object { $desktopIds -notcontains $_.Id })
}

function Check-Existing {
    $existing = Get-Command "csghub-lite.exe" -ErrorAction SilentlyContinue
    if (-not $existing) {
        Info "No existing installation found."
        return
    }

    $oldVersion = "unknown"
    try {
        $oldVersion = (& $existing.Source --version 2>$null) | Select-Object -First 1
        if (-not $oldVersion) { $oldVersion = "unknown" }
    } catch {}

    Write-Host ""
    Warn "Existing installation detected:"
    Write-Host "  Binary:  $($existing.Source)"
    Write-Host "  Version: $oldVersion"

    $procs = @(Get-CsghubLiteCliProcesses)
    $hasRunning = $false
    if ($procs.Count -gt 0) {
        $hasRunning = $true
        $script:WasServerRunning = $true
        Warn "Running csghub-lite process(es) detected."
    }

    if ($env:CSGHUB_LITE_FORCE -eq "1") {
        if ($hasRunning) {
            Info "Force mode: stopping running processes..."
            $procs | Stop-Process -Force -ErrorAction SilentlyContinue
            Start-Sleep -Seconds 2
        }
        return
    }

    Write-Host ""
    if ($hasRunning) {
        $prompt = "Stop running instances and replace with the new version? [y/N]"
    } else {
        $prompt = "Replace the existing installation? [y/N]"
    }

    $answer = Read-Host $prompt
    if ($answer -notmatch '^[yY](es)?$') {
        Info "Installation cancelled."
        exit 0
    }

    if ($hasRunning) {
        Info "Stopping running processes..."
        $procs | Stop-Process -Force -ErrorAction SilentlyContinue
        Start-Sleep -Seconds 2
    }
}

function Check-PythonOptional {
    # Python is optional — only needed for rare/unsupported architectures.
    # The built-in Go converter handles 160+ architectures natively.
    $python = $null
    foreach ($name in @("python3", "python")) {
        $cmd = Get-Command $name -ErrorAction SilentlyContinue
        if ($cmd) {
            try {
                $ver = & $cmd.Source -c "import sys; print(sys.version_info.major)" 2>$null
                if ($ver -eq "3") {
                    $python = $cmd.Source
                    break
                }
            } catch {}
        }
    }

    if ($python) {
        Info "Python 3 found (optional): $(& $python --version 2>&1)"
    } else {
        Info "Python 3 not found (optional - not required for most models)."
    }
}

function Test-CsghubLiteServerRunning {
    param([string]$BinaryPath)

    $nativeErrorPrefVar = Get-Variable -Name PSNativeCommandUseErrorActionPreference -Scope Global -ErrorAction SilentlyContinue
    $nativeErrorPrefOriginal = $null
    if ($nativeErrorPrefVar) {
        $nativeErrorPrefOriginal = $nativeErrorPrefVar.Value
        Set-Variable -Name PSNativeCommandUseErrorActionPreference -Scope Global -Value $false
    }

    $exitCode = 1
    try {
        try {
            & $BinaryPath ps *> $null
        } catch {
            # A stopped server should not turn the installer probe into a terminating error.
        }
        if ($null -ne $LASTEXITCODE) {
            $exitCode = $LASTEXITCODE
        }
        return ($exitCode -eq 0)
    } finally {
        if ($nativeErrorPrefVar) {
            Set-Variable -Name PSNativeCommandUseErrorActionPreference -Scope Global -Value $nativeErrorPrefOriginal
        }
    }
}

function Apply-ClusterSecret {
    param([string]$BinaryPath)

    # Persist CSGHUB_LITE_CLUSTER_SECRET (and the optional CSGHUB_LITE_CLUSTER_NAME)
    # so machines installed with the same secret form one LAN compute cluster
    # automatically, however the service is started later.
    if (-not $env:CSGHUB_LITE_CLUSTER_SECRET) { return }
    try {
        & $BinaryPath config set cluster_secret $env:CSGHUB_LITE_CLUSTER_SECRET | Out-Null
        if ($LASTEXITCODE -eq 0) {
            Info "Cluster secret saved; this machine will join the cluster of every machine installed with the same secret."
        } else {
            Warn "Could not save the cluster secret. Run: csghub-lite config set cluster_secret <secret>"
        }
        if ($env:CSGHUB_LITE_CLUSTER_NAME) {
            & $BinaryPath config set cluster_name $env:CSGHUB_LITE_CLUSTER_NAME | Out-Null
        }
    } catch {
        Warn "Could not save the cluster secret: $($_.Exception.Message)"
    }
}

function Start-CsghubLiteServer {
    param([string]$BinaryPath)

    Apply-ClusterSecret -BinaryPath $BinaryPath
    if (Test-CsghubLiteServerRunning -BinaryPath $BinaryPath) {
        Info "csghub-lite server is already running."
        $script:ServerStartStatus = "running"
        return
    }

    try {
        Start-Process -FilePath $BinaryPath -ArgumentList "serve" -WorkingDirectory (Split-Path $BinaryPath -Parent) -WindowStyle Hidden | Out-Null
    } catch {
        Warn "Failed to launch background server: $($_.Exception.Message)"
        return
    }

    for ($i = 0; $i -lt 20; $i++) {
        Start-Sleep -Milliseconds 500
        if (Test-CsghubLiteServerRunning -BinaryPath $BinaryPath) {
            Info "Started csghub-lite server in background."
            $script:ServerStartStatus = "started"
            return
        }
    }

    Warn "Could not verify background server startup. Try: csghub-lite serve"
    $script:ServerStartStatus = "failed"
}

# ---- Main ----
$script:Region = Detect-Region
$script:ServerStartStatus = "failed"
$script:WasServerRunning = $false
Info "Detected region: $script:Region"

$noEngineEnv = if ($null -ne $env:CSGHUB_LITE_NO_ENGINE) { $env:CSGHUB_LITE_NO_ENGINE.Trim() } else { "" }
$noEngineFromEnv = $false
if ($noEngineEnv -match '^(1|true|yes|on)$') {
    $noEngineFromEnv = $true
} elseif ($noEngineEnv -ne "" -and $noEngineEnv -notmatch '^(0|false|no|off)$') {
    Fail "Invalid CSGHUB_LITE_NO_ENGINE value: $noEngineEnv"
}
$noEngineRequested = $NoEngine -or $noEngineFromEnv
if ($EngineOnly -and $noEngineRequested) {
    Fail "-EngineOnly and -NoEngine cannot be used together"
}

if ($EngineOnly) {
    # Engine-only run: csghub-lite itself is already installed and is being
    # replaced by the caller, so only align the inference engine.
    Info "Aligning inference engine..."
    Install-LlamaServer
    exit 0
}

Info "Checking for existing installation..."
Check-Existing

Info "Installing csghub-lite..."
Install-CsghubLite

$autoInstall = if ($env:CSGHUB_LITE_AUTO_INSTALL_LLAMA_SERVER) { $env:CSGHUB_LITE_AUTO_INSTALL_LLAMA_SERVER } else { "1" }
if ($noEngineRequested) {
    Info "Skipping native inference engine installation (-NoEngine)."
} elseif ($autoInstall -eq "1") {
    Install-LlamaServer
}

Check-PythonOptional
if ($script:WasServerRunning) {
    Info "Restarting csghub-lite server after upgrade..."
} else {
    Info "Starting csghub-lite server..."
}
Start-CsghubLiteServer -BinaryPath (Join-Path $InstallDir "csghub-lite.exe")

Write-Host ""
Write-Host "Quick start:" -ForegroundColor White
if ($script:ServerStartStatus -eq "started" -or $script:ServerStartStatus -eq "running") {
    Write-Host "  csghub-lite run Qwen/Qwen3-0.6B-GGUF    # Run a model"
    Write-Host "  csghub-lite ps                          # List running models"
    Write-Host "  csghub-lite stop                        # Stop background server"
} else {
    Write-Host "  csghub-lite start                       # Start background server"
    Write-Host "  csghub-lite run Qwen/Qwen3-0.6B-GGUF    # Run a model"
    Write-Host "  csghub-lite ps                          # List running models"
}
Write-Host "  csghub-lite login                       # Set CSGHub token"
Write-Host "  csghub-lite --help                      # Show all commands"
Write-Host ""
Write-Host "Web UI:" -ForegroundColor White
if ($script:ServerStartStatus -eq "started" -or $script:ServerStartStatus -eq "running") {
    Write-Host "  Server is already running. Open " -NoNewline
} else {
    Write-Host "  Start the server and open " -NoNewline
}
Write-Host "http://localhost:11435" -ForegroundColor Cyan -NoNewline
Write-Host " in your browser."
Write-Host "  Dashboard, Marketplace, Library and Chat are all available."
Write-Host ""
Write-Host "Want more?" -ForegroundColor White
Write-Host "  Visit https://opencsg.com for advanced features,"
Write-Host "  enterprise solutions, and the full CSGHub platform."
Write-Host ""
