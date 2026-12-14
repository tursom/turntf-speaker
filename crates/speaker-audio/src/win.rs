use super::{device, AudioConfig, Pcm, Source, Switcher, RATE};
use anyhow::{Context, Result};
use std::{ffi::c_void, fs, path::Path};
use wasapi::{
    AudioCaptureClient, AudioClient, Device, DeviceEnumerator, Direction, Role, SampleType,
    StreamMode, WaveFormat,
};
use windows::{
    core::{IUnknown, IUnknown_Vtbl, Interface, GUID, HRESULT, PCWSTR},
    Win32::{
        Media::Audio::{eConsole, eMultimedia, ERole},
        System::Com::{CoCreateInstance, CLSCTX_ALL},
    },
};

pub const BACKENDS: &[&str] = &["wasapi"];
const CABLE: &str = "CABLE Input (VB-Audio Virtual Cable)";
const MEDIA_STATE: &str = "windows-multimedia-device.txt";

struct Apartment;
impl Drop for Apartment {
    fn drop(&mut self) {
        // Paired with the successful initialize_mta on this thread, after releasing COM objects.
        unsafe { wasapi::deinitialize() };
    }
}

pub struct Windows {
    devices: DeviceEnumerator,
    _apartment: Apartment,
}

pub fn devices(_: &AudioConfig) -> Result<Windows> {
    wasapi::initialize_mta().ok()?;
    let apartment = Apartment;
    Ok(Windows {
        devices: DeviceEnumerator::new()?,
        _apartment: apartment,
    })
}

// IPolicyConfig is not exported in the Windows SDK metadata. The Win7+ IID
// has ten methods between IUnknown and SetDefaultEndpoint (not the Vista ABI).
#[repr(transparent)]
#[derive(Clone)]
struct Policy(IUnknown);
#[repr(C)]
struct PolicyVtbl {
    base: IUnknown_Vtbl,
    unused: [usize; 10],
    set_default_endpoint: unsafe extern "system" fn(*mut c_void, PCWSTR, ERole) -> HRESULT,
}
unsafe impl Interface for Policy {
    type Vtable = PolicyVtbl;
    const IID: GUID = GUID::from_u128(0xf8679f50_850a_41cf_9c72_430f290290c8);
}
const POLICY_CLIENT: GUID = GUID::from_u128(0x870af99c_171d_4f9e_af0d_e63df40c2bc9);

impl Switcher for Windows {
    fn current(&self) -> Result<String> {
        Ok(self
            .devices
            .get_default_device(Direction::Render)?
            .get_friendlyname()?)
    }
    fn outputs(&self) -> Result<Vec<String>> {
        let list = self.devices.get_device_collection(Direction::Render)?;
        (0..list.get_nbr_devices()?)
            .map(|i| Ok(list.get_device_at_index(i)?.get_friendlyname()?))
            .collect()
    }
    fn set(&self, name: &str) -> Result<()> {
        self.set_role(name, eConsole)
    }
    // Multimedia and console may have different defaults. Journal them separately
    // and don't touch the communications device or microphone.
    fn ensure(&self, dir: &Path, name: &str) -> Result<()> {
        let previous = self.multimedia()?;
        if previous != name {
            device::save(&dir.join(MEDIA_STATE), &previous)?;
            self.set_role(name, eMultimedia)?;
        }
        Ok(())
    }
    fn cleanup(&self, dir: &Path, name: &str) -> Result<()> {
        let path = dir.join(MEDIA_STATE);
        if let Some(previous) = device::read(&path)? {
            if self.multimedia()? == name {
                let destination = if self.outputs()?.contains(&previous) {
                    previous
                } else {
                    self.current()?
                };
                self.set_role(&destination, eMultimedia)?;
            }
            fs::remove_file(path)?;
        }
        Ok(())
    }
}

impl Windows {
    fn multimedia(&self) -> Result<String> {
        Ok(self
            .devices
            .get_default_device_for_role(Direction::Render, Role::Multimedia)?
            .get_friendlyname()?)
    }
    fn set_role(&self, name: &str, role: ERole) -> Result<()> {
        let id = self
            .devices
            .get_device_collection(Direction::Render)?
            .get_device_with_name(name)?
            .get_id()?;
        let wide: Vec<_> = id.encode_utf16().chain(Some(0)).collect();
        // The COM object and nul-terminated endpoint ID both outlive the call.
        unsafe {
            let policy: Policy = CoCreateInstance(&POLICY_CLIENT, None, CLSCTX_ALL)?;
            (policy.vtable().set_default_endpoint)(policy.as_raw(), PCWSTR(wide.as_ptr()), role)
                .ok()?;
        }
        Ok(())
    }
}

pub fn recording_name(name: &str) -> String {
    if name.starts_with("CABLE Input") {
        name.replacen("CABLE Input", "CABLE Output", 1)
    } else {
        name.into()
    }
}

fn endpoint(cfg: &AudioConfig) -> Result<Device> {
    let devices = DeviceEnumerator::new()?;
    let name = cfg.device.trim();
    if !cfg.switch_device
        && (name.is_empty() || name.eq_ignore_ascii_case("default") || name == CABLE)
    {
        return Ok(devices.get_default_device(Direction::Render)?);
    }
    // Prefer the recording side of VB-Cable. If it is disabled, loop back the render endpoint.
    if name.starts_with("CABLE Input") {
        if let Ok(rec) = devices
            .get_device_collection(Direction::Capture)?
            .get_device_with_name(&recording_name(name))
        {
            return Ok(rec);
        }
    }
    if let Ok(device) = devices
        .get_device_collection(Direction::Render)?
        .get_device_with_name(name)
    {
        return Ok(device);
    }
    devices
        .get_device_collection(Direction::Capture)?
        .get_device_with_name(name)
        .with_context(|| format!("WASAPI endpoint {name}"))
}

struct Wasapi {
    capture: AudioCaptureClient,
    client: AudioClient,
    bytes: Vec<u8>,
}

pub fn open(cfg: &AudioConfig) -> Result<Box<dyn Source>> {
    let device = endpoint(cfg)?;
    let mut client = device.get_iaudioclient()?;
    let format = WaveFormat::new(32, 32, SampleType::Float, RATE as usize, 2, None);
    // Capture on a render endpoint sets AUDCLNT_STREAMFLAGS_LOOPBACK in wasapi.
    client.initialize_client(
        &format,
        Direction::Capture,
        StreamMode::PollingShared {
            autoconvert: true,
            buffer_duration_hns: 1_000_000,
        },
        None,
    )?;
    let capture = client.get_audiocaptureclient()?;
    let bytes = vec![0; client.get_buffer_size()? as usize * 8];
    client.start_stream()?;
    Ok(Box::new(Wasapi {
        capture,
        client,
        bytes,
    }))
}

impl Source for Wasapi {
    fn poll(&mut self, pcm: &mut Pcm) -> Result<()> {
        while self.capture.get_next_packet_size()?.unwrap_or(0) > 0 {
            let (frames, _) = self.capture.read_from_device(&mut self.bytes)?;
            if frames == 0 {
                break;
            }
            pcm.bytes(&self.bytes[..frames as usize * 8]);
        }
        Ok(())
    }
}
impl Drop for Wasapi {
    fn drop(&mut self) {
        let _ = self.client.stop_stream();
    }
}
