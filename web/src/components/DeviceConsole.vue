<script setup lang="ts">
// Audited remote shell on a Flight Control device (flightctl's
// v5.channel.k8s.io protocol relayed by Booty). Cookie sessions prove
// CSRF with a booty.csrf.<token> subprotocol; the server never echoes it.
import { onBeforeUnmount, ref } from 'vue'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import '@xterm/xterm/css/xterm.css'
import { fleetConsoleURL } from '../api'
import { currentCSRF } from '../composables/useAuth'

const props = defineProps<{ device: string }>()
const reason = ref('')
const state = ref<'idle' | 'connecting' | 'open' | 'closed'>('idle')
const message = ref('')
const el = ref<HTMLElement | null>(null)

const STDIN = 0,
  STDOUT = 1,
  STDERR = 2,
  ERROR = 3,
  RESIZE = 4
const enc = new TextEncoder()
let ws: WebSocket | null = null
let term: Terminal | null = null
let onResize: (() => void) | null = null

function frame(ch: number, data: Uint8Array): Uint8Array {
  const b = new Uint8Array(data.length + 1)
  b[0] = ch
  b.set(data, 1)
  return b
}

function connect() {
  if (!reason.value.trim() || !el.value) return
  term?.dispose()
  term = new Terminal({ cursorBlink: true, fontSize: 13 })
  const fit = new FitAddon()
  term.loadAddon(fit)
  term.open(el.value)
  fit.fit()
  const protos = ['v5.channel.k8s.io']
  const csrf = currentCSRF()
  if (csrf) protos.push(`booty.csrf.${csrf}`)
  state.value = 'connecting'
  message.value = ''
  ws = new WebSocket(
    fleetConsoleURL(props.device, reason.value.trim(), term.cols, term.rows),
    protos
  )
  ws.binaryType = 'arraybuffer'
  const send = (ch: number, d: Uint8Array) => {
    if (ws?.readyState === WebSocket.OPEN) ws.send(frame(ch, d))
  }
  ws.onopen = () => {
    state.value = 'open'
    term?.focus()
  }
  ws.onmessage = (ev) => {
    const b = new Uint8Array(ev.data as ArrayBuffer)
    if (!b.length) return
    const ch = b[0]
    if (ch === STDOUT || ch === STDERR) term?.write(b.subarray(1))
    else if (ch === ERROR) {
      try {
        const st = JSON.parse(new TextDecoder().decode(b.subarray(1)))
        if (st.status !== 'Success') message.value = st.message || 'remote command failed'
      } catch {
        /* ignore */
      }
    }
  }
  ws.onclose = (ev) => {
    state.value = 'closed'
    if (ev.code >= 4000 || (!message.value && ev.code !== 1000)) {
      message.value = ev.reason || `connection closed (${ev.code})`
    }
  }
  term.onData((d) => send(STDIN, enc.encode(d)))
  term.onResize(({ cols, rows }) =>
    send(RESIZE, enc.encode(JSON.stringify({ Width: cols, Height: rows })))
  )
  if (onResize) window.removeEventListener('resize', onResize)
  onResize = () => fit.fit()
  window.addEventListener('resize', onResize)
}

function disconnect() {
  ws?.close(1000)
}

onBeforeUnmount(() => {
  ws?.close(1000)
  term?.dispose()
  if (onResize) window.removeEventListener('resize', onResize)
})
</script>

<template>
  <div data-test="device-console">
    <form
      v-if="state !== 'open' && state !== 'connecting'"
      class="input-group input-group-sm mb-2"
      @submit.prevent="connect"
    >
      <input
        v-model="reason"
        class="form-control"
        maxlength="200"
        placeholder="Reason for the session (audited)"
        aria-label="Console reason"
        data-test="console-reason"
      />
      <button
        data-requires="operator"
        type="submit"
        class="btn btn-outline-danger"
        :disabled="!reason.trim()"
        data-test="console-open"
      >
        Open console
      </button>
    </form>
    <div v-else class="d-flex gap-2 align-items-center mb-2 small">
      <span>{{ state === 'open' ? 'Connected — session is audited' : 'Connecting…' }}</span>
      <button
        data-requires="operator"
        type="button"
        class="btn btn-sm btn-outline-secondary"
        @click="disconnect"
      >
        Disconnect
      </button>
    </div>
    <div v-if="message" class="alert alert-warning py-1 small" data-test="console-message">
      {{ message }}
    </div>
    <div ref="el" class="console-term" :class="{ 'd-none': state === 'idle' }"></div>
  </div>
</template>

<style scoped>
.console-term {
  height: 360px;
  background: #000;
}
</style>
