<script setup lang="ts">
import { computed } from 'vue'
import { AudioLines, Music2, Pause, Play, Puzzle, RefreshCw, SkipBack, SkipForward } from 'lucide-vue-next'
import type { Command, Module } from './api'

const props = defineProps<{ item: Module; compact: boolean; busy: boolean }>()
const emit = defineEmits<{ command: [command: Command] }>()
const details = computed(() => props.item.details)
const router = computed(() => details.value?.router)
const media = computed(() => details.value?.state)
const icons = { previous: SkipBack, next: SkipForward, play: Play, pause: Pause, probe: RefreshCw }
function actionIcon(id: string) {
  if (id === 'play_pause') return media.value?.playback_state === 'playing' ? Pause : Play
  return icons[id as keyof typeof icons]
}
</script>

<template>
  <article>
    <div class="row">
      <component :is="item.id === 'audio' ? AudioLines : item.id === 'media' ? Music2 : Puzzle" class="module-icon" />
      <h3>{{ item.display_name || item.id }}</h3>
      <span class="muted">{{ item.state }}</span>
      <button class="switch push" role="switch" :aria-checked="item.enabled" :aria-label="item.display_name || item.id"
        :disabled="busy" @click="emit('command', { op: 'module', id: item.id, enabled: !item.enabled })"></button>
    </div>
    <p v-if="item.last_error" class="error">{{ item.last_error }}</p>
    <p v-else-if="media?.title">{{ media.title }} <span class="muted">{{ media.artist }}</span></p>
    <p v-else-if="item.summary" class="muted">{{ item.summary }}</p>
    <div v-if="!compact && details && item.enabled" class="facts">
      <span v-for="value in [details.active_backend || details.backend, details.bitrate, details.virtual_device, media?.app].filter(Boolean)" :key="value">{{ value }}</span>
      <template v-if="router">
        <span v-if="router.direct_packets != null">Direct {{ router.direct_packets }}</span>
        <span v-if="router.p2p_state && router.p2p_state !== 'disabled'">P2P {{ router.p2p_state }} · {{ router.p2p_packets ?? 0 }} packets</span>
        <span v-if="router.relay_packets != null">Relay {{ router.relay_packets }}</span>
        <span v-if="router.dropped_packets != null">Dropped {{ router.dropped_packets }}</span>
        <span v-for="peer in router.candidates" :key="peer.ip">{{ peer.ip }} · {{ peer.last_error || (peer.last_rtt_ms == null ? 'Pending' : `${peer.last_rtt_ms} ms`) }}</span>
      </template>
    </div>
    <div v-if="item.enabled && item.actions?.length" class="actions row">
      <template v-for="action in item.actions" :key="action.id">
        <label v-if="action.kind === 'choice'" class="row">
          {{ action.label }}
          <select :value="action.current" :disabled="busy" @change="emit('command', {op: 'action', id: item.id, action: action.id, mode: ($event.target as HTMLSelectElement).value})">
            <option v-for="opt in action.options" :key="opt" :value="opt">{{ opt }}</option>
          </select>
        </label>
        <button v-else-if="action.kind === 'button'" :disabled="busy" :title="action.label" :aria-label="action.label"
          @click="emit('command', {op: 'action', id: item.id, action: action.id})">
          <component v-if="actionIcon(action.id)" :is="actionIcon(action.id)" />
          <template v-else>{{ action.label }}</template>
        </button>
      </template>
    </div>
  </article>
</template>
