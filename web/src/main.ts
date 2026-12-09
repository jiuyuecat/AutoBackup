import { createApp } from 'vue'
import App from './App.vue'
import router from './router'
import { initTheme } from './stores/theme'
import './styles/main.css'
import './styles/duplicati-shell.css'
import './styles/duplicati-light.css'

initTheme()
createApp(App).use(router).mount('#app')
