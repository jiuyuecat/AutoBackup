import { defineConfig } from 'vitest/config'
import { loadEnv } from 'vite'
import type { ProxyOptions } from 'vite'
import vue from '@vitejs/plugin-vue'
import { mockApiPlugin } from './dev/mock-api.ts'

// 构建产物固定写入 web/dist，由 Go 的 go:embed all:dist 打包。
// base 使用 "/"，因为程序总是从 Web 根路径提供静态资源。
//
// mock 默认启用，保证 `npm run dev` / `npm run preview` 可独立验收；
// 设置 AUTOBACKUP_MOCK_API=0 可关闭 mock，并把 /api 代理到
// AUTOBACKUP_API_PROXY（默认 http://127.0.0.1:8234 的真实后端）。
export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), '')
  const rawMock = (env.AUTOBACKUP_MOCK_API ?? '').toLowerCase()
  const mockEnabled = rawMock !== '0' && rawMock !== 'false'
  const apiTarget = env.AUTOBACKUP_API_PROXY || 'http://127.0.0.1:8234'
  const proxy: Record<string, ProxyOptions> | undefined = mockEnabled
    ? undefined
    : {
        '/api': {
          target: apiTarget,
          changeOrigin: true,
        },
      }

  return {
    base: '/',
    plugins: [vue(), ...(mockEnabled ? [mockApiPlugin()] : [])],
    build: {
      outDir: 'dist',
      emptyOutDir: true,
    },
    server: {
      host: '127.0.0.1',
      port: 5173,
      strictPort: true,
      ...(proxy === undefined ? {} : { proxy }),
    },
    preview: {
      host: '127.0.0.1',
      port: 4173,
      strictPort: true,
      ...(proxy === undefined ? {} : { proxy }),
    },
    // 纯函数单元测试在 node 环境运行，不引入 jsdom/happy-dom；
    // 只收集 src 下的 .test.ts，构建产物与 dev/ 不参与测试。
    test: {
      environment: 'node',
      include: ['src/**/*.test.ts'],
    },
  }
})
