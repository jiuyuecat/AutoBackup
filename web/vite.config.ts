import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { mockApiPlugin } from './dev/mock-api.ts'

// 构建产物固定写入 web/dist，由 Go 的 go:embed all:dist 打包。
// base 使用 "/"，因为程序总是从 Web 根路径提供静态资源。
export default defineConfig({
  base: '/',
  plugins: [vue(), mockApiPlugin()],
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
