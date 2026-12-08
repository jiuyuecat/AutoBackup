<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { exportConfig, getSettings, importConfig, updateSettings } from '../api/client'
import type { ConfigImportResult } from '../api/types'
import { messageOf, refreshTasks } from '../stores/app'

interface SettingsForm {
  host: string
  port: number
  logLevel: string
  mode: string
  parallelMax: number
}

interface ViewBanner {
  kind: 'success' | 'error' | 'info'
  text: string
}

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
  host: '0.0.0.0',
  port: 8200,
  logLevel: 'info',
  mode: 'serial',
  parallelMax: 4,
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
    host: settings['web.host'] ?? '0.0.0.0',
    port: parseInteger(settings['web.port'], 8200),
    logLevel: settings['log.level'] ?? 'info',
    mode: settings['mode'] ?? 'serial',
    parallelMax: parseInteger(settings['parallel.max'], 4),
  }
}

/** 把表单整理为 API 需要的字符串键值。 */
function toPayload(value: SettingsForm): Record<string, string> {
  return {
    'web.host': value.host.trim(),
    'web.port': String(value.port),
    'log.level': value.logLevel,
    'mode': value.mode,
    'parallel.max': String(value.parallelMax),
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

async function load(): Promise<void> {
  loading.value = true
  loadError.value = ''
  try {
    const settings = await getSettings()
    const next = formFromSettings(settings)
    Object.assign(form, next)
    baseline.value = toPayload(next)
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
    banner.value = result.restartRequired
      ? {
          kind: 'success',
          text: '设置已保存。Web、日志或任务执行设置需要重启 AutoBackup 后生效。',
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

onMounted(() => {
  void load()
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

    <div class="settings-sections">
      <div class="panel-note">
        Web、日志与任务执行设置需要重启 AutoBackup 后生效。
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
            placeholder="0.0.0.0"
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
            <h2>任务执行</h2>
          </div>
      <p class="hint">控制备份任务如何并发运行，与每个任务的计划时间无关。</p>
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

.settings-sections {
  display: flex;
  flex-direction: column;
  gap: 14px;
  width: 100%;
  max-width: 1100px;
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

.yaml-text {
  min-height: 160px;
  resize: vertical;
  font-family: var(--mono);
  font-size: 11.5px;
  line-height: 1.55;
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

@media (max-width: 720px) {
  .settings-card .form-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
