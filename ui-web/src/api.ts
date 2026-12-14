import { invoke } from '@tauri-apps/api/core'

interface Action {
  id: string
  label: string
  kind: 'button' | 'choice'
  param?: string
  options?: string[]
  current?: string
}

export interface Module {
  id: string
  display_name: string
  enabled: boolean
  state: string
  summary: string
  last_error?: string
  actions?: Action[]
  details?: {
    router?: {
      mode: string
      target?: string
      last_rtt_ms?: number
      direct_packets?: number
      p2p_packets?: number
      p2p_state?: string
      relay_packets?: number
      dropped_packets?: number
      candidates?: {ip: string; last_rtt_ms?: number; last_error?: string}[]
    }
    active_backend?: string
    backend?: string
    bitrate?: string
    virtual_device?: string
    state?: { title: string; artist: string; playback_state: string; app: string }
  }
}

export interface Snapshot {
  running: boolean
  uptime_sec?: number
  turntf?: { connected: boolean; base_url: string; last_error?: string }
  modules?: Module[]
  logs?: { timestamp: string; message: string }[]
}

export interface Config {
  audio: { enabled: boolean; switch_device: boolean; backend: string; device: string; bitrate: string;
    frame_duration_ms: number; buffer_frames: number; local_rtp_port: number; local_rtcp_port: number;
    relay_udp_port: number; ffmpeg_path?: string; switch_audio_source_path?: string }
  media: { enabled: boolean; backend: string; poll_interval: string; media_control_path?: string }
  p2p: { enabled: boolean; stun: string[] }
  probe: { interval: string; timeout: string; direct_threshold_rtt: string; up_success_count: number;
    down_fail_count: number; fallback_lan_ips: string[]; default_audio_port: number; default_probe_port: number }
  turntf: { base_url: string[]; request_timeout: string; ping_interval: string;
    credentials: { login_name: string; node_id: string; user_id: string; password: {source: string; value: string} } }
  peer: { server_user: {node_id: string; user_id: string}; remote_rule: string; handshake_timeout: string; udp_idle_timeout: string }
  daemon: { state_dir?: string; socket_path?: string; pid_file?: string; log_file?: string }
}

export interface ConfigDocument {
  exists: boolean
  path: string
  validation_error?: string
  config: Config
}

interface Result { ok: boolean; latency_ms?: number; error?: string }
export interface Report {
  ok: boolean
  summary: string
  endpoints?: (Result & {url: string; status: string})[]
  lan_probes?: (Result & {ip: string; port: number})[]
}

export type Command = {op: 'toggle' | 'stop'} | {op: 'module'; id: string; enabled: boolean}
  | {op: 'action'; id: string; action: string; mode?: string}

type Request = Command | {op: 'status' | 'config' | 'doctor'} | {op: 'save' | 'test'; config: Config}

export function daemon<T>(request: Request) {
  return invoke<T>('daemon', { request })
}
