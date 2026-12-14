<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { Network, RotateCcw, Save } from 'lucide-vue-next'
import { daemon, type Config, type ConfigDocument, type Report } from './api'

defineProps<{running: boolean}>()
const emit = defineEmits<{ saved: [] }>()
const draft = ref<Config>()
const path = ref('pc.yaml')
const urls = ref('')
const ips = ref('')
const stun = ref('')
const busy = ref(false)
const error = ref('')
const message = ref('')
const report = ref<Report>()

function setDraft(config: Config) {
  draft.value = config
  urls.value = config.turntf.base_url.join('\n')
  ips.value = config.probe.fallback_lan_ips.join('\n')
  stun.value = config.p2p.stun.join('\n')
}
function lines(text: string) {
  return text.split(/[\n,]/).map(line => line.trim()).filter(Boolean)
}
function clear() {
  error.value = message.value = ''
  report.value = undefined
}
async function run(op: 'config' | 'save' | 'test') {
  busy.value = true
  clear()
  try {
    if (op === 'config') {
      const doc = await daemon<ConfigDocument>({op})
      path.value = doc.path
      setDraft(doc.config)
      if (!doc.exists) message.value = 'New configuration'
      else error.value = doc.validation_error || ''
    } else if (draft.value) {
      const config = draft.value
      config.turntf.base_url = lines(urls.value)
      config.probe.fallback_lan_ips = lines(ips.value)
      config.p2p.stun = lines(stun.value)
      if (op === 'test') {
        report.value = await daemon<Report>({op, config})
      } else {
        const saved = await daemon<{config: Config}>({op, config})
        if (saved.config) setDraft(saved.config)
        message.value = 'Saved. Changes apply on next start.'
        emit('saved')
      }
    }
  } catch (e) { error.value = String(e) }
  finally { busy.value = false }
}
onMounted(() => run('config'))
</script>

<template>
  <form @submit.prevent="run('save')" @input="clear">
    <div class="tools">
      <div class="row">
        <strong>pc.yaml</strong>
        <button type="button" title="Reload from disk" aria-label="Reload from disk" :disabled="busy" @click="run('config')"><RotateCcw /></button>
        <button type="button" class="push" :disabled="busy || !draft" @click="run('test')"><Network />Test connection</button>
        <button class="primary" :disabled="busy || !draft"><Save />Save</button>
      </div>
      <p class="muted">{{ path }}</p>
      <p v-if="busy" role="status">Working…</p>
      <p v-if="error || message" :class="error ? 'error' : 'success'" role="status">{{ error || message }}</p>
      <div v-if="report" class="report" role="status">
        <strong :class="report.ok ? 'success' : 'error'">{{ report.summary || (report.ok ? 'Connected' : 'Connection failed') }}</strong>
        <p v-for="e in report.endpoints" :key="e.url">{{ e.url }} · {{ e.error || e.status }} {{ e.latency_ms }} ms</p>
        <p v-for="p in report.lan_probes" :key="p.ip">{{ p.ip }}:{{ p.port }} · {{ p.error || `${p.latency_ms} ms` }}</p>
      </div>
    </div>
    <fieldset v-if="draft" :disabled="busy">
      <h3>Connection</h3>
      <label class="wide">Server URLs, one per line<textarea v-model="urls" rows="2" placeholder="https://turntf.example.com" /></label>
      <label>Login name<input v-model="draft.turntf.credentials.login_name" autocomplete="username"></label>
      <label>Password format<select v-model="draft.turntf.credentials.password.source"><option>plain</option><option>hashed</option></select></label>
      <label>Password<input type="password" v-model="draft.turntf.credentials.password.value" autocomplete="off"></label>
      <label>Login node ID<input inputmode="numeric" v-model.trim="draft.turntf.credentials.node_id"></label>
      <label>Login user ID<input inputmode="numeric" v-model.trim="draft.turntf.credentials.user_id"></label>
      <label>Remote rule<input v-model="draft.peer.remote_rule"></label>
      <label>Peer node ID<input inputmode="numeric" v-model.trim="draft.peer.server_user.node_id"></label>
      <label>Peer user ID<input inputmode="numeric" v-model.trim="draft.peer.server_user.user_id"></label>
      <h3>Audio</h3>
      <label class="row"><input type="checkbox" v-model="draft.audio.enabled">Enable audio</label>
      <label class="row"><input type="checkbox" v-model="draft.audio.switch_device">Automatic device switching</label>
      <label>Capture backend<select v-model="draft.audio.backend"><option v-for="b in ['auto','pulse','pipewire','wasapi','coreaudio','ffmpeg']" :key="b">{{ b }}</option></select></label>
      <label>Device<input v-model="draft.audio.device"></label>
      <label>Bitrate<input v-model="draft.audio.bitrate"></label>
      <label>Frame duration (ms)<select v-model="draft.audio.frame_duration_ms"><option v-for="n in [5,10,20,40,60]" :key="n" :value="n">{{ n }}</option></select></label>
      <label>Buffer frames<input type="number" v-model="draft.audio.buffer_frames"></label>
      <h3>Media</h3>
      <label class="row"><input type="checkbox" v-model="draft.media.enabled">Enable media control</label>
      <label>Media backend<select v-model="draft.media.backend"><option v-for="b in ['auto','mpris','smtc','media-control','applescript','none']" :key="b">{{ b }}</option></select></label>
      <label>Poll interval<input v-model="draft.media.poll_interval"></label>
      <h3>LAN routing</h3>
      <label class="wide">Fallback addresses, one per line<textarea v-model="ips" rows="2" /></label>
      <label>Probe interval<input v-model="draft.probe.interval"></label>
      <label>Probe timeout<input v-model="draft.probe.timeout"></label>
      <label>Direct RTT threshold<input v-model="draft.probe.direct_threshold_rtt"></label>
      <label>Success threshold<input type="number" v-model="draft.probe.up_success_count"></label>
      <label>Failure threshold<input type="number" v-model="draft.probe.down_fail_count"></label>
      <label>Audio port<input type="number" v-model="draft.probe.default_audio_port"></label>
      <label>Probe port<input type="number" v-model="draft.probe.default_probe_port"></label>
      <h3>Peer-to-peer routing</h3>
      <label class="row"><input type="checkbox" v-model="draft.p2p.enabled">Enable ICE / QUIC (WSS only)</label>
      <label class="wide">Trusted UDP STUN servers, one per line (up to 4)<textarea v-model="stun" rows="2" placeholder="stun:stun.example.com:3478" /></label>
      <h3>Advanced</h3>
      <label>Request timeout<input v-model="draft.turntf.request_timeout"></label>
      <label>Ping interval<input v-model="draft.turntf.ping_interval"></label>
      <label>Handshake timeout<input v-model="draft.peer.handshake_timeout"></label>
      <label>UDP idle timeout<input v-model="draft.peer.udp_idle_timeout"></label>
      <label>Local RTP port<input type="number" v-model="draft.audio.local_rtp_port"></label>
      <label>Local RTCP port<input type="number" v-model="draft.audio.local_rtcp_port"></label>
      <label>Relay UDP port<input type="number" v-model="draft.audio.relay_udp_port"></label>
      <label>FFmpeg path<input v-model="draft.audio.ffmpeg_path"></label>
      <label>SwitchAudioSource path<input v-model="draft.audio.switch_audio_source_path"></label>
      <label>media-control path<input v-model="draft.media.media_control_path"></label>
      <label>State directory<input :disabled="running" v-model="draft.daemon.state_dir"></label>
      <label>IPC socket<input :disabled="running" v-model="draft.daemon.socket_path"></label>
      <label>PID file<input :disabled="running" v-model="draft.daemon.pid_file"></label>
      <label>Log file<input :disabled="running" v-model="draft.daemon.log_file"></label>
    </fieldset>
  </form>
</template>
