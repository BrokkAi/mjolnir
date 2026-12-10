import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { startLanguage } from '@/l10n';
import { App } from './app/App';
import './styles/desktop.css';

const root = document.getElementById('root');
if (!root) throw new Error('Missing #root element');

// The first frame is drawn in the language this window showed last; a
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
