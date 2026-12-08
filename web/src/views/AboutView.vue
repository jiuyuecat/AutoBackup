<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import AppIcon from '../components/AppIcon.vue'
import { fetchVersion } from '../api/client'

const version = ref('')
const versionState = ref<'loading' | 'ok' | 'error'>('loading')

const buildTime = __BUILD_TIME__
const browser = navigator.userAgent
const repository = 'http://jy.jiuyuecat.top:30000/jiuyuecat/AutoBackup'

const modeLabel = computed(() => {
  switch (import.meta.env.MODE) {
    case 'production':
      return '生产构建'
    case 'development':
      return '开发预览'
    default:
      return import.meta.env.MODE
  }
})

const versionText = computed(() => {
  if (versionState.value === 'loading') return '读取中…'
  if (version.value === '') return '—'
  return version.value
})

const buildTimeText = computed(() => {
  const date = new Date(buildTime)
  if (Number.isNaN(date.getTime())) return buildTime
  return date.toLocaleString('zh-CN', { hour12: false })
})

const features = [
  { title: '全量备份', text: '完整 zip 打包，保留原命名、原子改名与保留份数清理。' },
  { title: '增量备份', text: 'Duplicati 式块级去重，dblock / dindex / dlist 卷与每任务 SQLite 索引。' },
  { title: '完整恢复', text: '按版本浏览文件树，整版本或勾选路径恢复到指定目录。' },
  { title: '实时状态', text: 'SSE 推送运行进度，日志页合并历史与实时日志并支持筛选。' },
  { title: '本地优先', text: '任务配置只存 SQLite，备份与恢复都在本地磁盘完成。' },
  { title: '双端运行', text: 'Windows 与 Linux amd64 单文件可执行程序，无 cgo、无外部依赖。' },
]

onMounted(async () => {
  try {
    version.value = await fetchVersion()
    versionState.value = 'ok'
  } catch {
    versionState.value = 'error'
  }
})
</script>

<template>
  <div class="about-page">
    <section class="card about-hero">
      <span class="about-logo" aria-hidden="true">
        <AppIcon name="shield" :size="34" :stroke-width="1.5" />
      </span>
      <div class="about-hero-copy">
        <h1>AutoBackup</h1>
        <p>自动备份 · Windows / Linux · 本地存储 · 单文件 WebUI</p>
        <div class="about-badges">
          <span class="about-version">v{{ versionText }}</span>
          <span class="about-badge">Go</span>
          <span class="about-badge">Vue 3</span>
          <span class="about-badge">SQLite</span>
          <span class="about-badge">SSE</span>
        </div>
      </div>
      <div class="about-hero-actions">
        <RouterLink to="/tasks/new" class="btn btn-primary">
          <AppIcon name="plus" :size="14" />
          新建备份
        </RouterLink>
        <RouterLink to="/logs" class="btn btn-ghost">
          <AppIcon name="logs" :size="14" />
          查看日志
        </RouterLink>
      </div>
    </section>

    <div class="about-grid">
      <section class="card" aria-labelledby="about-version-title">
        <div class="card-h">
          <h2 id="about-version-title">版本与运行信息</h2>
        </div>
        <dl class="about-dl">
          <div>
            <dt>后端版本</dt>
            <dd class="about-dl-value">
              {{ versionText }}
              <span v-if="versionState === 'error'" class="about-error">无法读取 /api/version</span>
            </dd>
          </div>
          <div>
            <dt>版本接口</dt>
            <dd class="about-mono">/api/version</dd>
          </div>
          <div>
            <dt>前端构建</dt>
            <dd class="about-mono">{{ buildTimeText }}</dd>
          </div>
          <div>
            <dt>构建模式</dt>
            <dd>{{ modeLabel }}</dd>
          </div>
          <div class="about-dl-wide">
            <dt>浏览器环境</dt>
            <dd class="about-ua">{{ browser }}</dd>
          </div>
        </dl>
      </section>

      <section class="card" aria-labelledby="about-build-title">
        <div class="card-h">
          <h2 id="about-build-title">构建信息</h2>
        </div>
        <dl class="about-dl">
          <div>
            <dt>后端</dt>
            <dd>Go 单文件可执行程序</dd>
          </div>
          <div>
            <dt>目标平台</dt>
            <dd>Windows amd64 · Linux amd64</dd>
          </div>
          <div>
            <dt>数据库</dt>
            <dd>SQLite（modernc.org/sqlite，无 cgo）</dd>
          </div>
          <div>
            <dt>前端</dt>
            <dd>Vue 3 + Vite + SSE</dd>
          </div>
          <div>
            <dt>界面</dt>
            <dd>Duplicati 风格深色主题</dd>
          </div>
          <div>
            <dt>运行方式</dt>
            <dd>本地 Web 服务，浏览器访问</dd>
          </div>
        </dl>
      </section>
    </div>

    <section class="card" aria-labelledby="about-features-title">
      <div class="card-h">
        <h2 id="about-features-title">功能说明</h2>
        <span class="hint">v1 边界：仅本地磁盘，不做加密、远端后端、VSS 与 USN journal。</span>
      </div>
      <ul class="about-features">
        <li v-for="feature in features" :key="feature.title">
          <span class="about-check"><AppIcon name="check" :size="13" :stroke-width="2.2" /></span>
          <span class="about-feature-copy">
            <strong>{{ feature.title }}</strong>
            <span>{{ feature.text }}</span>
          </span>
        </li>
      </ul>
    </section>

    <section class="card" aria-labelledby="about-links-title">
      <div class="card-h">
        <h2 id="about-links-title">链接</h2>
      </div>
      <div class="about-links">
        <a :href="repository" class="about-link" target="_blank" rel="noreferrer">
          <AppIcon name="external" :size="14" />
          <span>
            <strong>项目仓库</strong>
            <span class="about-link-url">{{ repository }}</span>
          </span>
        </a>
        <a
          href="https://www.duplicati.com"
          class="about-link"
          target="_blank"
          rel="noreferrer"
        >
          <AppIcon name="external" :size="14" />
          <span>
            <strong>Duplicati</strong>
            <span class="about-link-url">WebUI 交互与视觉参考</span>
          </span>
        </a>
        <RouterLink to="/logs" class="about-link">
          <AppIcon name="logs" :size="14" />
          <span>
            <strong>运行日志</strong>
            <span class="about-link-url">查看历史与实时日志</span>
          </span>
        </RouterLink>
        <RouterLink to="/settings" class="about-link">
          <AppIcon name="settings" :size="14" />
          <span>
            <strong>设置</strong>
            <span class="about-link-url">服务、调度、界面与配置导入导出</span>
          </span>
        </RouterLink>
      </div>
    </section>

    <p class="about-foot">
      AutoBackup · 本地备份工具 · 数据始终保存在你的磁盘上。
    </p>
  </div>
</template>

<style scoped>
.about-page {
  display: flex;
  flex-direction: column;
  gap: 14px;
  max-width: 1040px;
  width: 100%;
  margin: 0 auto;
}

.about-hero {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 16px;
  padding: 22px 20px;
  background:
    radial-gradient(600px 160px at 8% 0%, rgba(74, 158, 255, 0.12), transparent 70%),
    var(--panel);
}

.about-logo {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 62px;
  height: 62px;
  border: 1px solid #3a7ba0;
  border-radius: 8px;
  background: linear-gradient(135deg, #2a89c0, #1d5f8a);
  color: #f2f9ff;
  box-shadow: 0 1px 0 rgba(255, 255, 255, 0.14) inset;
}

.about-hero-copy {
  flex: 1 1 320px;
  min-width: 0;
}

.about-hero-copy h1 {
  margin: 0;
  color: #f2f2f2;
  font-size: 26px;
  font-weight: 600;
  letter-spacing: 0.4px;
}

.about-hero-copy p {
  margin: 3px 0 8px;
  color: var(--muted);
  font-size: 12px;
}

.about-badges {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.about-version {
  padding: 2px 9px;
  border: 1px solid rgba(74, 158, 255, 0.45);
  border-radius: 3px;
  background: var(--accent-soft);
  color: var(--accent-2);
  font-family: var(--mono);
  font-size: 11.5px;
}

.about-badge {
  padding: 1px 7px;
  border: 1px solid var(--border);
  border-radius: 3px;
  background: var(--panel-2);
  color: var(--muted);
  font-size: 10.5px;
}

.about-hero-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.about-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 14px;
}

.about-dl {
  display: flex;
  flex-direction: column;
  gap: 9px;
  margin: 0;
}

.about-dl > div {
  display: grid;
  grid-template-columns: 92px minmax(0, 1fr);
  gap: 10px;
  padding-bottom: 8px;
  border-bottom: 1px solid var(--border-soft);
}

.about-dl > div:last-child {
  padding-bottom: 0;
  border-bottom: 0;
}

.about-dl-wide {
  grid-template-columns: 92px minmax(0, 1fr);
}

.about-dl dt {
  color: var(--muted);
  font-size: 11px;
}

.about-dl dd {
  margin: 0;
  color: var(--text);
  font-size: 12px;
  word-break: break-word;
}

.about-dl-value {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 8px;
}

.about-error {
  color: var(--warn);
  font-size: 10.5px;
}

.about-mono {
  font-family: var(--mono);
  font-size: 11px;
}

.about-ua {
  color: var(--muted) !important;
  font-family: var(--mono);
  font-size: 10.5px !important;
  word-break: break-all;
}

.about-features {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px 18px;
  margin: 0;
  padding: 0;
  list-style: none;
}

.about-features li {
  display: flex;
  align-items: flex-start;
  gap: 9px;
  min-width: 0;
}

.about-check {
  display: grid;
  place-items: center;
  flex-shrink: 0;
  width: 20px;
  height: 20px;
  margin-top: 1px;
  border: 1px solid rgba(108, 192, 112, 0.45);
  border-radius: 50%;
  background: rgba(108, 192, 112, 0.1);
  color: var(--ok);
}

.about-feature-copy {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
}

.about-feature-copy strong {
  color: var(--text);
  font-size: 12px;
  font-weight: 600;
}

.about-feature-copy span {
  color: var(--muted);
  font-size: 11px;
}

.about-links {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 9px;
}

.about-link {
  display: flex;
  align-items: flex-start;
  gap: 9px;
  min-width: 0;
  padding: 9px 11px;
  border: 1px solid var(--border);
  border-radius: 4px;
  background: var(--panel-2);
  color: var(--text);
}

.about-link:hover {
  border-color: rgba(74, 158, 255, 0.55);
  background: var(--accent-soft);
  color: var(--text);
}

.about-link > span {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
}

.about-link strong {
  font-size: 12px;
  font-weight: 600;
}

.about-link-url {
  overflow: hidden;
  color: var(--muted);
  font-size: 10.5px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.about-foot {
  margin: 0;
  padding: 2px 0 0;
  color: #77777d;
  font-size: 10.5px;
  text-align: center;
}

@media (max-width: 900px) {
  .about-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  .about-features {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: 560px) {
  .about-hero {
    padding: 16px;
  }

  .about-logo {
    width: 48px;
    height: 48px;
  }

  .about-hero-copy h1 {
    font-size: 22px;
  }

  .about-hero-actions {
    width: 100%;
  }

  .about-hero-actions .btn {
    flex: 1;
  }

  .about-dl > div,
  .about-dl-wide {
    grid-template-columns: minmax(0, 1fr);
    gap: 2px;
  }
}
</style>
