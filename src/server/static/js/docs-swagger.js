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
    const labelDownloadURL = () => {
        const input = root.querySelector('#download-url-input');
        const heading = root.closest('section')?.querySelector('h2[id]');
        if (input && heading?.id && input.getAttribute('aria-labelledby') !== heading.id) {
            input.setAttribute('aria-labelledby', heading.id);
        }
        const filter = root.querySelector('.operation-filter-input');
        if (filter && !filter.getAttribute('aria-label')) filter.setAttribute('aria-label', root.dataset.filterLabel);
        for (const title of root.querySelectorAll('.info h1')) {
            const heading = document.createElement('h2');
            for (const attribute of title.attributes) heading.setAttribute(attribute.name, attribute.value);
            heading.append(...title.childNodes);
            title.replaceWith(heading);
        }
    };
    const controlsObserver = new MutationObserver(labelDownloadURL);
    controlsObserver.observe(root, { childList: true, subtree: true });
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
    labelDownloadURL();
})();
