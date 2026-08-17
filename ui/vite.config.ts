import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// Dev flow (design §4.6): Vite serves the app with HMR and proxies API + WS
// to the tarp daemon; release flow is `vite build` -> dist/ -> go:embed.
// Proxy ref: https://vite.dev/config/server-options#server-proxy
export default defineConfig({
  plugins: [react()],
  build: { outDir: 'dist' },
  server: {
    proxy: {
      '/api': 'http://127.0.0.1:7170',
      '/ws': { target: 'ws://127.0.0.1:7170', ws: true },
    },
  },
})
