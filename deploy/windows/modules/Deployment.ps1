function Get-Sub2ApiLatestVersion {
    param([Parameter(Mandatory = $true)]$Context)

    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    $request = @{ TimeoutSec = 8; ErrorAction = 'Stop'; UserAgent = 'Sub2API-Windows-Deploy' }
    try {
        $release = Invoke-RestMethod -Uri $Context.ReleaseApiUrl @request
        if ($release.tag_name -match '^v?\d+\.\d+\.\d+$') {
            return $release.tag_name
        }
    } catch {
        # A mirror can still provide the published version tags.
    }

    Write-Sub2ApiMessage -Level Warning -Message 'GitHub Releases unavailable. Checking Sub2API mirror tags.'
    foreach ($mirror in $Context.ImageMirrorRepositories) {
        $registry, $repository = $mirror -split '/', 2
        try {
            $result = Invoke-RestMethod -Uri "https://$registry/v2/$repository/tags/list" @request
            $version = $result.tags | Where-Object { $_ -match '^\d+\.\d+\.\d+$' } |
                Sort-Object { [version]$_ } -Descending | Select-Object -First 1
            if ($version) {
                Write-Sub2ApiMessage -Level Info -Message "Found Sub2API v$version on $registry."
                return "v$version"
            }
        } catch {
            Write-Sub2ApiMessage -Level Warning -Message "Could not read Sub2API version tags from $registry."
        }
    }
    throw 'No release source returned a valid Sub2API version.'
}

function Get-Sub2ApiImageForVersion {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [Parameter(Mandatory = $true)][string]$Version
    )

    return "$($Context.ImageRepository):$($Version.TrimStart('v'))"
}

function Test-Sub2ApiVersionedImage {
    param(
        [Parameter(Mandatory = $true)][string]$Image,
        [Parameter(Mandatory = $true)][string]$Version
    )

    if (-not (Test-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'inspect', $Image))) {
        return $false
    }
    $json = Invoke-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'inspect', $Image) -CaptureOutput -Quiet
    $inspect = @($json | ConvertFrom-Json)[0]
    $labels = $inspect.Config.Labels
    if (-not $labels -or -not $labels.PSObject.Properties['org.opencontainers.image.version']) {
        return $false
    }
    $imageVersion = [string]$labels.'org.opencontainers.image.version'
    return Test-Sub2ApiVersionEqual -Left $imageVersion -Right $Version
}

function Invoke-Sub2ApiTimedImagePull {
    param(
        [Parameter(Mandatory = $true)][string]$Image,
        [int]$TimeoutSeconds = 180
    )

    $docker = (Get-Command 'docker' -ErrorAction Stop).Source
    $stdoutFile = Join-Path ([System.IO.Path]::GetTempPath()) "sub2api-pull-$([guid]::NewGuid()).out"
    $stderrFile = Join-Path ([System.IO.Path]::GetTempPath()) "sub2api-pull-$([guid]::NewGuid()).err"
    $process = $null

    try {
        Write-Sub2ApiMessage -Level Info -Message "Downloading $Image (timeout: ${TimeoutSeconds}s)."
        $process = Start-Process -FilePath $docker -ArgumentList @('pull', $Image) -WindowStyle Hidden -PassThru `
            -RedirectStandardOutput $stdoutFile -RedirectStandardError $stderrFile
        # Windows PowerShell needs the handle cached before exit to read ExitCode.
        $null = $process.Handle
        $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
        $nextNotice = (Get-Date).AddSeconds(15)
        $timedOut = $false

        while (-not $process.HasExited) {
            if ((Get-Date) -ge $deadline) {
                Stop-Process -Id $process.Id -Force -ErrorAction SilentlyContinue
                $timedOut = $true
                break
            }

            if ((Get-Date) -ge $nextNotice) {
                Write-Sub2ApiMessage -Level Info -Message "Still waiting for Docker to download $Image..."
                $nextNotice = (Get-Date).AddSeconds(15)
            }

            Start-Sleep -Seconds 1
            $process.Refresh()
        }
        $process.WaitForExit()

        $output = @()
        if (Test-Path -LiteralPath $stdoutFile) {
            $output += Get-Content -LiteralPath $stdoutFile -ErrorAction SilentlyContinue
        }
        if (Test-Path -LiteralPath $stderrFile) {
            $output += Get-Content -LiteralPath $stderrFile -ErrorAction SilentlyContinue
        }
        $allDetails = ($output -join [Environment]::NewLine).Trim()
        $details = (($output | Select-Object -Last 20) -join [Environment]::NewLine).Trim()
        $details = $details -replace '(?i)https?://[^\s"]+', '[registry URL]'
        $imageReady = Test-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'inspect', $Image)
        $pullReportedSuccess = $allDetails -match '(?im)(?:^|\r?\n)\s*Status:\s+(Downloaded newer image|Image is up to date)'

        if ($imageReady -and $pullReportedSuccess) {
            if ($timedOut) {
                Write-Sub2ApiMessage -Level Warning -Message "Docker pull exceeded $TimeoutSeconds seconds, but $Image is present locally with a successful pull status; continuing."
            } elseif ($process.ExitCode -ne 0) {
                Write-Sub2ApiMessage -Level Warning -Message "Docker pull returned code $($process.ExitCode), but $Image is present locally with a successful pull status; continuing."
            } else {
                Write-Sub2ApiMessage -Level Success -Message "Downloaded $Image."
            }
            return [pscustomobject]@{ Succeeded = $true; Details = $details }
        }

        if ($timedOut) {
            $timeoutDetails = "Docker pull timed out after $TimeoutSeconds seconds."
            if (-not [string]::IsNullOrWhiteSpace($details)) {
                $timeoutDetails = "$timeoutDetails $details"
            }
            Write-Sub2ApiMessage -Level Warning -Message $timeoutDetails
            return [pscustomobject]@{ Succeeded = $false; Details = $timeoutDetails }
        }

        if ($process.ExitCode -ne 0) {
            if ([string]::IsNullOrWhiteSpace($details)) {
                $details = "Docker pull exited with code $($process.ExitCode)."
            }
            $message = "Docker pull failed for ${Image}: $details"
            Write-Sub2ApiMessage -Level Warning -Message $message
            return [pscustomobject]@{ Succeeded = $false; Details = $details }
        }

        Write-Sub2ApiMessage -Level Success -Message "Downloaded $Image."
        return [pscustomobject]@{ Succeeded = $true; Details = $details }
    } catch {
        $details = $_.Exception.Message
        Write-Sub2ApiMessage -Level Warning -Message "Docker pull could not be started for ${Image}: $details"
        return [pscustomobject]@{ Succeeded = $false; Details = $details }
    } finally {
        if ($null -ne $process -and -not $process.HasExited) {
            Stop-Process -Id $process.Id -Force -ErrorAction SilentlyContinue
        }
        foreach ($path in @($stdoutFile, $stderrFile)) {
            if (Test-Path -LiteralPath $path) {
                Remove-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
            }
        }
    }
}

function Ensure-Sub2ApiDependencyImages {
    $dependencies = @(
        [pscustomobject]@{
            Name = 'PostgreSQL'
            Official = 'postgres:18-alpine'
            Mirror = 'docker.m.daocloud.io/library/postgres:18-alpine'
        },
        [pscustomobject]@{
            Name = 'Redis'
            Official = 'redis:8-alpine'
            Mirror = 'docker.m.daocloud.io/library/redis:8-alpine'
        }
    )

    foreach ($dependency in $dependencies) {
        if (Test-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'inspect', $dependency.Official)) {
            Write-Sub2ApiMessage -Level Success -Message "Using local $($dependency.Name) image $($dependency.Official)"
            continue
        }

        $officialPull = Invoke-Sub2ApiTimedImagePull -Image $dependency.Official
        if ($officialPull.Succeeded) {
            continue
        }

        Write-Sub2ApiMessage -Level Warning -Message "Docker Hub was unavailable. Trying the DaoCloud accelerator: $($dependency.Mirror)"
        if (Test-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'inspect', $dependency.Mirror)) {
            $mirrorPull = [pscustomobject]@{ Succeeded = $true; Details = 'Using the local accelerator image.' }
        } else {
            $mirrorPull = Invoke-Sub2ApiTimedImagePull -Image $dependency.Mirror
        }
        if (-not $mirrorPull.Succeeded) {
            throw "$($dependency.Name) could not be downloaded. Docker Hub: $($officialPull.Details) DaoCloud: $($mirrorPull.Details) The deployment was not changed."
        }

        Invoke-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'tag', $dependency.Mirror, $dependency.Official) -Quiet
        Write-Sub2ApiMessage -Level Success -Message "Prepared $($dependency.Official) from the DaoCloud accelerator."
    }
}

function Ensure-Sub2ApiImage {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [Parameter(Mandatory = $true)][string]$Version
    )

    $image = Get-Sub2ApiImageForVersion -Context $Context -Version $Version
    $mirrors = @(foreach ($repository in $Context.ImageMirrorRepositories) {
        "${repository}:$($Version.TrimStart('v'))"
    })

    $source = $null
    foreach ($candidate in @($image) + $mirrors) {
        if (Test-Sub2ApiVersionedImage -Image $candidate -Version $Version) {
            $source = $candidate
            break
        }
    }

    if (-not $source) {
        foreach ($candidate in $mirrors + $image) {
            $pull = Invoke-Sub2ApiTimedImagePull -Image $candidate
            if (-not $pull.Succeeded) {
                continue
            }
            if (Test-Sub2ApiVersionedImage -Image $candidate -Version $Version) {
                $source = $candidate
                break
            }
            Write-Sub2ApiMessage -Level Warning -Message "Skipping $candidate because its version could not be verified."
        }
    }

    if (-not $source) {
        throw "All image sources failed for $image. The current deployment was not changed."
    }
    if ($source -ne $image) {
        Invoke-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'tag', $source, $image) -Quiet
    }
    Write-Sub2ApiMessage -Level Success -Message "Using verified Sub2API image $source"
    return $image
}

function Get-Sub2ApiCurrentVersion {
    param([Parameter(Mandatory = $true)]$Context)

    try {
        $output = Invoke-Sub2ApiCompose -Context $Context -Arguments @('exec', '-T', 'sub2api', '/app/sub2api', '--version') -CaptureOutput -Quiet
        $version = Get-Sub2ApiVersionFromText -Text $output
        if (-not [string]::IsNullOrWhiteSpace($version)) {
            return $version
        }
    } catch {
        # Fall back to deployment state when the container is stopped.
    }

    if (Test-Path -LiteralPath $Context.StateFile) {
        $state = Read-Sub2ApiJsonFile -Path $Context.StateFile
        if ($null -ne $state.Version) {
            return [string]$state.Version
        }
    }

    return 'unknown'
}

function Write-Sub2ApiDeploymentState {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [Parameter(Mandatory = $true)][string]$Version,
        [Parameter(Mandatory = $true)][string]$Image
    )

    Write-Sub2ApiJsonFile -Path $Context.StateFile -Value ([ordered]@{
        FormatVersion = 1
        Version = $Version
        Image = $Image
        UpdatedAt = (Get-Date).ToString('o')
    })
}

function Initialize-Sub2ApiEnvironmentFile {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [Parameter(Mandatory = $true)][string]$Image
    )

    $temporary = "$($Context.EnvFile).new"
    try {
        Copy-Item -LiteralPath (Join-Path $Context.RuntimeRoot '.env.example') -Destination $temporary -Force
        Set-Sub2ApiEnvValue -Path $temporary -Name 'SERVER_PORT' -Value '18080'
        Set-Sub2ApiEnvValue -Path $temporary -Name 'JWT_SECRET' -Value (Get-Sub2ApiRandomHex)
        Set-Sub2ApiEnvValue -Path $temporary -Name 'TOTP_ENCRYPTION_KEY' -Value (Get-Sub2ApiRandomHex)
        Set-Sub2ApiEnvValue -Path $temporary -Name 'POSTGRES_PASSWORD' -Value (Get-Sub2ApiRandomHex)
        Set-Sub2ApiEnvValue -Path $temporary -Name 'ADMIN_EMAIL' -Value 'admin@sub2api.local'
        Set-Sub2ApiEnvValue -Path $temporary -Name 'ADMIN_PASSWORD' -Value 'admin123456'
        Set-Sub2ApiEnvValue -Path $temporary -Name 'SUB2API_IMAGE' -Value $Image
        Move-Item -LiteralPath $temporary -Destination $Context.EnvFile -Force
    } finally {
        if (Test-Path -LiteralPath $temporary) {
            Remove-Item -LiteralPath $temporary -Force
        }
    }
}

function Sync-Sub2ApiPolicyGatewayAssets {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [switch]$CodeOnly
    )

    $sourceRoot = $Context.PolicyGatewaySourceRoot
    $runtimeRoot = $Context.PolicyGatewayRuntimeRoot
    $overrideSource = Join-Path $Context.ManagerRoot 'docker-compose.policy-gateway.yml'
    if (-not (Test-Path -LiteralPath $sourceRoot -PathType Container) -or
        -not (Test-Path -LiteralPath $overrideSource -PathType Leaf)) {
        throw 'The policy gateway deployment assets are missing from the manager directory.'
    }

    $gatewayFiles = @('Dockerfile', 'go.mod', 'go.sum', 'main.go', 'records.go', 'preview.go')
    foreach ($name in $gatewayFiles) {
        if (-not (Test-Path -LiteralPath (Join-Path $sourceRoot $name) -PathType Leaf)) {
            throw "The policy gateway deployment asset is missing: $name"
        }
    }

    $configChanged = $false
    if (-not $CodeOnly) {
        $sourceConfig = Join-Path $sourceRoot 'config.json'
        if (-not (Test-Path -LiteralPath $sourceConfig -PathType Leaf)) {
            throw "The policy gateway configuration is missing: $sourceConfig"
        }
        [void](Test-Sub2ApiPolicyGatewayEnabled -Context $Context -ConfigFile $sourceConfig)
        $configChanged = -not (Test-Path -LiteralPath $Context.PolicyGatewayConfigFile -PathType Leaf) -or
            (Get-FileHash -LiteralPath $sourceConfig).Hash -ne (Get-FileHash -LiteralPath $Context.PolicyGatewayConfigFile).Hash
    }
    New-Item -ItemType Directory -Force -Path $runtimeRoot | Out-Null
    foreach ($name in $gatewayFiles) {
        Copy-Item -LiteralPath (Join-Path $sourceRoot $name) -Destination (Join-Path $runtimeRoot $name) -Force
    }
    if ($configChanged) {
        Copy-Item -LiteralPath $sourceConfig -Destination $Context.PolicyGatewayConfigFile -Force
    }
    if (-not $CodeOnly -or -not (Test-Path -LiteralPath $Context.PolicyGatewayOverrideFile -PathType Leaf)) {
        Copy-Item -LiteralPath $overrideSource -Destination $Context.PolicyGatewayOverrideFile -Force
    }
    return $configChanged
}

function Remove-Sub2ApiPolicyGatewayContainer {
    if (Test-Sub2ApiNative -FilePath 'docker' -ArgumentList @('container', 'inspect', 'sub2api-policy-gateway')) {
        Invoke-Sub2ApiNative -FilePath 'docker' -ArgumentList @('rm', '--force', 'sub2api-policy-gateway') -Quiet
    }
}

function Start-Sub2ApiComposeServices {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [switch]$ApplicationOnly,
        [switch]$RecreatePolicy,
        [switch]$Quiet
    )

    $arguments = @('up', '-d')
    if (Test-Sub2ApiPolicyGatewayEnabled -Context $Context) {
        $arguments += '--build'
        if ($RecreatePolicy) {
            $arguments += '--force-recreate'
        }
        $arguments += 'policy-gateway'
    } else {
        Remove-Sub2ApiPolicyGatewayContainer
        if ($ApplicationOnly) {
            $arguments += 'sub2api'
        }
    }
    Invoke-Sub2ApiCompose -Context $Context -Arguments $arguments -Quiet:$Quiet
    Wait-Sub2ApiHealthy
    Wait-Sub2ApiPolicyGatewayHealthy -Context $Context
}

function Initialize-Sub2ApiDeployment {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [Parameter(Mandatory = $true)][string]$Version
    )

    if (Test-Sub2ApiDeploymentExists -Context $Context) {
        throw 'A Sub2API deployment already exists. Refusing to overwrite it.'
    }

    $image = Get-Sub2ApiImageForVersion -Context $Context -Version $Version
    $deploymentVersion = $Version
    if (Test-Path -LiteralPath $Context.EnvFile -PathType Leaf) {
        $existingImage = Get-Sub2ApiEnvValue -Path $Context.EnvFile -Name 'SUB2API_IMAGE'
        if (-not [string]::IsNullOrWhiteSpace($existingImage)) {
            $image = $existingImage
            $existingVersion = Get-Sub2ApiVersionFromText -Text $existingImage
            if (-not [string]::IsNullOrWhiteSpace($existingVersion)) {
                $deploymentVersion = $existingVersion
                if ($existingImage -match '^weishaw/sub2api:' -and (Test-Sub2ApiVersionEqual -Left $existingVersion -Right $Version)) {
                    $image = Get-Sub2ApiImageForVersion -Context $Context -Version $existingVersion
                }
            }
        }
    }

    New-Item -ItemType Directory -Force -Path $Context.RuntimeRoot, $Context.BackupRoot, $Context.LogRoot | Out-Null
    $policyConfigChanged = Sync-Sub2ApiPolicyGatewayAssets -Context $Context
    $persistentDataExists = $false
    foreach ($directory in @('data', 'postgres_data', 'redis_data')) {
        $path = Join-Path $Context.RuntimeRoot $directory
        New-Item -ItemType Directory -Force -Path $path | Out-Null
        if ($null -ne (Get-ChildItem -LiteralPath $path -Force | Select-Object -First 1)) {
            $persistentDataExists = $true
        }
    }

    Write-Sub2ApiMessage -Level Info -Message 'Preparing the Docker Compose configuration.'
    if (-not (Test-Path -LiteralPath $Context.ComposeFile -PathType Leaf)) {
        Invoke-Sub2ApiDownload -Url $Context.ComposeTemplateUrl -Destination $Context.ComposeFile
    }
    if (-not (Test-Path -LiteralPath $Context.ComposeOverrideFile -PathType Leaf)) {
        Copy-Item -LiteralPath (Join-Path $Context.ManagerRoot 'docker-compose.windows.yml') -Destination $Context.ComposeOverrideFile -Force
    }
    if (-not (Test-Path -LiteralPath $Context.EnvFile -PathType Leaf)) {
        if ($persistentDataExists) {
            throw 'Persistent data exists but .env is missing. Restore the original .env or a deployment backup; data was not overwritten.'
        }
        Invoke-Sub2ApiDownload -Url $Context.EnvTemplateUrl -Destination (Join-Path $Context.RuntimeRoot '.env.example')
        Initialize-Sub2ApiEnvironmentFile -Context $Context -Image $image
    } else {
        Set-Sub2ApiEnvValue -Path $Context.EnvFile -Name 'SUB2API_IMAGE' -Value $image
    }
    Grant-Sub2ApiRuntimeAccess -Path $Context.RuntimeRoot

    try {
        $image = Ensure-Sub2ApiImage -Context $Context -Version $deploymentVersion
        Ensure-Sub2ApiDependencyImages
        Set-Sub2ApiEnvValue -Path $Context.EnvFile -Name 'SUB2API_IMAGE' -Value $image
        Start-Sub2ApiComposeServices -Context $Context -RecreatePolicy:$policyConfigChanged
        Write-Sub2ApiDeploymentState -Context $Context -Version $deploymentVersion -Image $image
    } catch {
        Write-Sub2ApiMessage -Level Error -Message 'Initial deployment failed. Runtime files were kept for diagnosis.'
        throw
    }
}

function Start-Sub2ApiDeployment {
    param([Parameter(Mandatory = $true)]$Context)

    $image = Get-Sub2ApiEnvValue -Path $Context.EnvFile -Name 'SUB2API_IMAGE'
    if ([string]::IsNullOrWhiteSpace($image)) {
        throw 'SUB2API_IMAGE is missing from the deployment .env file.'
    }

    $policyConfigChanged = Sync-Sub2ApiPolicyGatewayAssets -Context $Context

    $version = Get-Sub2ApiVersionFromText -Text $image
    if (-not [string]::IsNullOrWhiteSpace($version)) {
        $image = Ensure-Sub2ApiImage -Context $Context -Version $version
        Set-Sub2ApiEnvValue -Path $Context.EnvFile -Name 'SUB2API_IMAGE' -Value $image
    } elseif (-not (Test-Sub2ApiNative -FilePath 'docker' -ArgumentList @('image', 'inspect', $image))) {
        throw "The configured Sub2API image is not available locally and its version cannot be determined: $image"
    }

    Ensure-Sub2ApiDependencyImages
    Start-Sub2ApiComposeServices -Context $Context -RecreatePolicy:$policyConfigChanged
}

function Update-Sub2ApiDeployment {
    param(
        [Parameter(Mandatory = $true)]$Context,
        [Parameter(Mandatory = $true)][string]$CurrentVersion,
        [Parameter(Mandatory = $true)][string]$TargetVersion
    )

    if (-not (Test-Sub2ApiUpgradeAvailable -Current $CurrentVersion -Target $TargetVersion)) {
        Write-Sub2ApiMessage -Level Success -Message 'Sub2API is already up to date.'
        return
    }

    $targetImage = Get-Sub2ApiImageForVersion -Context $Context -Version $TargetVersion
    Write-Sub2ApiMessage -Level Info -Message 'Preparing the target image before the backup to minimize downtime.'
    $targetImage = Ensure-Sub2ApiImage -Context $Context -Version $TargetVersion
    $backup = New-Sub2ApiDeploymentBackup -Context $Context -Reason 'upgrade' -Version $CurrentVersion

    try {
        $policyConfigChanged = Sync-Sub2ApiPolicyGatewayAssets -Context $Context
        Set-Sub2ApiEnvValue -Path $Context.EnvFile -Name 'SUB2API_IMAGE' -Value $targetImage
        Start-Sub2ApiComposeServices -Context $Context -ApplicationOnly -RecreatePolicy:$policyConfigChanged
        Write-Sub2ApiDeploymentState -Context $Context -Version $TargetVersion -Image $targetImage
        Write-Sub2ApiMessage -Level Success -Message "Sub2API upgraded from $CurrentVersion to $TargetVersion."
        Remove-Sub2ApiOldBackups -Context $Context -ProtectedIds @($backup.Id)
    } catch {
        Write-Sub2ApiMessage -Level Error -Message 'Upgrade failed. Restoring the backup created before the upgrade.'
        Restore-Sub2ApiDeploymentBackup -Context $Context -Backup $backup
        throw
    }
}
