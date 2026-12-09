import { createRouter, createWebHistory } from 'vue-router'
import AboutView from '../views/AboutView.vue'
import DashboardView from '../views/DashboardView.vue'
import LogsView from '../views/LogsView.vue'
import RestoreView from '../views/RestoreView.vue'
import SettingsView from '../views/SettingsView.vue'
import SystemStatusView from '../views/SystemStatusView.vue'
import TaskWizardView from '../views/TaskWizardView.vue'

const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', name: 'dashboard', component: DashboardView },
    { path: '/tasks/new', name: 'task-new', component: TaskWizardView },
    { path: '/tasks/:id/edit', name: 'task-edit', component: TaskWizardView },
    { path: '/restore', name: 'restore', component: RestoreView },
    { path: '/system', name: 'system', component: SystemStatusView },
    { path: '/logs', name: 'logs', component: LogsView },
    { path: '/settings', name: 'settings', component: SettingsView },
    { path: '/about', name: 'about', component: AboutView },
    { path: '/:pathMatch(.*)*', redirect: '/' },
  ],
})

export default router
