import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
// 0.18+ ships styles as a separate sheet.
// Ref: https://docs.excalidraw.com/docs/@excalidraw/excalidraw/integration
import '@excalidraw/excalidraw/index.css'
import App from './App'

const root = document.getElementById('root')
if (root === null) throw new Error('index.html must provide #root')
createRoot(root).render(
  <StrictMode>
    <App />
  </StrictMode>,
)
