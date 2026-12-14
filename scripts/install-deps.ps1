# Windows PowerShell 5.1+. Run as the desktop user; only setup needs UAC.
# This script can be embedded verbatim. No script path or external modules needed.
$ErrorActionPreference = 'Stop'

function Test-CableInstalled {
    # The PnP device survives endpoint renames and disabled microphones.
    $device = Get-CimInstance Win32_PnPEntity -Filter "PNPClass='MEDIA' AND Name='VB-Audio Virtual Cable' AND Present=TRUE"
    if (!$device) { return $false }
    if ($device.ConfigManagerErrorCode -eq 14) {
        Write-Warning 'VB-CABLE requires a restart.'
    } elseif ($device.ConfigManagerErrorCode -ne 0) {
        throw "VB-CABLE already exists but is unavailable (Device Manager code $($device.ConfigManagerErrorCode))."
    }
    return $true
}

if (Test-CableInstalled) {
    Write-Output 'VB-CABLE already installed.'
    return
}

if (-not ('SpeakerAudioDefaults' -as [type])) {
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;

public static class SpeakerAudioDefaults {
    // Unused methods preserve the native IUnknown vtable slot order.
    [ComImport, Guid("BCDE0395-E52F-467C-8E3D-C4579291692E")]
    class MMDeviceEnumerator {}
    [ComImport, Guid("A95664D2-9614-4F35-A746-DE8DB63617E6"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface IMMDeviceEnumerator {
        void EnumAudioEndpoints();
        [PreserveSig] int GetDefaultAudioEndpoint(int flow, int role, out IMMDevice device);
    }
    [ComImport, Guid("D666063F-1587-4E43-81F1-B948E807363F"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface IMMDevice {
        void Activate();
        void OpenPropertyStore();
        void GetId([MarshalAs(UnmanagedType.LPWStr)] out string id);
    }
    [ComImport, Guid("870AF99C-171D-4F9E-AF0D-E63DF40C2BC9")]
    class PolicyConfigClient {}
    [ComImport, Guid("F8679F50-850A-41CF-9C72-430F290290C8"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface IPolicyConfig {
        void GetMixFormat();
        void GetDeviceFormat();
        void ResetDeviceFormat();
        void SetDeviceFormat();
        void GetProcessingPeriod();
        void SetProcessingPeriod();
        void GetShareMode();
        void SetShareMode();
        void GetPropertyValue();
        void SetPropertyValue();
        void SetDefaultEndpoint([MarshalAs(UnmanagedType.LPWStr)] string id, int role);
    }

    public static string Read(int flow, int role) {
        var devices = (IMMDeviceEnumerator)new MMDeviceEnumerator();
        IMMDevice device = null;
        try {
            int hr = devices.GetDefaultAudioEndpoint(flow, role, out device);
            if (hr == unchecked((int)0x80070490)) return null; // No endpoint for this role.
            Marshal.ThrowExceptionForHR(hr);
            string id;
            device.GetId(out id);
            return id;
        } finally {
            if (device != null) Marshal.ReleaseComObject(device);
            Marshal.ReleaseComObject(devices);
        }
    }

    public static void Restore(string id, int role) {
        var policy = (IPolicyConfig)new PolicyConfigClient();
        try { policy.SetDefaultEndpoint(id, role); }
        finally { Marshal.ReleaseComObject(policy); }
    }
}
'@
}

function Restore-AudioDefaults($saved) {
    # PnP can change defaults again after setup exits. Require a stable readback
    # and keep restoring the other roles even if an endpoint is reconnecting.
    $stable = 0
    for ($attempt = 0; $attempt -lt 24; $attempt++) {
        $pending = foreach ($item in $saved) {
            try {
                if ([SpeakerAudioDefaults]::Read($item.Flow, $item.Role) -ne $item.Id) {
                    [SpeakerAudioDefaults]::Restore($item.Id, $item.Role)
                    $item.Id
                }
            } catch {
                "$($item.Id) role $($item.Role): $_"
            }
        }
        if ($pending) { $stable = 0 } else { $stable++ }
        if ($stable -ge 5) { return }
        Start-Sleep -Milliseconds 500
    }
    throw "Could not verify stable audio defaults. Check Windows Sound settings. $pending"
}

function Find-CablePackage {
    if (!(Get-Command winget.exe -CommandType Application -ErrorAction SilentlyContinue)) { return }
    # The proposed IDs in microsoft/winget-pkgs#111373 are not a published
    # contract. Use only an exact live ID whose manifest points to VB-Audio.
    $options = @('--source', 'winget', '--accept-source-agreements', '--disable-interactivity')
    try {
        $rows = & winget.exe search --name VB-CABLE @options 2>$null
        if ($LASTEXITCODE -ne 0) { return }
        foreach ($row in $rows) {
            if ($row -notmatch '\s((?:VB-?Audio(?:Software)?|VBurel)\.VB-?CABLE)\s') { continue }
            $package = $Matches[1]
            $info = & winget.exe show --id $package --exact @options 2>$null
            if ($LASTEXITCODE -eq 0 -and $info -match '(?:^|\s)https://download\.vb-audio\.com/Download_CABLE/VBCABLE_Driver_Pack\d+\.zip\s*$') {
                return $package
            }
        }
    } catch { Write-Warning "WinGet lookup failed: $_" }
}

function Install-OfficialCable {
    # Pass only this fixed worker across UAC, never a user-writable script or
    # extracted installer path. The parent retains the original user's defaults.
    $worker = {
        $ErrorActionPreference = 'Stop'
        $ProgressPreference = 'SilentlyContinue'
        $principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
        if (!$principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { exit 13 }
        $url = 'https://download.vb-audio.com/Download_CABLE/VBCABLE_Driver_Pack46.zip'
        $sha256 = 'bc44e8974191a5a2427d6c979e2dab08dbb09925f3f435dfa2f0ba3e45b6eb90'
        $dir = Join-Path $env:ProgramFiles ('turntf-vbcable-' + [guid]::NewGuid())
        New-Item -ItemType Directory -Path $dir | Out-Null
        try {
            [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
            $zip = Join-Path $dir 'driver.zip'
            Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $zip -TimeoutSec 120
            # Pin the entire archive, including the INF, catalog and drivers.
            if ((Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash -ne $sha256) { exit 10 }
            Expand-Archive -LiteralPath $zip -DestinationPath $dir
            $exe = if ([Environment]::Is64BitOperatingSystem) { 'VBCABLE_Setup_x64.exe' } else { 'VBCABLE_Setup.exe' }
            $setup = Join-Path $dir $exe
            $sig = Get-AuthenticodeSignature -LiteralPath $setup
            if ($sig.Status -ne 'Valid' -or $sig.SignerCertificate.GetNameInfo('SimpleName', $false) -ne 'BUREL VINCENT Entrepreneur individuel') {
                exit 11
            }
            $process = Start-Process -FilePath $setup -WorkingDirectory $dir -ArgumentList '-i', '-h' -Wait -PassThru
            if ($process.ExitCode -notin 0, 3010, 1641) { exit 12 }
        } finally {
            Remove-Item -LiteralPath $dir -Recurse -Force -ErrorAction SilentlyContinue
        }
    }
    $encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($worker.ToString()))
    $powershell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $child = Start-Process -FilePath $powershell -WorkingDirectory (Split-Path $powershell) `
        -Verb RunAs -WindowStyle Hidden -Wait -PassThru `
        -ArgumentList '-NoProfile', '-NonInteractive', '-EncodedCommand', $encoded
    switch ($child.ExitCode) {
        0 { return }
        10 { throw 'VB-CABLE archive SHA-256 mismatch.' }
        11 { throw 'Invalid VB-CABLE setup signature or unexpected publisher.' }
        12 { throw 'VB-CABLE setup failed.' }
        13 { throw 'VB-CABLE setup requires administrator privileges.' }
        default { throw "Elevated VB-CABLE download or installation failed (exit $($child.ExitCode))." }
    }
}

$package = Find-CablePackage
# Snapshot before either installer. Only a genuine missing endpoint may be
# skipped; any other Core Audio failure aborts before making changes.
$saved = foreach ($flow in 0, 1) { # render, capture
    foreach ($role in 0, 1, 2) { # console, multimedia, communications
        $id = [SpeakerAudioDefaults]::Read($flow, $role)
        if ($id) { [pscustomobject]@{ Flow = $flow; Role = $role; Id = $id } }
    }
}

if ($package) {
    try {
        & winget.exe install --id $package --exact --source winget --silent --disable-interactivity `
            --accept-source-agreements --accept-package-agreements
        if ($LASTEXITCODE -ne 0) { Write-Warning "WinGet exited with $LASTEXITCODE." }
    } catch {
        Write-Warning "WinGet failed: $_"
    } finally {
        Restore-AudioDefaults $saved
    }
}

# Recheck even on WinGet failure: the driver may already be registered.
if (!(Test-CableInstalled)) {
    try {
        Write-Output 'Installing VB-CABLE from VB-Audio. Approve the Windows elevation prompt.'
        Install-OfficialCable
    } finally {
        Restore-AudioDefaults $saved
    }
    if (!(Test-CableInstalled)) { throw 'VB-CABLE was not detected after setup. Restart Windows and check Device Manager.' }
}
Write-Output 'VB-CABLE installed. Restart Windows to finalize driver installation.'
