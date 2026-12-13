import { createApp } from 'vue'
import App from './App.vue'
import router from './router'
import { initTheme } from './stores/theme'
import { initLocale } from './i18n'
import './styles/main.css'
import './styles/duplicati-shell.css'
import './styles/duplicati-light.css'

initTheme()
initLocale()
createApp(App).use(router).mount('#app')
