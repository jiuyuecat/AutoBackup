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
import { locale, setLocale, t, type Locale } from '../i18n'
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
  { value: 'trace', labelKey: 'settings.logTrace' },
  { value: 'debug', labelKey: 'settings.logDebug' },
  { value: 'info', labelKey: 'settings.logInfo' },
  { value: 'warn', labelKey: 'settings.logWarn' },
  { value: 'error', labelKey: 'settings.logError' },
]

/** 语言切换只改本地偏好，立即生效，不进 SQLite。 */
function onLocaleChange(event: Event): void {
  setLocale((event.target as HTMLSelectElement).value as Locale)
}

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
  () => updateResult.value?.current_version || store.version || t('settings.unknownVersion'),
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
      banner.value = { kind: 'info', text: t('settings.prereleaseSaved') }
    }
  } catch (err) {
    updateError.value = t('settings.prereleaseSaveFailed', { error: messageOf(err) })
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
  if (host === '') return t('settings.hostRequired')
  if (/[\s/\\]/.test(host)) return t('settings.hostInvalid')
  const port = Number(form.port)
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return t('settings.portInvalid')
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
    banner.value = { kind: 'info', text: t('settings.noChanges') }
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
          text: t('settings.savedRestart'),
        }
      : { kind: 'success', text: t('settings.saved') }
  } catch (err) {
    banner.value = { kind: 'error', text: t('settings.saveFailed', { error: messageOf(err) }) }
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
      text: t('settings.exported'),
    }
  } catch (err) {
    banner.value = { kind: 'error', text: t('settings.exportFailed', { error: messageOf(err) }) }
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
    importError.value = t('settings.fileTooLarge')
    return
  }
  try {
    importText.value = await file.text()
    importError.value = ''
    importResult.value = null
  } catch {
    importError.value = t('settings.readFileFailed')
  }
}

async function runImport(): Promise<void> {
  if (importing.value) return
  const text = importText.value
  if (text.trim() === '') {
    importError.value = t('settings.importEmpty')
    return
  }
  if (new Blob([text]).size > 1024 * 1024) {
    importError.value = t('settings.contentTooLarge')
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
        text: t('settings.importDone', { created, updated }),
      }
    } else {
      banner.value = {
        kind: 'error',
        text: t('settings.importDoneWithErrors', {
          failed: result.errors.length,
          success: result.imported.length,
        }),
      }
    }
    void refreshTasks()
  } catch (err) {
    importError.value = t('settings.importFailed', { error: messageOf(err) })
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
  if (text === '') return t('settings.unknownVersion')
  return /^v/i.test(text) ? text : `v${text}`
}

/** 发布时间转为本地时间；无法解析的原始文本原样展示，不隐藏服务端信息。 */
function formatPublishedAt(value: string): string {
  const text = value.trim()
  if (text === '') return ''
  const date = new Date(text)
  if (Number.isNaN(date.getTime())) return text
  return date.toLocaleString(locale.value, { hour12: false })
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
      updateStaleHint.value = t('settings.staleHint')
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
        text: t('settings.updateRestarting', {
          version: actionVersionText(result.latest_version),
        }),
      }
    } else {
      updateActionResult.value = {
        kind: 'success',
        text: t('settings.updateReady', {
          version: actionVersionText(result.latest_version),
        }),
      }
    }
  } catch (err) {
    if (isPermissionFailure(err)) {
      updateActionError.value = t('settings.applyPermissionFailed', { error: messageOf(err) })
    } else {
      updateActionError.value = t('settings.applyFailed', { error: messageOf(err) })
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
          ? t('settings.downloaded', { version: versionText })
          : t('settings.downloadedTo', { path, version: versionText }),
    }
  } catch (err) {
    updateActionError.value = t('settings.downloadFailed', { error: messageOf(err) })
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
      {{ t('common.reset') }}
    </button>
    <button
      type="button"
      class="btn btn-primary"
      :disabled="loading || saving || loadError !== '' || !dirty"
      @click="save"
    >
      {{ saving ? t('common.saving') : t('settings.saveSettings') }}
    </button>
  </Teleport>

  <div class="settings-page">
    <div v-if="loadError" class="inline-banner settings-load-error" role="alert">
      <span>
        {{ t('settings.loadFailed', { error: loadError }) }}
      </span>
      <button type="button" class="link-btn" :disabled="loading" @click="load">
        {{ loading ? t('common.retrying') : t('common.retry') }}
      </button>
    </div>

    <div v-if="banner" class="banner" :class="`banner-${banner.kind}`" role="status">
      <span class="banner-text">{{ banner.text }}</span>
      <button type="button" class="banner-close" :aria-label="t('settings.dismissBanner')" @click="banner = null">
        ×
      </button>
    </div>

    <div class="settings-sections">
      <section id="settings-language" class="card settings-card settings-language-card">
        <h2>{{ t('settings.language') }}</h2>
        <div class="form-grid">
          <div class="field">
            <select
              id="settings-locale"
              class="text-input"
              :value="locale"
              @change="onLocaleChange"
            >
              <option value="zh-CN">{{ t('settings.languageZh') }}</option>
              <option value="en">{{ t('settings.languageEn') }}</option>
            </select>
            <div class="hint">{{ t('settings.languageHint') }}</div>
          </div>
        </div>
      </section>

      <section id="settings-web" class="card settings-card">
        <div class="form-grid">
          <div class="field">
            <label class="field-label" for="settings-host">{{ t('settings.webHost') }}</label>
            <input
              id="settings-host"
              v-model="form.host"
              type="text"
              class="text-input"
              placeholder="::"
              :disabled="loading || saving || loadError !== ''"
            />
            <div class="hint">
              {{ t('settings.webHostHint') }}
            </div>
          </div>
          <div class="field">
            <label class="field-label" for="settings-port">{{ t('settings.port') }}</label>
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
            <label class="field-label" for="settings-log-level">{{ t('settings.logLevel') }}</label>
            <select
              id="settings-log-level"
              v-model="form.logLevel"
              class="text-input"
              :disabled="loading || saving || loadError !== ''"
            >
              <option v-for="level in LOG_LEVELS" :key="level.value" :value="level.value">
                {{ t(level.labelKey) }}
              </option>
            </select>
          </div>
        </div>
      </section>

      <section id="settings-incr" class="card settings-card settings-incr-card">
        <h2>{{ t('settings.incremental') }}</h2>
        <div class="form-grid">
          <div class="field">
            <label class="check-row" for="settings-incr-seal-async">
              <input
                id="settings-incr-seal-async"
                v-model="form.incrSealAsync"
                type="checkbox"
                :disabled="loading || saving || loadError !== ''"
              />
              <span>{{ t('settings.sealAsync') }}</span>
            </label>
            <div class="hint">
              {{ t('settings.sealAsyncHintOff') }}<br />
              {{ t('settings.sealAsyncHintOn') }}
            </div>
          </div>
        </div>
      </section>

      <section id="settings-update" class="card settings-card settings-update-card">
        <div class="card-h settings-update-head">
          <h2>{{ t('settings.checkUpdate') }}</h2>
          <div class="settings-update-actions">
            <span class="hint">{{
              t('settings.currentVersion', { version: currentVersionText })
            }}</span>
            <button
              type="button"
              class="btn"
              :disabled="updateChecking"
              @click="checkForUpdate"
            >
              {{ updateChecking ? t('settings.checking') : t('settings.checkUpdate') }}
            </button>
          </div>
        </div>

        <div class="field settings-update-prerelease">
          <div class="hint">
            {{ t('settings.prereleaseHint') }}
          </div>
          <label class="check-row" for="settings-update-prerelease">
            <input
              id="settings-update-prerelease"
              :checked="form.updatePrerelease"
              type="checkbox"
              :disabled="loading || saving || prereleaseSaving || loadError !== ''"
              @change="onPrereleaseChange"
            />
            <span>{{ t('settings.prerelease') }}</span>
          </label>
        </div>

        <div v-if="updateStaleHint" class="hint" role="status">{{ updateStaleHint }}</div>

        <div class="field settings-update-source">
          <span class="field-label">{{ t('settings.updateSource') }}</span>
          <div class="update-source-options" role="radiogroup" :aria-label="t('settings.updateSource')">
            <label class="check-row" for="settings-update-source-gitee">
              <input
                id="settings-update-source-gitee"
                v-model="updateSource"
                type="radio"
                name="update-source"
                value="gitee"
                :disabled="updateApplying || updateDownloading"
              />
              <span>{{ t('settings.gitee') }}</span>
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
              <span>{{ t('settings.github') }}</span>
            </label>
          </div>
          <div class="hint">{{ t('settings.updateSourceHint') }}</div>
        </div>

        <div v-if="updateError" class="field-error" role="alert">
          {{ t('settings.checkFailed', { error: updateError }) }}
        </div>

        <div v-else-if="updateResult" class="update-result">
          <template v-if="updateResult.status === 'update_available'">
            <p class="update-title">
              {{ t('settings.newVersion', { version: displayVersion(updateResult.latest_version) }) }}
            </p>
            <p v-if="formatPublishedAt(updateResult.published_at) !== ''" class="hint">
              {{ t('settings.publishedAt', { time: formatPublishedAt(updateResult.published_at) }) }}
            </p>
            <pre
              v-if="updateResult.release_notes.trim() !== ''"
              class="update-notes"
            >{{ updateResult.release_notes }}</pre>
            <div class="update-download">
              <button
                type="button"
                class="btn btn-primary"
                :disabled="updateApplying || updateDownloading"
                @click="runApplyUpdate"
              >
                {{ updateApplying ? t('settings.autoUpdating') : t('settings.autoUpdate') }}
              </button>
              <button
                type="button"
                class="btn"
                :disabled="updateApplying || updateDownloading"
                @click="runDownloadUpdate"
              >
                {{ updateDownloading ? t('settings.downloading') : t('settings.downloadNew') }}
              </button>
            </div>
            <p class="hint">{{
              t('settings.currentSource', {
                source: updateSource === 'gitee' ? t('settings.gitee') : t('settings.github'),
              })
            }}</p>
          </template>
          <p v-else-if="updateResult.status === 'up_to_date'" class="update-title">
            {{ t('settings.upToDate') }}
          </p>
          <p v-else-if="updateResult.status === 'no_releases'" class="update-title">
            {{ t('settings.noReleases') }}
          </p>
          <p v-else class="update-title">{{ t('settings.devVersion') }}</p>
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
          <h2>{{ t('settings.yamlTitle') }}</h2>
          <div class="settings-yaml-actions">
            <button
              type="button"
              class="btn"
              :disabled="exporting || loading"
              :title="t('settings.exportAllTitle')"
              :aria-label="t('settings.exportAllTitle')"
              @click="downloadConfig"
            >
              {{ exporting ? t('settings.exporting') : t('settings.exportYaml') }}
            </button>
            <button
              type="button"
              class="btn btn-ghost"
              :disabled="importing"
              @click="chooseImportFile"
            >
              {{ t('settings.chooseYaml') }}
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
              {{ importing ? t('settings.importing') : t('settings.importTasks') }}
            </button>
            <button
              type="button"
              class="link-btn"
              :disabled="importing || importText === ''"
              @click="clearImport"
            >
              {{ t('settings.clear') }}
            </button>
          </div>
        </div>

        <textarea
          v-model="importText"
          class="text-input yaml-text"
          rows="8"
          spellcheck="false"
          :placeholder="t('settings.yamlPlaceholder')"
          :disabled="importing"
        ></textarea>
        <div v-if="importError" class="field-error" role="alert">{{ importError }}</div>

        <div v-if="importResult" class="import-report">
          <p class="hint">
            {{
              t('settings.importSummary', {
                success: importResult.imported.length,
                failed: importResult.errors.length,
              })
            }}
          </p>
          <ul v-if="importResult.imported.length">
            <li v-for="item in importResult.imported" :key="item.id">
              {{ item.id }} ·
              {{ item.action === 'created' ? t('settings.created') : t('settings.updated') }}
            </li>
          </ul>
          <ul v-if="importResult.errors.length" class="import-errors">
            <li v-for="item in importResult.errors" :key="`${item.id}|${item.error}`">
              {{ item.id === '' ? t('settings.noId') : item.id }}：{{ item.error }}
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

/* 左列纵向堆叠：界面语言 → Web/端口 → 日志级别 → 增量备份 → 检查更新 */
#settings-language {
  grid-column: 1;
  grid-row: 1;
}

#settings-web {
  grid-column: 1;
  grid-row: 2;
}

#settings-logs {
  grid-column: 1;
  grid-row: 3;
}

#settings-incr {
  grid-column: 1;
  grid-row: 4;
}

#settings-update {
  grid-column: 1;
  grid-row: 5;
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

.settings-incr-card h2,
.settings-language-card h2 {
  margin: 0;
  font-size: 13px;
  font-weight: 600;
  color: var(--text);
}

.settings-language-card .form-grid,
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
  grid-row: 1 / span 5;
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

  /* 单列时恢复自然流：左列五张按顺序堆叠，yaml 卡片排最后 */
  #settings-language,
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
