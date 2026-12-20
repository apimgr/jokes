'use strict';

(() => {
    const root = document.getElementById('graphiql');
    const message = document.getElementById('graphiql-status');
    if (!root) return;
    if (!window.GraphiQL || typeof window.GraphiQL.createFetcher !== 'function' || !window.React || !window.ReactDOM) {
        if (message) message.textContent = root.dataset.unavailable;
        return;
    }

    const values = new Map();
    const storage = {
        getItem(key) { return values.has(key) ? values.get(key) : null; },
        setItem(key, value) { values.set(key, String(value)); },
        removeItem(key) { values.delete(key); },
    };
    const theme = () => {
        const preference = document.body.dataset.theme || 'auto';
        if (preference === 'dark' || preference === 'light') return preference;
        return window.matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark';
    };
    const applyTheme = () => {
        root.classList.toggle('theme-dark', theme() === 'dark');
        root.classList.toggle('theme-light', theme() === 'light');
    };
    applyTheme();
    new MutationObserver(applyTheme).observe(document.body, { attributes: true, attributeFilter: ['data-theme'] });
    window.matchMedia('(prefers-color-scheme: light)').addEventListener('change', applyTheme);

    const fetcher = window.GraphiQL.createFetcher({ url: root.dataset.endpoint });
    const query = '{ categories }';
    const element = window.React.createElement(window.GraphiQL, {
        fetcher,
        defaultQuery: query,
        storage,
        shouldPersistHeaders: false,
    });
    window.ReactDOM.render(element, root);
    if (message) message.textContent = root.dataset.ready;
})();
