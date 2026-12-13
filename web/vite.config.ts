import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { resolve } from 'path'

export default defineConfig({
  plugins: [vue()],
  resolve: {
    alias: {
      '@': resolve(__dirname, 'src')
    }
  },
  server: {
    port: 5173,
    proxy: {
      '/health': 'http://127.0.0.1:7863',
      '/panel': 'http://127.0.0.1:7863',
      '/accounts': 'http://127.0.0.1:7863',
      '/proxy': 'http://127.0.0.1:7863',
      '/usage': 'http://127.0.0.1:7863',
      '/settings': 'http://127.0.0.1:7863',
      '/realm': 'http://127.0.0.1:7863',
      '/scheduler': 'http://127.0.0.1:7863',
      '/logs': 'http://127.0.0.1:7863',
      '/tasks': 'http://127.0.0.1:7863',
      '/activity': 'http://127.0.0.1:7863',
      '/v1': 'http://127.0.0.1:7863',
      '/catalog': 'http://127.0.0.1:7863',
      '/shutdown': 'http://127.0.0.1:7863'
    }
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    chunkSizeWarningLimit: 900
  }
})
