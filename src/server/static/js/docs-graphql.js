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
    const query = '{ jokesCategories { category count } }';
    const element = window.React.createElement(window.GraphiQL, {
        fetcher,
        defaultQuery: query,
        storage,
        shouldPersistHeaders: false,
    });
    window.ReactDOM.render(element, root);
    const syncEditorAccess = () => {
        const label = root.getAttribute('aria-label');
        if (label) {
            root.querySelectorAll('.CodeMirror textarea').forEach((textarea) => {
                if (!textarea.getAttribute('aria-label')) textarea.setAttribute('aria-label', label);
            });
        }
        root.querySelectorAll('.graphiql-editor-tool').forEach((panel) => {
            const bounds = panel.getBoundingClientRect();
            const offscreen = bounds.right <= 0 || bounds.left >= window.innerWidth;
            if (panel.inert !== offscreen) panel.inert = offscreen;
            if (panel.getAttribute('aria-hidden') !== String(offscreen)) {
                panel.setAttribute('aria-hidden', String(offscreen));
            }
        });
        root.querySelectorAll('.graphiql-plugin').forEach((panel) => {
            const bounds = panel.getBoundingClientRect();
            const offscreen = bounds.right <= 0 || bounds.left >= window.innerWidth;
            if (panel.inert !== offscreen) panel.inert = offscreen;
            if (panel.getAttribute('aria-hidden') !== String(offscreen)) {
                panel.setAttribute('aria-hidden', String(offscreen));
            }
        });
        root.querySelectorAll('.graphiql-tab').forEach((tab) => {
            const sessionButton = tab.querySelector('.graphiql-tab-button');
            if (tab.getAttribute('role') === 'tab' && sessionButton) {
                tab.setAttribute('role', 'presentation');
                tab.removeAttribute('tabindex');
                tab.removeAttribute('aria-selected');
            }
            if (sessionButton) {
                const active = tab.classList.contains('graphiql-tab-active');
                sessionButton.setAttribute('role', 'tab');
                sessionButton.setAttribute('aria-selected', String(active));
                sessionButton.setAttribute('tabindex', active ? '0' : '-1');
            }
        });
    };
    const editorObserver = new MutationObserver(() => window.requestAnimationFrame(syncEditorAccess));
    editorObserver.observe(root, { attributes: true, childList: true, subtree: true, attributeFilter: ['class', 'style'] });
    root.addEventListener('click', () => window.requestAnimationFrame(syncEditorAccess), true);
    window.addEventListener('resize', syncEditorAccess);
    syncEditorAccess();
    if (message) {
        message.textContent = root.dataset.ready;
        message.classList.add('graphql-status-ready');
    }
})();
