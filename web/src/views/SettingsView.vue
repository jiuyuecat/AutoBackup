<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import {
  ApiError,
  applyUpdate,
  checkUpdate,
  downloadUpdate,
  exportConfig,
  getSettings,
  importConfig,
  updateSettings,
} from '../api/client'
import type { ConfigImportResult, UpdateCheckResult, UpdateSource } from '../api/types'
import { messageOf, refreshTasks, useAppStore } from '../stores/app'

interface SettingsForm {
  host: string
  port: number
  logLevel: string
  incrSealAsync: boolean
  updatePrerelease: boolean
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

const form = reactive<SettingsForm>({
  host: '::',
  port: 8234,
  logLevel: 'info',
  incrSealAsync: true,
  updatePrerelease: false,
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

const store = useAppStore()
const updateChecking = ref(false)
const updateResult = ref<UpdateCheckResult | null>(null)
const updateError = ref('')
/** 切换测试版开关后旧检查结果失效，用这条提示要求重新检查。 */
const updateStaleHint = ref('')
/** 下载源：Gitee 国内优先，GitHub 作为备选。 */
const updateSource = ref<UpdateSource>('gitee')
const updateApplying = ref(false)
const updateDownloading = ref(false)
/** 自动更新/下载新版本的结果与错误，与 updateResult 独立，切换开关时清空。 */
const updateActionResult = ref<{ kind: 'success' | 'info' | 'error'; text: string } | null>(null)
const updateActionError = ref('')

/** 优先用更新接口返回的当前版本；未检查时回落到侧栏使用的 /api/version。 */
const currentVersionText = computed(
  () => updateResult.value?.current_version || store.version || '未知',
)

/** 测试版开关即时保存中，避免加载/回填时误触发。 */
const prereleaseSaving = ref(false)

/** 测试版开关点击即生效：单独写入后端并立即重新检查，不走“保存设置”。 */
async function onPrereleaseChange(event: Event): Promise<void> {
  const enabled = (event.target as HTMLInputElement).checked
  form.updatePrerelease = enabled
  updateResult.value = null
  updateError.value = ''
  updateStaleHint.value = ''
  updateActionResult.value = null
  updateActionError.value = ''
  prereleaseSaving.value = true
  try {
    const result = await updateSettings({ 'update.prerelease': enabled ? 'true' : 'false' })
    // 同步基准值，避免该开关出现在“保存设置”的未保存改动里。
    baseline.value['update.prerelease'] = enabled ? 'true' : 'false'
    // 保存成功后自动重新检查，用户无需再点检查按钮。
    await checkForUpdate()
    if (result.restartRequired) {
      banner.value = { kind: 'info', text: '接收测试版更新已保存。' }
    }
  } catch (err) {
    updateError.value = `保存测试版设置失败：${messageOf(err)}`
  } finally {
    prereleaseSaving.value = false
  }
}

function parseInteger(value: string | undefined, fallback: number): number {
  const parsed = Number(value)
  return Number.isInteger(parsed) ? parsed : fallback
}

function parseBool(value: string | undefined, fallback: boolean): boolean {
  if (value === undefined) return fallback
  if (value === 'true' || value === '1') return true
  if (value === 'false' || value === '0') return false
  return fallback
}

function formFromSettings(settings: Record<string, string>): SettingsForm {
  return {
    host: settings['web.host'] ?? '::',
    port: parseInteger(settings['web.port'], 8234),
    logLevel: settings['log.level'] ?? 'info',
    incrSealAsync: parseBool(settings['incr.seal_async'], true),
    updatePrerelease: settings['update.prerelease'] === 'true',
  }
}

/** 把表单整理为 API 需要的字符串键值。 */
function toPayload(value: SettingsForm): Record<string, string> {
  return {
    'web.host': value.host.trim(),
    'web.port': String(value.port),
    'log.level': value.logLevel,
    'incr.seal_async': value.incrSealAsync ? 'true' : 'false',
    'update.prerelease': value.updatePrerelease ? 'true' : 'false',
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
          text: '设置已保存。部分设置需重启 AutoBackup 后生效。',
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

/** 版本号统一展示为 v 前缀；空值给中文兜底。 */
function displayVersion(version: string): string {
  const text = version.trim()
  if (text === '') return '未知版本'
  return /^v/i.test(text) ? text : `v${text}`
}

/** 发布时间转为本地时间；无法解析的原始文本原样展示，不隐藏服务端信息。 */
function formatPublishedAt(value: string): string {
  const text = value.trim()
  if (text === '') return ''
  const date = new Date(text)
  if (Number.isNaN(date.getTime())) return text
  return date.toLocaleString('zh-CN', { hour12: false })
}

async function checkForUpdate(): Promise<void> {
  if (updateChecking.value) return
  updateChecking.value = true
  updateError.value = ''
  updateResult.value = null
  updateStaleHint.value = ''
  updateActionResult.value = null
  updateActionError.value = ''
  // 检查期间若开关被切换，返回的结果对应旧过滤条件，直接丢弃。
  const requestedPrerelease = form.updatePrerelease
  try {
    const result = await checkUpdate()
    if (form.updatePrerelease !== requestedPrerelease) {
      updateStaleHint.value = '设置已更改，请重新检查'
      return
    }
    updateResult.value = result
  } catch (err) {
    if (form.updatePrerelease !== requestedPrerelease) return
    updateError.value = messageOf(err)
  } finally {
    updateChecking.value = false
  }
}

/** 403 或提示含“权限/只读”时，引导用户改用“下载新版本”手动替换。 */
function isPermissionFailure(err: unknown): boolean {
  if (err instanceof ApiError) {
    return err.status === 403 || /权限|只读/.test(err.message)
  }
  return err instanceof Error && /权限|只读/.test(err.message)
}

function actionVersionText(version: string | undefined): string {
  const text = (version ?? '').trim()
  return text === '' ? '' : ` ${displayVersion(text)}`
}

/** POST /api/update/apply：自动下载并替换/重启。 */
async function runApplyUpdate(): Promise<void> {
  if (updateApplying.value || updateDownloading.value) return
  updateApplying.value = true
  updateActionResult.value = null
  updateActionError.value = ''
  try {
    const result = await applyUpdate(updateSource.value)
    if (result.message !== undefined && result.message.trim() !== '') {
      updateActionResult.value = { kind: 'success', text: result.message }
    } else if (result.stage === 'restarting') {
      updateActionResult.value = {
        kind: 'success',
        text: `新版本${actionVersionText(result.latest_version)}已下载，正在重启 AutoBackup…`,
      }
    } else {
      updateActionResult.value = {
        kind: 'success',
        text: `新版本${actionVersionText(result.latest_version)}已下载，重启后生效。`,
      }
    }
  } catch (err) {
    if (isPermissionFailure(err)) {
      updateActionError.value = `自动更新失败：${messageOf(err)} 可点击“下载新版本”保存安装包，手动替换并重启。`
    } else {
      updateActionError.value = `自动更新失败：${messageOf(err)}`
    }
  } finally {
    updateApplying.value = false
  }
}

/** POST /api/update/download：仅下载安装包，交给用户手动替换。 */
async function runDownloadUpdate(): Promise<void> {
  if (updateApplying.value || updateDownloading.value) return
  updateDownloading.value = true
  updateActionResult.value = null
  updateActionError.value = ''
  try {
    const result = await downloadUpdate(updateSource.value)
    const path = result.path.trim()
    const versionText = displayVersion(result.version)
    updateActionResult.value = {
      kind: 'info',
      text:
        path === ''
          ? `新版本 ${versionText} 已下载，请手动替换并重启。`
          : `已下载到：${path}，请手动替换并重启（版本 ${versionText}）。`,
    }
  } catch (err) {
    updateActionError.value = `下载新版本失败：${messageOf(err)}`
  } finally {
    updateDownloading.value = false
  }
}

onMounted(() => {
  void load()
})
</script>

<template>
  <Teleport to="#app-header-actions">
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
  </Teleport>

  <div class="settings-page">
    <div v-if="loadError" class="inline-banner settings-load-error" role="alert">
      <span>
        设置加载失败：{{ loadError }}。当前表单显示的不是服务端实际配置，保存已禁用。
      </span>
      <button type="button" class="link-btn" :disabled="loading" @click="load">
        {{ loading ? '重试中…' : '重试' }}
      </button>
    </div>

    <div v-if="banner" class="banner" :class="`banner-${banner.kind}`" role="status">
      <span class="banner-text">{{ banner.text }}</span>
      <button type="button" class="banner-close" aria-label="关闭提示" @click="banner = null">
        ×
      </button>
    </div>

    <div class="settings-sections">
      <section id="settings-web" class="card settings-card">
        <div class="form-grid">
          <div class="field">
            <label class="field-label" for="settings-host">Web服务监听地址</label>
            <input
              id="settings-host"
              v-model="form.host"
              type="text"
              class="text-input"
              placeholder="::"
              :disabled="loading || saving || loadError !== ''"
            />
            <div class="hint">
              :: 同时监听 IPv4 和 IPv6（推荐）；0.0.0.0 仅监听 IPv4。修改后需重启服务生效。
            </div>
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
              :disabled="loading || saving || loadError !== ''"
            />
          </div>
        </div>
      </section>

      <section id="settings-logs" class="card settings-card settings-log-card">
        <div class="form-grid">
          <div class="field">
            <label class="field-label" for="settings-log-level">日志级别</label>
            <select
              id="settings-log-level"
              v-model="form.logLevel"
              class="text-input"
              :disabled="loading || saving || loadError !== ''"
            >
              <option v-for="level in LOG_LEVELS" :key="level.value" :value="level.value">
                {{ level.label }}
              </option>
            </select>
          </div>
        </div>
      </section>

      <section id="settings-incr" class="card settings-card settings-incr-card">
        <h2>增量备份</h2>
        <div class="form-grid">
          <div class="field">
            <label class="check-row" for="settings-incr-seal-async">
              <input
                id="settings-incr-seal-async"
                v-model="form.incrSealAsync"
                type="checkbox"
                :disabled="loading || saving || loadError !== ''"
              />
              <span>增量封卷后台写入（仅对新任务有效）</span>
            </label>
            <div class="hint">
              关闭后封卷会同步等待磁盘，适合机械盘。<br />
              开启时后台持续写入，适合固态盘。设置对新任务生效，运行中任务不变。
            </div>
          </div>
        </div>
      </section>

      <section id="settings-update" class="card settings-card settings-update-card">
        <div class="card-h settings-update-head">
          <h2>检查更新</h2>
          <div class="settings-update-actions">
            <span class="hint">当前版本 {{ currentVersionText }}</span>
            <button
              type="button"
              class="btn"
              :disabled="updateChecking"
              @click="checkForUpdate"
            >
              {{ updateChecking ? '检查中…' : '检查更新' }}
            </button>
          </div>
        </div>

        <div class="field settings-update-prerelease">
          <div class="hint">
            测试版版本号带 -001、-002 这类后缀，仅用于提前验证；默认关闭，正式版用户无需开启。
          </div>
          <label class="check-row" for="settings-update-prerelease">
            <input
              id="settings-update-prerelease"
              :checked="form.updatePrerelease"
              type="checkbox"
              :disabled="loading || saving || prereleaseSaving || loadError !== ''"
              @change="onPrereleaseChange"
            />
            <span>接收测试版更新</span>
          </label>
        </div>

        <div v-if="updateStaleHint" class="hint" role="status">{{ updateStaleHint }}</div>

        <div class="field settings-update-source">
          <span class="field-label">下载源</span>
          <div class="update-source-options" role="radiogroup" aria-label="下载源">
            <label class="check-row" for="settings-update-source-gitee">
              <input
                id="settings-update-source-gitee"
                v-model="updateSource"
                type="radio"
                name="update-source"
                value="gitee"
                :disabled="updateApplying || updateDownloading"
              />
              <span>Gitee（国内）</span>
            </label>
            <label class="check-row" for="settings-update-source-github">
              <input
                id="settings-update-source-github"
                v-model="updateSource"
                type="radio"
                name="update-source"
                value="github"
                :disabled="updateApplying || updateDownloading"
              />
              <span>GitHub（国外）</span>
            </label>
          </div>
          <div class="hint">国内网络优先选 Gitee；Gitee 不可用时切换到 GitHub。</div>
        </div>

        <div v-if="updateError" class="field-error" role="alert">
          检查更新失败：{{ updateError }}
        </div>

        <div v-else-if="updateResult" class="update-result">
          <template v-if="updateResult.status === 'update_available'">
            <p class="update-title">
              发现新版本 {{ displayVersion(updateResult.latest_version) }}
            </p>
            <p v-if="formatPublishedAt(updateResult.published_at) !== ''" class="hint">
              发布时间：{{ formatPublishedAt(updateResult.published_at) }}
            </p>
            <pre
              v-if="updateResult.release_notes.trim() !== ''"
              class="update-notes"
            >{{ updateResult.release_notes }}</pre>
            <div class="update-download">
              <a
                v-if="updateResult.release_url !== ''"
                class="btn btn-primary"
                :href="updateResult.release_url"
                target="_blank"
                rel="noopener"
              >
                国内下载（Gitee）
              </a>
              <a
                v-if="updateResult.download_url_github !== ''"
                class="btn"
                :href="updateResult.download_url_github"
                target="_blank"
                rel="noopener"
              >
                GitHub 下载
              </a>
            </div>
            <div class="update-download">
              <button
                type="button"
                class="btn btn-primary"
                :disabled="updateApplying || updateDownloading"
                @click="runApplyUpdate"
              >
                {{ updateApplying ? '自动更新中…' : '自动更新' }}
              </button>
              <button
                type="button"
                class="btn"
                :disabled="updateApplying || updateDownloading"
                @click="runDownloadUpdate"
              >
                {{ updateDownloading ? '下载中…' : '下载新版本' }}
              </button>
            </div>
            <p class="hint">当前下载源：{{ updateSource === 'gitee' ? 'Gitee（国内）' : 'GitHub（国外）' }}</p>
          </template>
          <p v-else-if="updateResult.status === 'up_to_date'" class="update-title">
            已是最新版本
          </p>
          <p v-else-if="updateResult.status === 'no_releases'" class="update-title">
            暂无发布版本
          </p>
          <p v-else class="update-title">开发版本，跳过更新检查</p>
        </div>

        <div v-if="updateActionError" class="field-error" role="alert">
          {{ updateActionError }}
        </div>
        <p
          v-else-if="updateActionResult"
          class="update-action-result"
          :class="`update-action-${updateActionResult.kind}`"
          role="status"
        >
          {{ updateActionResult.text }}
        </p>
      </section>

      <section id="settings-yaml" class="card settings-card settings-yaml-card">
        <div class="card-h settings-yaml-head">
          <h2>任务配置导入 / 导出</h2>
          <div class="settings-yaml-actions">
            <button
              type="button"
              class="btn"
              :disabled="exporting || loading"
              title="导出全部任务配置为 autobackup-tasks.yaml"
              aria-label="导出全部任务配置为 autobackup-tasks.yaml"
              @click="downloadConfig"
            >
              {{ exporting ? '导出中…' : '导出任务 YAML' }}
            </button>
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

.settings-sections {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
  gap: 14px;
  align-items: stretch;
  width: 100%;
  min-width: 0;
}

.settings-sections > section {
  scroll-margin-top: calc(var(--header-h) + 14px);
}

/* 左列纵向堆叠：Web/端口 → 日志级别 → 增量备份 → 检查更新 */
#settings-web {
  grid-column: 1;
  grid-row: 1;
}

#settings-logs {
  grid-column: 1;
  grid-row: 2;
}

#settings-incr {
  grid-column: 1;
  grid-row: 3;
}

#settings-update {
  grid-column: 1;
  grid-row: 4;
}

.settings-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.settings-load-error {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 14px;
}

.settings-card .form-grid {
  margin-bottom: 0;
}

.settings-log-card .form-grid {
  grid-template-columns: minmax(0, 1fr);
}

.settings-incr-card h2 {
  margin: 0;
  font-size: 13px;
  font-weight: 600;
  color: var(--text);
}

.settings-incr-card .form-grid {
  grid-template-columns: minmax(0, 1fr);
}

.settings-update-card h2 {
  margin: 0;
  font-size: 13px;
  font-weight: 600;
  color: var(--text);
}

.settings-update-head {
  margin-bottom: 0;
}

.settings-update-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-left: auto;
}

.update-result {
  display: flex;
  flex-direction: column;
  gap: 8px;
  font-size: 12px;
}

.update-title {
  margin: 0;
  color: var(--text);
  font-size: 12.5px;
  font-weight: 600;
}

.update-notes {
  margin: 0;
  max-height: 220px;
  overflow: auto;
  padding: 9px 11px;
  border: 1px solid var(--border);
  border-radius: 4px;
  background: var(--panel-2);
  color: var(--text);
  font-family: var(--mono);
  font-size: 11.5px;
  line-height: 1.55;
  white-space: pre-wrap;
  word-break: break-word;
}

.update-download {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.settings-update-source {
  gap: 6px;
}

.update-source-options {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
}

.update-action-result {
  margin: 0;
  font-size: 11.5px;
  line-height: 1.55;
  word-break: break-word;
}

.update-action-success {
  color: var(--ok);
}

.update-action-info {
  color: var(--accent-2);
}

.update-action-error {
  color: var(--err);
}

.settings-yaml-card {
  grid-column: 2;
  grid-row: 1 / span 4;
}

.settings-yaml-head {
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
}

.settings-yaml-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-left: auto;
}

.yaml-text {
  flex: 1;
  min-height: 160px;
  resize: vertical;
  font-family: var(--mono);
  font-size: 11.5px;
  line-height: 1.55;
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

/* 左列四张卡片纵向堆叠后每列可用宽度变小，窄于 1100px 时回到单列更易读 */
@media (max-width: 1100px) {
  .settings-sections {
    grid-template-columns: minmax(0, 1fr);
  }

  /* 单列时恢复自然流：左列四张按顺序堆叠，yaml 卡片排最后 */
  #settings-web,
  #settings-logs,
  #settings-incr,
  #settings-update,
  .settings-yaml-card {
    grid-column: 1;
    grid-row: auto;
  }
}

@media (max-width: 720px) {
  .settings-card .form-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
