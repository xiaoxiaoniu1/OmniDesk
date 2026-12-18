import { createRoot } from 'react-dom/client';
import App from './App';
import '@chatui/core/dist/index.css';
import './index.css';

const root = document.getElementById('root');
if (!root) {
  throw new Error('root element not found');
}

createRoot(root).render(<App />);
