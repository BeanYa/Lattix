import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import path from 'path'

const apiProxyTarget = process.env.VITE_API_PROXY_TARGET || 'http://localhost:8080'

// https://vite.dev/config/
export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: [{ find: '@', replacement: path.resolve(__dirname, './src') }],
  },
  build: {
    rollupOptions: {
      output: {
        // 隔离重依赖与按需加载的库，避免 ECharts/qrcode 被并入首屏或路由公共块。
        manualChunks(id) {
          if (/[\\/]node_modules[\\/](echarts|zrender)[\\/]/.test(id)) return 'echarts'
          if (/[\\/]node_modules[\\/](qrcode|dijkstrajs|pngjs|yargs)[\\/]/.test(id)) return 'qrcode'
          return undefined
        },
      },
    },
  },
  server: {
    proxy: {
      // The backend validates Origin against Host. Preserve the browser-facing
      // host during development so login has the same semantics as production.
      '/api': {
        target: apiProxyTarget,
        changeOrigin: false,
      },
      '/sub/': {
        target: apiProxyTarget,
        changeOrigin: false,
        bypass(request) {
          const url = new URL(request.url ?? '/', 'http://vite.local')
          const acceptsHTML = request.headers.accept?.includes('text/html')
          const isLandingPage = /^\/sub\/[^/]+\/?$/.test(url.pathname)
          if (acceptsHTML && isLandingPage && !url.searchParams.has('format')) {
            return '/index.html'
          }
        },
      },
    },
  },
})
