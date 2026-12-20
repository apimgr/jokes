'use strict';

(() => {
    const root = document.getElementById('swagger-ui');
    const message = document.getElementById('swagger-status');
    if (!root) return;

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

    if (typeof window.SwaggerUIBundle !== 'function') {
        if (message) message.textContent = root.dataset.unavailable;
        return;
    }
    window.SwaggerUIBundle({
        url: root.dataset.endpoint,
        dom_id: '#swagger-ui',
        deepLinking: true,
        filter: true,
        docExpansion: 'list',
        presets: [window.SwaggerUIBundle.presets.apis, window.SwaggerUIStandalonePreset],
        layout: 'StandaloneLayout',
        supportedSubmitMethods: ['get', 'post'],
    });
})();
