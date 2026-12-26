import { createApp } from 'vue'

import './assets/bootstrap.scss'
import './assets/main.css'

import App from './App.vue'
import router from './router'
import { installFetchAuth, loadAuth } from './composables/useAuth'

installFetchAuth()
void loadAuth()
createApp(App).use(router).mount('#app')
