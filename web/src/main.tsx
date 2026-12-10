import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { installChunkReloadListener } from './chunkReload';
import { startLanguage } from './l10n';
import './styles/app.css';

const root = document.getElementById('root');
if (!root) throw new Error('Missing #root element');

installChunkReloadListener();

// The first frame is drawn in the language this browser showed last; a
// catalog that cannot load leaves it English until the snapshot asks again.
void startLanguage()
  .catch(error => console.error('The interface language could not load', error))
  .finally(() => {
    createRoot(root).render(
      <StrictMode>
        <App />
      </StrictMode>,
    );
  });

// Registered after load so it never competes with the first paint. The worker
// caches hashed /assets/* and leaves /api/ and /auth/ alone.
if ('serviceWorker' in navigator) {
  window.addEventListener('load', () => {
    navigator.serviceWorker.register('/service-worker.js').catch(error => {
      console.warn('Service worker registration failed', error);
    });
  });
}
