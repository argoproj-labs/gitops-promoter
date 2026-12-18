import '@lib/styles/main.scss';

import React, { StrictMode } from 'react';
import ReactDOM from 'react-dom';
import { createRoot } from 'react-dom/client';
import { registerCommitStatusPlugin } from '@shared/components/plugins';
import App from './App';

window.React = React;
window.ReactDOM = ReactDOM as unknown as typeof window.ReactDOM;
window.promoterPluginsAPI = { registerCommitStatusPlugin };

const pluginsScript = document.createElement('script');
pluginsScript.src = '/plugins.js';
document.head.appendChild(pluginsScript);

const rootEl = document.getElementById('root');
if (rootEl) {
  createRoot(rootEl).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}
