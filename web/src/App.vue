<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { RouterLink, RouterView, useRoute } from 'vue-router'
import { LOGIN_AGAIN_URL, logout, onLoggedOutPage, useAuth } from './composables/useAuth'

const { me, role, roleClass, authEnabled } = useAuth()

const logoutError = ref('')
async function onLogout() {
  logoutError.value = await logout()
}
// Log out lands here; loadAuth starts no login, so show the way back.
const loggedOut = computed(() => authEnabled.value && !me.value?.authenticated && onLoggedOutPage())

const navOpen = ref(false)
const route = useRoute()

watch(
  () => route.fullPath,
  () => {
    navOpen.value = false
  }
)
</script>

<template>
  <nav class="navbar navbar-expand-md navbar-dark fixed-top app-navbar">
    <div class="container">
      <RouterLink class="navbar-brand" to="/">
        <span class="brand-mark" aria-hidden="true"></span>
        Booty
      </RouterLink>
      <button
        data-requires="viewer"
        class="navbar-toggler"
        type="button"
        aria-controls="navbarMain"
        :aria-expanded="navOpen"
        aria-label="Toggle navigation"
        @click="navOpen = !navOpen"
      >
        <span class="navbar-toggler-icon"></span>
      </button>
      <div id="navbarMain" class="collapse navbar-collapse" :class="{ show: navOpen }">
        <ul class="navbar-nav me-auto mb-2 mb-md-0">
          <li class="nav-item">
            <RouterLink class="nav-link" to="/">Home</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/hosts">Hosts</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/apps">Apps</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/alerts">Alerts</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/storage">Storage</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/zfs">ZFS</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/fleet">Fleet</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/autopilot">Autopilot</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/config">Config</RouterLink>
          </li>
          <li class="nav-item">
            <RouterLink class="nav-link" to="/about">About</RouterLink>
          </li>
        </ul>
        <span v-if="authEnabled && me?.identity" class="navbar-text small me-3 user-menu">
          <span class="text-light">{{ me.identity.email || me.identity.username }}</span>
          <span class="badge text-bg-secondary ms-1">{{ role }}</span>
          <button
            data-requires="viewer"
            type="button"
            class="btn btn-link btn-sm ms-2 p-0 align-baseline text-secondary"
            @click="onLogout"
          >
            Log out
          </button>
          <span v-if="logoutError" class="ms-2 text-danger" role="alert">{{ logoutError }}</span>
        </span>
        <a
          class="nav-link small text-secondary"
          href="https://github.com/jeefy/booty/"
          target="_blank"
          rel="noopener noreferrer"
        >
          GitHub
        </a>
      </div>
    </div>
  </nav>

  <main id="main-content" class="container" :class="roleClass" tabindex="-1">
    <div v-if="loggedOut" class="alert alert-info mt-3" role="status">
      Logged out. <a :href="LOGIN_AGAIN_URL">Log in again</a>
    </div>
    <RouterView v-else />
  </main>
</template>

<style>
/* Every action carries data-requires="viewer|operator|admin" (checked by
   roles.spec.ts). Actions above the user's role are hidden; switches and
   other inputs are shown read-only. The server enforces the role regardless.
   Role none (no mapping matched) is treated like viewer here. */
.booty-role-none [data-requires='operator']:not(input, select, textarea),
.booty-role-none [data-requires='admin']:not(input, select, textarea),
.booty-role-viewer [data-requires='operator']:not(input, select, textarea),
.booty-role-viewer [data-requires='admin']:not(input, select, textarea),
.booty-role-operator [data-requires='admin']:not(input, select, textarea) {
  display: none !important;
}
.booty-role-none :is(input, select, textarea)[data-requires='operator'],
.booty-role-none :is(input, select, textarea)[data-requires='admin'],
.booty-role-viewer :is(input, select, textarea)[data-requires='operator'],
.booty-role-viewer :is(input, select, textarea)[data-requires='admin'],
.booty-role-operator :is(input, select, textarea)[data-requires='admin'] {
  pointer-events: none;
  opacity: 0.5;
}
</style>

<style scoped>
.app-navbar {
  min-height: var(--booty-nav-height);
  background-color: var(--booty-nav-bg);
  border-bottom: 1px solid rgba(255, 255, 255, 0.08);
}

.navbar-brand {
  display: inline-flex;
  align-items: center;
  gap: var(--booty-space-2);
  font-weight: 700;
  letter-spacing: 0.02em;
}

.brand-mark {
  width: 0.625rem;
  height: 0.625rem;
  border-radius: 2px;
  background: var(--booty-accent);
  transform: rotate(45deg);
}

.nav-link.router-link-exact-active {
  color: #fff;
  box-shadow: inset 0 -2px 0 var(--booty-accent);
}
</style>
