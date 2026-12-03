import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import path from 'node:path'

// 开发时把 /api 代理到后端，避免跨域
export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  server: {
    // 默认只监听回环地址（Windows 上实际是 [::1]:5173），用本机局域网 IP 打不开。
    // 这里显式监听所有网卡，方便同网段的其他设备 / 手机调试。
    host: true,
    port: 5173,
    proxy: {
      '/api': {
        // 用 127.0.0.1 而不是 localhost：Windows 上 Node 解析 localhost 可能拿到 ::1，
        // 后端将来若只监听 127.0.0.1 时代理会连不上。
        target: 'http://127.0.0.1:8080',
        changeOrigin: true,
      },
    },
  },
})
