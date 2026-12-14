<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { invoke, isTauri } from '@tauri-apps/api/core'
import { listen } from '@tauri-apps/api/event'
import { getCurrentWindow } from '@tauri-apps/api/window'
import { Activity, AudioLines, ChevronRight, Download, FileText, LogOut, Play, Settings2, Square, Stethoscope, X } from 'lucide-vue-next'
import { daemon, type Command, type Snapshot } from './api'
import ModuleCard from './ModuleCard.vue'
import Settings from './Settings.vue'

const native = isTauri()
const compact = native && getCurrentWindow().label === 'panel'
const tabs = { Monitor: Activity, Logs: FileText, Settings: Settings2 }
const tab = ref<keyof typeof tabs>('Monitor')
const snapshot = ref<Snapshot>()
const running = computed(() => !!snapshot.value?.running)
const router = computed(() => snapshot.value?.modules?.find(m => m.id === 'audio' && m.enabled)?.details?.router)
const logs = computed(() => [...(snapshot.value?.logs ?? [])].reverse())
const state = computed(() => !snapshot.value ? 'Unavailable' : !running.value ? 'Stopped' : snapshot.value.turntf?.connected ? 'Connected' : 'Connecting')
const uptime = computed(() => {
  const s = snapshot.value?.uptime_sec ?? 0
  return [Math.floor(s / 3600), Math.floor(s / 60) % 60, s % 60].map(n => String(n).padStart(2, '0')).join(':')
})
const busy = ref(false)
const error = ref('')
const statusError = ref('')
const diagnostics = ref('')
const driver = ref<HTMLDialogElement>()
const driverMessage = ref('')
const installing = ref(false)
let polling = false
async function refresh() {
  if (polling || document.hidden || !native) return
  polling = true
  try {
    snapshot.value = await daemon<Snapshot>({ op: 'status' })
    statusError.value = ''
  } catch (e) {
    statusError.value = String(e)
    snapshot.value = undefined
  } finally {
    polling = false
  }
}
async function command(request: Command) {
  busy.value = true
  error.value = ''
  try {
    await daemon(request)
    await refresh()
  } catch (e) { error.value = String(e) }
  finally { busy.value = false }
}
async function doctor() {
  busy.value = true
  try {
    const report = await daemon<unknown>({ op: 'doctor' })
    diagnostics.value = typeof report === 'string' ? report : JSON.stringify(report, null, 2)
  } catch (e) { diagnostics.value = String(e) }
  finally { busy.value = false }
}
async function checkDriver() {
  try {
    if (await invoke<boolean>('missing_driver')) driver.value?.showModal()
  } catch (e) { error.value = String(e) }
}
async function install() {
  installing.value = true
  driverMessage.value = ''
  try {
    await invoke('install_driver')
    if (await invoke<boolean>('missing_driver')) driverMessage.value = 'VB-Cable is not yet available. Windows may need a restart.'
    else driver.value?.close()
  } catch (e) { driverMessage.value = String(e) }
  finally { installing.value = false }
}
let timer: number
onMounted(() => {
  if (!native) {
    statusError.value = 'Open Turntf Speaker on the desktop to connect to the local daemon.'
    return
  }
  if (!compact) {
    void listen<string>('shutdown-error', event => { error.value = event.payload })
    void checkDriver()
  }
  void refresh()
  timer = window.setInterval(refresh, 1500)
  window.addEventListener('focus', refresh)
})
onUnmounted(() => {
  window.clearInterval(timer)
  window.removeEventListener('focus', refresh)
})
</script>

<template>
  <div class="shell" :class="{compact}">
    <header class="row">
      <span class="logo"><AudioLines /></span><h1>Turntf Speaker</h1>
      <span class="push row muted"><i :class="state.toLowerCase()"></i>{{ state }}</span>
      <button class="plain" title="Stop and quit" aria-label="Stop and quit" :disabled="!native" @click="invoke('quit')"><LogOut /></button>
    </header>
    <nav v-if="!compact" class="row">
      <button v-for="(icon, name) in tabs" :key="name" :class="{active: tab === name}" @click="tab = name">
        <component :is="icon" />{{ name }}
      </button>
    </nav>
    <p v-if="error || statusError" class="banner error row" role="alert">{{ error || statusError }}
      <button v-if="error" class="plain push" title="Dismiss" @click="error = ''"><X /></button>
    </p>
    <main v-if="tab === 'Monitor'">
      <section class="telemetry row">
        <div><small>Route</small><strong>{{ router?.mode?.toUpperCase() || 'Idle' }}</strong></div>
        <div><small>RTT</small><strong>{{ router?.last_rtt_ms == null ? '–' : `${router.last_rtt_ms} ms` }}</strong></div>
        <div v-if="!compact"><small>Uptime</small><strong>{{ uptime }}</strong></div>
        <button class="push" :class="running ? 'stop' : 'primary'" :disabled="busy || !native || !snapshot"
          @click="command({op: running ? 'stop' : 'toggle'})">
          <component :is="running ? Square : Play" />{{ running ? 'Stop' : 'Start' }}
        </button>
      </section>
      <p v-if="snapshot?.turntf?.last_error" class="error">{{ snapshot.turntf.last_error }}</p>
      <p v-else-if="running && !compact" class="muted">{{ [snapshot?.turntf?.base_url, router?.target].filter(Boolean).join('  /  ') }}</p>
      <div class="modules">
        <ModuleCard v-for="item in snapshot?.modules" :key="item.id" :item="item" :busy="busy" :compact="compact" @command="command" />
      </div>
      <div v-if="!snapshot?.modules?.length" class="empty">
        <AudioLines />
        <h2>{{ running ? 'Waiting for modules' : snapshot ? 'Streaming stopped' : 'No connection' }}</h2>
        <button v-if="!compact" @click="tab = 'Settings'"><Settings2 />Connection settings</button>
      </div>
    </main>
    <main v-else-if="tab === 'Logs'">
      <div class="row"><h2>Live logs</h2><button class="push" :disabled="busy || !native" @click="doctor"><Stethoscope />Diagnostics</button></div>
      <pre v-if="diagnostics">{{ diagnostics }}</pre>
      <p v-if="!logs.length" class="muted">No recent entries.</p>
      <div class="log" v-for="(line, i) in logs" :key="i"><time>{{ line.timestamp }}</time>{{ line.message }}</div>
    </main>
    <Settings v-if="!compact && native" v-show="tab === 'Settings'" :running="running" @saved="checkDriver" />
    <footer v-if="compact"><button class="plain" @click="invoke('details')"><Settings2 />Details & settings<ChevronRight class="push" /></button></footer>
    <dialog ref="driver" @cancel="installing && $event.preventDefault()">
      <h2>VB-Cable not found</h2>
      <p>Automatic device switching needs a virtual audio cable. Installation requires administrator approval and restores your original speaker and microphone.</p>
      <p>For driver-free WASAPI loopback, turn off automatic switching in Settings.</p>
      <p v-if="driverMessage" class="error">{{ driverMessage }}</p>
      <div class="row actions">
        <button :disabled="installing" @click="driver?.close()">Later</button>
        <button :disabled="installing" @click="driver?.close(); tab = 'Settings'">Settings</button>
        <button class="primary push" :disabled="installing" @click="install"><Download />{{ installing ? 'Installing…' : 'Install VB-Cable' }}</button>
      </div>
    </dialog>
  </div>
</template>
