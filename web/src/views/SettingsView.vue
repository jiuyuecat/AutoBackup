<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { exportConfig, getSettings, importConfig, updateSettings } from '../api/client'
import type { ConfigImportResult } from '../api/types'
import { messageOf, refreshTasks } from '../stores/app'
import { applyLabels, parseLabelMap } from '../stores/labels'

interface SettingsForm {
  host: string
  port: number
  openBrowser: boolean
  logLevel: string
  mode: string
  parallelMax: number
  msg: string
  labels: Record<string, string>
}

interface ViewBanner {
  kind: 'success' | 'error' | 'info'
  text: string
}

const LABEL_FIELDS: { key: string; label: string; placeholder: string }[] = [
  { key: 'brand_title', label: '品牌标题', placeholder: 'AutoBackup' },
  {
    key: 'brand_sub',
    label: '品牌副标题',
    placeholder: '自动备份 · Windows / Linux · 本地存储',
  },
  { key: 'nav_tasks', label: '导航：任务', placeholder: '任务' },
  { key: 'nav_new', label: '导航：新建备份', placeholder: '新建备份' },
  { key: 'nav_restore', label: '导航：恢复', placeholder: '恢复' },
  { key: 'nav_logs', label: '导航：日志', placeholder: '日志' },
  { key: 'nav_settings', label: '导航：设置', placeholder: '设置' },
  { key: 'nav_about', label: '导航：关于', placeholder: '关于' },
]

const SECTIONS = [
  { id: 'settings-web', label: 'Web 服务' },
  { id: 'settings-logs', label: '日志' },
  { id: 'settings-schedule', label: '调度' },
  { id: 'settings-message', label: '消息模板' },
  { id: 'settings-labels', label: '界面文本' },
  { id: 'settings-yaml', label: '导入 / 导出' },
]

const activeSection = ref(SECTIONS[0].id)

const LABEL_KEYS = LABEL_FIELDS.map((field) => field.key)

const LOG_LEVELS = [
  { value: 'trace', label: 'trace · 最详细' },
  { value: 'debug', label: 'debug · 调试' },
  { value: 'info', label: 'info · 默认' },
  { value: 'warn', label: 'warn · 警告' },
  { value: 'error', label: 'error · 仅错误' },
]

const MODES = [
  { value: 'serial', label: 'serial · 串行执行' },
  { value: 'parallel', label: 'parallel · 并行执行' },
  { value: 'hybrid', label: 'hybrid · 兼容（等同 serial）' },
]

const form = reactive<SettingsForm>({
  host: '127.0.0.1',
  port: 8765,
  openBrowser: true,
  logLevel: 'info',
  mode: 'serial',
  parallelMax: 4,
  msg: '',
  labels: {},
})

const loading = ref(true)
const saving = ref(false)
const loadError = ref('')
const banner = ref<ViewBanner | null>(null)
const baseline = ref<Record<string, string>>({})

const exporting = ref(false)
const importing = ref(false)
const importText = ref('')
const importError = ref('')
const importResult = ref<ConfigImportResult | null>(null)
const fileInput = ref<HTMLInputElement | null>(null)

function parseInteger(value: string | undefined, fallback: number): number {
  const parsed = Number(value)
  return Number.isInteger(parsed) ? parsed : fallback
}

function formFromSettings(settings: Record<string, string>): SettingsForm {
  return {
    host: settings['web.host'] ?? '127.0.0.1',
    port: parseInteger(settings['web.port'], 8765),
    openBrowser: (settings['web.open_browser'] ?? 'true') !== 'false',
    logLevel: settings['log.level'] ?? 'info',
    mode: settings['mode'] ?? 'serial',
    parallelMax: parseInteger(settings['parallel.max'], 4),
    msg: settings['msg'] ?? '',
    labels: parseLabelMap(settings['ui.labels']),
  }
}

/** 把表单整理为 API 需要的字符串键值；空白的界面文本表示使用默认值。 */
function toPayload(value: SettingsForm): Record<string, string> {
  const labels: Record<string, string> = {}
  for (const field of LABEL_FIELDS) {
    const text = value.labels[field.key]
    if (typeof text === 'string' && text.trim() !== '') labels[field.key] = text.trim()
  }
  for (const [key, text] of Object.entries(value.labels)) {
    if (LABEL_KEYS.includes(key)) continue
    if (typeof text === 'string' && text.trim() !== '') labels[key] = text
  }
  return {
    'web.host': value.host.trim(),
    'web.port': String(value.port),
    'web.open_browser': value.openBrowser ? 'true' : 'false',
    'log.level': value.logLevel,
    'mode': value.mode,
    'parallel.max': String(value.parallelMax),
    msg: value.msg,
    'ui.labels': JSON.stringify(labels),
  }
}

const currentPayload = computed(() => toPayload(form))
const changedPayload = computed(() => {
  const changed: Record<string, string> = {}
  for (const [key, value] of Object.entries(currentPayload.value)) {
    if (baseline.value[key] !== value) changed[key] = value
  }
  return changed
})
const dirty = computed(() => Object.keys(changedPayload.value).length > 0)
const msgLength = computed(() => [...form.msg].length)

async function load(): Promise<void> {
  loading.value = true
  loadError.value = ''
  try {
    const settings = await getSettings()
    const next = formFromSettings(settings)
    Object.assign(form, next)
    baseline.value = toPayload(next)
    applyLabels(settings['ui.labels'])
  } catch (err) {
    loadError.value = messageOf(err)
  } finally {
    loading.value = false
  }
}

function validateForm(): string {
  const host = form.host.trim()
  if (host === '') return '监听地址不能为空。'
  if (/[\s/\\]/.test(host)) return '监听地址不能包含空格或斜杠。'
  const port = Number(form.port)
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return '端口必须是 1-65535 的整数。'
  }
  const parallel = Number(form.parallelMax)
  if (!Number.isInteger(parallel) || parallel < 1 || parallel > 16) {
    return '并行任务数必须是 1-16 的整数。'
  }
  if ([...form.msg].length > 1000) return '消息模板不能超过 1000 个字符。'
  if ([...currentPayload.value['ui.labels']].length > 4000) {
    return '界面文本总长度不能超过 4000 个字符。'
  }
  return ''
}

async function save(): Promise<void> {
  if (saving.value || loading.value || loadError.value !== '') return
  const problem = validateForm()
  if (problem !== '') {
    banner.value = { kind: 'error', text: problem }
    return
  }
  if (!dirty.value) {
    banner.value = { kind: 'info', text: '没有需要保存的更改。' }
    return
  }

  saving.value = true
  banner.value = null
  try {
    const result = await updateSettings(changedPayload.value)
    const next = formFromSettings(result.settings)
    Object.assign(form, next)
    baseline.value = toPayload(next)
    applyLabels(result.settings['ui.labels'])
    banner.value = result.restartRequired
      ? {
          kind: 'success',
          text: '设置已保存。Web、日志或调度设置需要重启 AutoBackup 后生效。',
        }
      : { kind: 'success', text: '设置已保存。' }
  } catch (err) {
    banner.value = { kind: 'error', text: `保存设置失败：${messageOf(err)}` }
  } finally {
    saving.value = false
  }
}

async function downloadConfig(): Promise<void> {
  if (exporting.value) return
  exporting.value = true
  banner.value = null
  try {
    const blob = await exportConfig()
    const url = URL.createObjectURL(blob)
    const anchor = document.createElement('a')
    anchor.href = url
    anchor.download = 'autobackup-tasks.yaml'
    document.body.appendChild(anchor)
    anchor.click()
    anchor.remove()
    window.setTimeout(() => URL.revokeObjectURL(url), 1000)
    banner.value = {
      kind: 'success',
      text: '任务配置已导出为 autobackup-tasks.yaml。',
    }
  } catch (err) {
    banner.value = { kind: 'error', text: `导出失败：${messageOf(err)}` }
  } finally {
    exporting.value = false
  }
}

function chooseImportFile(): void {
  fileInput.value?.click()
}

async function onImportFile(event: Event): Promise<void> {
  const target = event.target
  if (!(target instanceof HTMLInputElement)) return
  const file = target.files?.[0]
  target.value = ''
  if (file === undefined) return
  if (file.size > 1024 * 1024) {
    importError.value = '文件超过 1MB 上限，请拆分后导入。'
    return
  }
  try {
    importText.value = await file.text()
    importError.value = ''
    importResult.value = null
  } catch {
    importError.value = '读取文件失败。'
  }
}

async function runImport(): Promise<void> {
  if (importing.value) return
  const text = importText.value
  if (text.trim() === '') {
    importError.value = '请粘贴 YAML 内容或选择文件。'
    return
  }
  if (new Blob([text]).size > 1024 * 1024) {
    importError.value = '内容超过 1MB 上限，请拆分后导入。'
    return
  }

  importing.value = true
  importError.value = ''
  importResult.value = null
  banner.value = null
  try {
    const result = await importConfig(text)
    importResult.value = result
    const created = result.imported.filter((item) => item.action === 'created').length
    const updated = result.imported.filter((item) => item.action === 'updated').length
    if (result.errors.length === 0) {
      banner.value = {
        kind: 'success',
        text: `导入完成：新建 ${created} 个、更新 ${updated} 个任务。`,
      }
    } else {
      banner.value = {
        kind: 'error',
        text: `导入完成，但有 ${result.errors.length} 个任务失败；成功 ${result.imported.length} 个。`,
      }
    }
    void refreshTasks()
  } catch (err) {
    importError.value = `导入失败：${messageOf(err)}`
  } finally {
    importing.value = false
  }
}

function clearImport(): void {
  importText.value = ''
  importResult.value = null
  importError.value = ''
}

function scrollToSection(id: string): void {
  activeSection.value = id
  const element = document.getElementById(id)
  if (element !== null) element.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

/** 滚动时把左侧分类高亮切换到当前进入视口顶部的区块。 */
function syncActiveSection(): void {
  const documentElement = document.documentElement
  // 最后一个区块较短时无法滚到顶部，滚到底部时直接高亮它。
  if (window.innerHeight + window.scrollY >= documentElement.scrollHeight - 8) {
    activeSection.value = SECTIONS[SECTIONS.length - 1].id
    return
  }
  const offset = 96
  let current = SECTIONS[0].id
  for (const section of SECTIONS) {
    const element = document.getElementById(section.id)
    if (element !== null && element.getBoundingClientRect().top <= offset) {
      current = section.id
    }
  }
  activeSection.value = current
}

onMounted(() => {
  void load()
  window.addEventListener('scroll', syncActiveSection, { passive: true })
})

onBeforeUnmount(() => {
  window.removeEventListener('scroll', syncActiveSection)
})
</script>

<template>
  <div class="settings-page">
    <div class="settings-head">
      <p class="settings-intro">
        全局设置保存在 SQLite；YAML 仅用于手动导入/导出任务，不会作为运行时配置读取。
      </p>
      <div class="settings-head-actions">
        <button type="button" class="btn btn-ghost" :disabled="loading || saving" @click="load">
          重置
        </button>
        <button
          type="button"
          class="btn btn-primary"
          :disabled="loading || saving || loadError !== '' || !dirty"
          @click="save"
        >
          {{ saving ? '保存中…' : '保存设置' }}
        </button>
      </div>
    </div>

    <div v-if="loadError" class="inline-banner" role="alert">
      读取设置失败：{{ loadError }}
    </div>

    <div v-if="banner" class="banner" :class="`banner-${banner.kind}`" role="status">
      <span class="banner-text">{{ banner.text }}</span>
      <button type="button" class="banner-close" aria-label="关闭提示" @click="banner = null">
        ×
      </button>
    </div>

    <div class="settings-layout">
      <nav class="settings-nav" aria-label="设置分类">
        <button
          v-for="section in SECTIONS"
          :key="section.id"
          type="button"
          :class="{ active: activeSection === section.id }"
          :aria-current="activeSection === section.id ? 'true' : undefined"
          @click="scrollToSection(section.id)"
        >
          {{ section.label }}
        </button>
      </nav>

      <div class="settings-sections">
        <div class="panel-note">
          Web、日志与调度设置需要重启 AutoBackup 后生效；界面文本与消息模板保存后立即更新。
          <p>底部状态栏文字由任务运行状态决定，这里的消息模板只用于后续任务结束提示。</p>
        </div>

        <section id="settings-web" class="card settings-card">
          <div class="card-h">
            <h2>Web 服务</h2>
          </div>
      <div class="form-grid">
        <div class="field">
          <label class="field-label" for="settings-host">监听地址</label>
          <input
            id="settings-host"
            v-model="form.host"
            type="text"
            class="text-input"
            placeholder="127.0.0.1"
            :disabled="loading || saving"
          />
          <div class="hint">0.0.0.0 监听所有 IPv4 地址；:: 监听所有 IPv6。</div>
        </div>
        <div class="field">
          <label class="field-label" for="settings-port">端口</label>
          <input
            id="settings-port"
            v-model.number="form.port"
            type="number"
            class="text-input"
            min="1"
            max="65535"
            :disabled="loading || saving"
          />
          <div class="hint">1-65535；修改后需要重启。</div>
        </div>
      </div>
      <label class="check-row">
        <input v-model="form.openBrowser" type="checkbox" :disabled="loading || saving" />
        启动后自动打开浏览器
      </label>
    </section>

        <section id="settings-logs" class="card settings-card">
          <div class="card-h">
            <h2>日志</h2>
          </div>
      <div class="form-grid">
        <div class="field">
          <label class="field-label" for="settings-log-level">日志级别</label>
          <select
            id="settings-log-level"
            v-model="form.logLevel"
            class="text-input"
            :disabled="loading || saving"
          >
            <option v-for="level in LOG_LEVELS" :key="level.value" :value="level.value">
              {{ level.label }}
            </option>
          </select>
          <div class="hint">修改后需要重启；历史日志文件不受影响。</div>
        </div>
      </div>
    </section>

        <section id="settings-schedule" class="card settings-card">
          <div class="card-h">
            <h2>调度</h2>
          </div>
      <div class="form-grid">
        <div class="field">
          <label class="field-label" for="settings-mode">运行模式</label>
          <select
            id="settings-mode"
            v-model="form.mode"
            class="text-input"
            :disabled="loading || saving"
          >
            <option v-for="mode in MODES" :key="mode.value" :value="mode.value">
              {{ mode.label }}
            </option>
          </select>
          <div class="hint">hybrid 为兼容值，行为等同 serial。</div>
        </div>
        <div class="field">
          <label class="field-label" for="settings-parallel">并行任务数上限</label>
          <input
            id="settings-parallel"
            v-model.number="form.parallelMax"
            type="number"
            class="text-input"
            min="1"
            max="16"
            :disabled="loading || saving"
          />
          <div class="hint">1-16，仅 parallel 模式生效；修改后需要重启。</div>
        </div>
      </div>
    </section>

        <section id="settings-message" class="card settings-card">
          <div class="card-h">
            <h2>消息模板</h2>
            <span class="hint">{{ msgLength }} / 1000</span>
          </div>
      <div class="field">
        <label class="field-label" for="settings-msg">任务结束消息</label>
        <textarea
          id="settings-msg"
          v-model="form.msg"
          class="text-input msg-textarea"
          rows="3"
          maxlength="1000"
          placeholder="例如：备份已完成，请检查目标目录。"
          :disabled="loading || saving"
        ></textarea>
        <div class="hint">底部状态栏仍显示后端实时状态；这里编辑的是后续任务使用的模板。</div>
      </div>
      <div class="msg-preview">
        <span class="msg-preview-label">预览</span>
        <span class="msg-preview-text">{{ form.msg || '（未设置消息模板，将显示默认提示）' }}</span>
      </div>
    </section>

        <section id="settings-labels" class="card settings-card">
          <div class="card-h">
            <h2>界面文本</h2>
          </div>
      <p class="hint">
        覆盖品牌与导航文字；留空使用默认中文。保存后立即生效，无需重启。
      </p>
      <div class="form-grid label-grid">
        <div v-for="field in LABEL_FIELDS" :key="field.key" class="field">
          <label class="field-label" :for="`settings-label-${field.key}`">
            {{ field.label }}
          </label>
          <input
            :id="`settings-label-${field.key}`"
            v-model="form.labels[field.key]"
            type="text"
            class="text-input"
            :placeholder="field.placeholder"
            :disabled="loading || saving"
          />
        </div>
      </div>
    </section>

        <section id="settings-yaml" class="card settings-card">
          <div class="card-h">
            <h2>任务配置导入 / 导出</h2>
          </div>

      <div class="export-row">
        <button
          type="button"
          class="btn"
          :disabled="exporting || loading"
          @click="downloadConfig"
        >
          {{ exporting ? '导出中…' : '导出任务 YAML' }}
        </button>
        <span class="hint">导出全部任务，文件名为 autobackup-tasks.yaml。</span>
      </div>

      <div class="import-block">
        <div class="export-row">
          <button
            type="button"
            class="btn btn-ghost"
            :disabled="importing"
            @click="chooseImportFile"
          >
            选择 YAML 文件
          </button>
          <input
            ref="fileInput"
            class="file-input"
            type="file"
            accept=".yaml,.yml,application/yaml,text/yaml,text/plain"
            @change="onImportFile"
          />
          <button
            type="button"
            class="btn"
            :disabled="importing || importText.trim() === ''"
            @click="runImport"
          >
            {{ importing ? '导入中…' : '导入任务' }}
          </button>
          <button
            type="button"
            class="link-btn"
            :disabled="importing || importText === ''"
            @click="clearImport"
          >
            清空
          </button>
        </div>

        <textarea
          v-model="importText"
          class="text-input yaml-text"
          rows="8"
          spellcheck="false"
          placeholder="在此粘贴 YAML 内容，例如：&#10;version: 1&#10;tasks:&#10;  - id: t1&#10;    name: 示例任务&#10;    type: full&#10;    ..."
          :disabled="importing"
        ></textarea>
        <div v-if="importError" class="field-error" role="alert">{{ importError }}</div>

        <div v-if="importResult" class="import-report">
          <p class="hint">
            成功 {{ importResult.imported.length }} 个，失败 {{ importResult.errors.length }} 个。
          </p>
          <ul v-if="importResult.imported.length">
            <li v-for="item in importResult.imported" :key="item.id">
              {{ item.id }} ·
              {{ item.action === 'created' ? '新建' : '更新' }}
            </li>
          </ul>
          <ul v-if="importResult.errors.length" class="import-errors">
            <li v-for="item in importResult.errors" :key="`${item.id}|${item.error}`">
              {{ item.id === '' ? '（无 ID）' : item.id }}：{{ item.error }}
            </li>
          </ul>
        </div>
      </div>
        </section>
      </div>
    </div>
  </div>
</template>

<style scoped>
.settings-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
  width: 100%;
}

.settings-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px 16px;
  padding-bottom: 11px;
  border-bottom: 1px solid var(--border-soft);
}

.settings-intro {
  margin: 0;
  max-width: 760px;
  color: var(--muted);
  font-size: 11.5px;
}

.settings-head-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-left: auto;
}

.settings-layout {
  display: grid;
  grid-template-columns: 188px minmax(0, 1fr);
  gap: 18px;
  align-items: start;
}

.settings-nav {
  position: sticky;
  top: calc(var(--header-h) + 14px);
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--border-soft);
  border-radius: 5px;
  background: var(--panel);
}

.settings-nav button {
  padding: 9px 12px;
  border: 0;
  border-left: 3px solid transparent;
  background: transparent;
  color: var(--muted);
  font-size: 12px;
  text-align: left;
  white-space: nowrap;
  cursor: pointer;
}

.settings-nav button:hover {
  background: #2a2a2d;
  color: var(--text);
}

.settings-nav button.active {
  border-left-color: var(--accent);
  background: var(--accent-soft);
  color: var(--accent-2);
}

.settings-sections {
  display: flex;
  flex-direction: column;
  gap: 14px;
  min-width: 0;
}

.settings-sections > section {
  scroll-margin-top: calc(var(--header-h) + 14px);
}

.settings-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.settings-card .form-grid {
  margin-bottom: 0;
}

.msg-textarea,
.yaml-text {
  resize: vertical;
  font-family: inherit;
}

.yaml-text {
  min-height: 160px;
  font-family: var(--mono);
  font-size: 11.5px;
  line-height: 1.55;
}

.msg-preview {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 9px 11px;
  border: 1px dashed var(--border);
  border-radius: 4px;
  background: #191919;
}

.msg-preview-label {
  color: var(--muted);
  font-size: 11px;
  letter-spacing: 0.5px;
  text-transform: uppercase;
}

.msg-preview-text {
  color: var(--text);
  font-size: 13px;
  white-space: pre-wrap;
  word-break: break-word;
}

.label-grid {
  grid-template-columns: repeat(2, minmax(0, 1fr));
}

.export-row {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 10px;
}

.import-block {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin-top: 6px;
  padding-top: 12px;
  border-top: 1px solid var(--border);
}

.file-input {
  display: none;
}

.import-report {
  padding: 9px 11px;
  border: 1px solid var(--border);
  border-radius: 4px;
  background: var(--panel-2);
  font-size: 11.5px;
}

.import-report p {
  margin: 0 0 6px;
}

.import-report ul {
  margin: 0;
  padding-left: 18px;
  color: var(--text);
}

.import-report li {
  margin: 2px 0;
}

.import-errors {
  color: var(--err);
}

@media (max-width: 900px) {
  .settings-layout {
    grid-template-columns: minmax(0, 1fr);
  }

  .settings-nav {
    position: static;
    flex-direction: row;
    overflow-x: auto;
    border-radius: 4px;
  }

  .settings-nav button {
    border-bottom: 2px solid transparent;
    border-left: 0;
    white-space: nowrap;
  }

  .settings-nav button.active {
    border-bottom-color: var(--accent);
    border-left-color: transparent;
  }
}

@media (max-width: 720px) {
  .label-grid,
  .settings-card .form-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
