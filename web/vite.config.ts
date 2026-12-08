import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { mockApiPlugin } from './dev/mock-api.ts'

// 构建产物固定写入 web/dist，由 Go 的 go:embed all:dist 打包。
// base 使用 "/"，因为程序总是从 Web 根路径提供静态资源。
export default defineConfig({
  base: '/',
  plugins: [vue(), mockApiPlugin()],
  // About 页面展示前端构建时间；由构建时注入，避免运行时伪造。
  define: {
    __BUILD_TIME__: JSON.stringify(new Date().toISOString()),
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
  },
  server: {
    host: '127.0.0.1',
    port: 5173,
    strictPort: true,
  },
  preview: {
    host: '127.0.0.1',
    port: 4173,
    strictPort: true,
  },
})
