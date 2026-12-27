'use strict';

const toastTimers = new Map();
const toastQueue = [];
let nextToastID = 1;

function toastDuration(type) {
    const field = type === 'warning' ? 'toastWarningDuration' : 'toastDuration';
    const raw = document.body?.dataset[field];
    const seconds = raw === undefined || raw === '' ? (type === 'warning' ? 5 : 3) : Number.parseFloat(raw);
    return Number.isFinite(seconds) && seconds >= 0 ? seconds * 1000 : (type === 'warning' ? 5000 : 3000);
}

function presentNextToast() {
    const container = document.getElementById('toast-container');
    if (!container) return;
    while (toastQueue.length && container.querySelectorAll('[data-js-toast]:not([data-js-toast-removing])').length < 5) {
        const id = toastQueue.shift();
        const state = toastTimers.get(id);
        if (!state) continue;
        state.shown = true;
        container.prepend(state.toast);
        if (state.duration > 0) startToastTimer(state.toast, state.duration);
    }
}

function dismissToast(id) {
    const key = String(id);
    const state = toastTimers.get(key);
    if (!state || state.toast.dataset.jsToastRemoving !== undefined) return;
    if (state.timer) window.clearTimeout(state.timer);
    if (!state.shown) {
        const index = toastQueue.indexOf(key);
        if (index >= 0) toastQueue.splice(index, 1);
        toastTimers.delete(key);
        presentNextToast();
        return;
    }
    state.toast.classList.add('toast-removing');
    state.toast.dataset.jsToastRemoving = '';
    window.setTimeout(() => {
        state.toast.remove();
        toastTimers.delete(key);
        presentNextToast();
    }, 250);
}

function dismissAllToasts() {
    for (const id of [...toastTimers.keys()]) dismissToast(id);
    toastQueue.length = 0;
}

function startToastTimer(toast, duration) {
    const state = toastTimers.get(toast.dataset.toastId);
    if (!state || duration <= 0) return;
    state.remaining = duration;
    state.deadline = Date.now() + duration;
    state.timer = window.setTimeout(() => dismissToast(toast.dataset.toastId), duration);
}

function registerToast(toast, duration) {
    const id = toast.dataset.toastId || `toast-${nextToastID++}`;
    toast.dataset.toastId = id;
    toastTimers.set(id, { toast, timer: null, remaining: duration, deadline: 0, duration, shown: false });
    toast.addEventListener('click', () => dismissToast(id));
    toast.addEventListener('mouseenter', () => {
        const state = toastTimers.get(id);
        if (!state?.timer) return;
        window.clearTimeout(state.timer);
        state.timer = null;
        state.remaining = Math.max(0, state.deadline - Date.now());
    });
    toast.addEventListener('mouseleave', () => {
        const state = toastTimers.get(id);
        if (!state || state.timer || state.duration <= 0) return;
        if (state.remaining <= 0) {
            dismissToast(id);
            return;
        }
        startToastTimer(toast, state.remaining);
    });
    const container = document.getElementById('toast-container');
    if (container && container.querySelectorAll('[data-js-toast]:not([data-js-toast-removing])').length >= 5) {
        toastQueue.push(id);
    } else {
        const target = document.getElementById('toast-container');
        if (target && !toast.isConnected) target.prepend(toast);
        toastTimers.get(id).shown = true;
        if (duration > 0) startToastTimer(toast, duration);
    }
    return id;
}

function showToast(message, type = 'info') {
    const container = document.getElementById('toast-container');
    if (!container || typeof message !== 'string' || !message.trim()) return '';
    const variant = ['success', 'warning', 'error', 'info'].includes(type) ? type : 'info';
    const toast = document.createElement('div');
    toast.className = `toast toast-${variant}`;
    toast.dataset.jsToast = '';
    toast.dataset.toastType = variant;
    toast.setAttribute('role', 'alert');
    toast.setAttribute('aria-live', 'polite');
    const icon = document.createElement('span');
    icon.className = 'toast-icon';
    icon.setAttribute('aria-hidden', 'true');
    icon.textContent = ({ success: '✓', warning: '⚠', error: '✗', info: 'ℹ' })[variant];
    const text = document.createElement('span');
    text.className = 'toast-message';
    text.textContent = message;
    const close = document.createElement('button');
    close.className = 'toast-close';
    close.type = 'button';
    close.dataset.jsToastDismiss = '';
    close.setAttribute('aria-label', document.body.dataset.dismissNotification);
    close.textContent = '×';
    toast.append(icon, text, close);
    const duration = variant === 'error' ? 0 : toastDuration(variant);
    if (duration > 0) {
        const progress = document.createElement('span');
        progress.className = 'toast-progress';
        progress.dataset.jsToastProgress = '';
        progress.setAttribute('aria-hidden', 'true');
        toast.append(progress);
    }
    return registerToast(toast, duration);
}

window.showToast = showToast;
window.dismissToast = dismissToast;
window.dismissAllToasts = dismissAllToasts;

document.querySelectorAll('#toast-container [data-js-toast]').forEach((toast) => {
    const type = toast.dataset.toastType || 'info';
    registerToast(toast, type === 'error' ? 0 : toastDuration(type));
});

document.addEventListener('keydown', (event) => {
    if (event.key === 'Escape') {
        const top = document.querySelector('#toast-container [data-js-toast]:not([data-js-toast-removing])');
        if (top) dismissToast(top.dataset.toastId || '');
    }
});

function copyText(value) {
    if (navigator.clipboard && window.isSecureContext) {
        return navigator.clipboard.writeText(value);
    }
    const temporary = document.createElement('textarea');
    temporary.value = value;
    temporary.setAttribute('readonly', '');
    temporary.className = 'visually-hidden';
    document.body.append(temporary);
    temporary.select();
    const copied = document.execCommand('copy');
    temporary.remove();
    return copied ? Promise.resolve() : Promise.reject(new Error('Copy unavailable'));
}

const copyResetTimers = new WeakMap();
const copyOriginalContent = new WeakMap();
document.querySelectorAll('[data-js-copy]').forEach((button) => {
    button.addEventListener('click', async () => {
        const selector = button.dataset.clipboardTarget || button.dataset.copy;
        if (!selector) return;
        const target = selector.startsWith('#') ? document.querySelector(selector) : null;
        const value = target ? ('value' in target ? target.value : target.textContent) : selector;
        const feedback = button.parentElement.querySelector('[data-js-copy-feedback]');
        if (!copyOriginalContent.has(button)) {
            copyOriginalContent.set(button, Array.from(button.childNodes, (node) => node.cloneNode(true)));
        }
        const resetButton = () => {
            button.replaceChildren(...copyOriginalContent.get(button));
            copyOriginalContent.delete(button);
            copyResetTimers.delete(button);
            button.classList.remove('copied');
            if (feedback) feedback.textContent = '';
        };
        try {
            await copyText(value);
            button.replaceChildren(document.createTextNode(`✓ ${button.dataset.copiedLabel || document.body.dataset.copiedLabel}`));
            button.classList.add('copied');
            if (feedback) feedback.textContent = button.dataset.copiedLabel || document.body.dataset.copiedLabel;
            window.clearTimeout(copyResetTimers.get(button));
            copyResetTimers.set(button, window.setTimeout(resetButton, 2000));
        } catch {
            button.textContent = button.dataset.copyFailedLabel || document.body.dataset.copyFailedLabel;
            if (feedback) feedback.textContent = button.dataset.copyFailedLabel || document.body.dataset.copyUnavailableLabel;
            window.clearTimeout(copyResetTimers.get(button));
            copyResetTimers.set(button, window.setTimeout(resetButton, 2000));
        }
    });
});

document.querySelectorAll('[data-js-gallery-dialog-target]').forEach((trigger) => {
    trigger.addEventListener('click', () => {
        const dialog = document.querySelector(trigger.getAttribute('data-js-gallery-dialog-target'));
        if (dialog instanceof HTMLDialogElement && !dialog.open) dialog.showModal();
    });
});

document.querySelectorAll('input[data-js-gallery-indeterminate="true"]').forEach((input) => {
    input.indeterminate = true;
});

document.querySelectorAll('[data-js-modal]').forEach((dialog) => {
    dialog.addEventListener('click', (event) => {
        if (event.target === dialog) dialog.close();
    });
    dialog.addEventListener('keydown', (event) => {
        if (event.key !== 'Tab' || !dialog.open || !dialog.matches(':modal')) return;
        const focusable = [...dialog.querySelectorAll('a[href], button:not(:disabled), input:not(:disabled):not([type="hidden"]), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex="-1"])')]
            .filter((element) => element.getClientRects().length > 0 && getComputedStyle(element).visibility !== 'hidden' && !element.closest('[inert], [aria-hidden="true"]'));
        if (focusable.length === 0) {
            event.preventDefault();
            dialog.focus();
            return;
        }
        const currentIndex = focusable.indexOf(dialog.ownerDocument.activeElement);
        const nextIndex = currentIndex + (event.shiftKey ? -1 : 1);
        if (currentIndex < 0 || nextIndex < 0 || nextIndex >= focusable.length) {
            event.preventDefault();
            const index = currentIndex < 0 ? (event.shiftKey ? focusable.length - 1 : 0) : event.shiftKey ? focusable.length - 1 : 0;
            focusable[index].focus();
        }
    }, true);
});

const cookiePreferencesDialog = document.getElementById('cookie-preferences-modal');
if (cookiePreferencesDialog instanceof HTMLDialogElement) {
    document.querySelectorAll('[data-js-cookie-preferences]').forEach((trigger) => {
        trigger.addEventListener('click', (event) => {
            event.preventDefault();
            if (typeof cookiePreferencesDialog.showModal === 'function') {
                cookiePreferencesDialog.showModal();
            } else {
                cookiePreferencesDialog.setAttribute('open', '');
            }
        });
    });
}

const offlineIndicator = document.getElementById('offline-indicator');
let reconnecting = false;
function updateOfflineState() {
    if (!offlineIndicator) return;
    const offline = !navigator.onLine;
    offlineIndicator.hidden = !offline && !reconnecting;
    offlineIndicator.textContent = reconnecting
        ? offlineIndicator.dataset.reconnectingLabel
        : offlineIndicator.dataset.offlineLabel;
}
function setReconnecting(value) {
    reconnecting = value;
    updateOfflineState();
}

window.addEventListener('online', updateOfflineState);
window.addEventListener('offline', updateOfflineState);
updateOfflineState();

document.querySelectorAll('[data-js-dismiss-announcement]').forEach((form) => {
    form.addEventListener('submit', (event) => {
        event.preventDefault();
        const id = form.elements.id?.value;
        if (!id) return;
        const match = document.cookie.match(/(?:^|;\s*)dismissed_announcements=([^;]*)/);
        let ids = [];
        if (match) {
            try {
                ids = decodeURIComponent(match[1]).split(',').filter(Boolean);
            } catch {
                ids = [];
            }
        }
        if (!ids.includes(id)) ids.push(id);
        const secure = window.location.protocol === 'https:' ? '; Secure' : '';
        document.cookie = `dismissed_announcements=${encodeURIComponent(ids.join(','))}; path=/; max-age=${60 * 60 * 24 * 365}; SameSite=Lax${secure}`;
        form.closest('[data-js-announcement]')?.remove();
    });
});

const THEME_CYCLE = ['dark', 'light', 'auto'];
function currentTheme() {
    if (document.documentElement.classList.contains('theme-dark')) return 'dark';
    if (document.documentElement.classList.contains('theme-light')) return 'light';
    return 'auto';
}

document.querySelectorAll('[data-js-theme-toggle]').forEach((form) => {
    form.addEventListener('submit', () => {
        const current = currentTheme();
        const next = THEME_CYCLE[(THEME_CYCLE.indexOf(current) + 1) % THEME_CYCLE.length];
        document.documentElement.classList.remove('theme-dark', 'theme-light', 'theme-auto');
        document.documentElement.classList.add(`theme-${next}`);
        document.body.dataset.theme = next;
        const themeField = form.elements.namedItem('theme');
        if (themeField) themeField.value = next;
    });
});

function sendOfflineStrings(worker) {
    if (!worker || !document.body) return;
    const offlineVariant = document.querySelector('meta[name="offline-variant"]')?.content || '';
    if (/^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(offlineVariant)) {
        worker.postMessage({ type: 'OFFLINE_VARIANT', variant: offlineVariant });
    }
    worker.postMessage({
        type: 'OFFLINE_STRINGS',
        strings: {
            lang: document.documentElement.lang || 'en',
            dir: document.documentElement.dir || 'ltr',
            title: document.body.dataset.offlineTitle || 'Offline',
            heading: document.body.dataset.offlineHeading || 'You are offline',
            message: document.body.dataset.offlineMessage || 'This page could not be loaded. Check your connection and try again.',
            siteNotResponding: document.body.dataset.offlineOnlineMessage || 'The site did not respond. Trying again…',
            home: document.body.dataset.offlineHome || 'Home',
            reload: document.body.dataset.offlineReload || 'Reload'
        }
    });
}

const bootRecoveryKey = 'jokes_recovered';
const bootOfflineStringsKey = `${bootRecoveryKey}_offline_strings`;

function workerCachePrefix(basePath) {
    const normalized = String(basePath || '').replace(/\/+$/, '') || '/';
    return `jokes-cache-${encodeURIComponent(normalized)}-`;
}
function workerStringsCacheName(basePath) {
    const normalized = String(basePath || '').replace(/\/+$/, '') || '/';
    return `jokes-offline-strings-${encodeURIComponent(normalized)}`;
}

function isInstalledApp() {
    return window.matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
}

async function removeServiceWorkers(baseURL = '/') {
    let scopedURL;
    try {
        scopedURL = new URL(baseURL, window.location.origin);
        scopedURL.pathname = `${scopedURL.pathname.replace(/\/+$/, '')}/`;
    } catch {
        return;
    }
    const cleanup = [];
    if (navigator.serviceWorker?.getRegistrations) {
        cleanup.push(navigator.serviceWorker.getRegistrations().then((registrations) =>
            Promise.allSettled(registrations.filter((registration) => {
                try {
                    const scope = new URL(registration.scope);
                    return scope.origin === scopedURL.origin && scope.pathname === scopedURL.pathname;
                } catch {
                    return false;
                }
            }).map((registration) => registration.unregister()))));
    }
    if (window.caches?.keys) {
        const cachePrefix = workerCachePrefix(scopedURL.pathname);
        const stringsCache = workerStringsCacheName(scopedURL.pathname);
        cleanup.push(window.caches.keys().then((keys) =>
            Promise.allSettled(keys.filter((key) => key.startsWith(cachePrefix) || key === stringsCache)
                .map((key) => window.caches.delete(key)))));
    }
    await Promise.allSettled(cleanup);
}

const defaultBootOfflineStrings = {
    lang: 'en',
    dir: 'ltr',
    title: 'Offline',
    heading: 'You are offline',
    message: 'This page could not be loaded. Check your connection and try again.',
    siteNotResponding: 'The site did not respond. Trying again…',
    home: 'Home',
    reload: 'Reload'
};
let bootOfflineStrings = { ...defaultBootOfflineStrings };

function validOfflineStrings(value) {
    if (!value || typeof value !== 'object') return null;
    const text = (candidate, fallback) => typeof candidate === 'string' && candidate.trim() && candidate.length <= 300
        ? candidate.trim()
        : fallback;
    return {
        lang: typeof value.lang === 'string' && /^[a-z]{2,3}(?:-[A-Za-z0-9]+)*$/.test(value.lang) ? value.lang : 'en',
        dir: value.dir === 'rtl' ? 'rtl' : 'ltr',
        title: text(value.title, defaultBootOfflineStrings.title),
        heading: text(value.heading, defaultBootOfflineStrings.heading),
        message: text(value.message, defaultBootOfflineStrings.message),
        siteNotResponding: text(value.siteNotResponding, defaultBootOfflineStrings.siteNotResponding),
        home: text(value.home, defaultBootOfflineStrings.home),
        reload: text(value.reload, defaultBootOfflineStrings.reload)
    };
}

function loadOfflineStringsFromSession() {
    try {
        const saved = sessionStorage.getItem(bootOfflineStringsKey);
        if (saved) bootOfflineStrings = validOfflineStrings(JSON.parse(saved)) || bootOfflineStrings;
    } catch {
        // The standalone failure panel falls back to English without storage.
    }
}

async function loadOfflineStringsFromWorkerCache() {
    if (!window.caches?.open) return null;
    const configuredBaseURL = document.body?.dataset.baseurl || '/';
    const baseURL = configuredBaseURL.startsWith('/') ? configuredBaseURL : '/';
    const prefix = baseURL.replace(/\/+$/, '');
    const cacheName = workerStringsCacheName(prefix);
    const cacheKey = new Request(new URL(`${prefix}/__offline_strings__`, window.location.origin).href);
    const cache = await window.caches.open(cacheName);
    const response = await cache.match(cacheKey);
    if (!response?.ok) return null;
    try {
        return validOfflineStrings(await response.json());
    } catch {
        return null;
    }
}

loadOfflineStringsFromSession();
const workerOfflineStrings = loadOfflineStringsFromWorkerCache()
    .then((strings) => {
        if (strings) bootOfflineStrings = strings;
        return strings;
    })
    .catch(() => null);
let firstRenderCompleted = false;
let bootFailureShown = false;
let bootTimer = window.setTimeout(recoverStalledBoot, 10000);

function completeFirstRender() {
    if (bootFailureShown) return;
    firstRenderCompleted = true;
    window.clearTimeout(bootTimer);
    try {
        if (sessionStorage.getItem(bootRecoveryKey) === '1') sessionStorage.removeItem(bootRecoveryKey);
        sessionStorage.removeItem(bootOfflineStringsKey);
    } catch {
        // A successful first render does not depend on session storage.
    }
}

function showBootFailure() {
    bootFailureShown = true;
    const main = document.createElement('main');
    const heading = document.createElement('h1');
    const message = document.createElement('p');
    const home = document.createElement('a');
    const reload = document.createElement('a');
    const strings = bootOfflineStrings;
    heading.textContent = strings.heading;
    message.textContent = bootOfflineStrings.message;
    const configuredBaseURL = document.body.dataset.baseurl || '/';
    const baseURL = configuredBaseURL.startsWith('/') ? configuredBaseURL.replace(/\/+$/, '') : '';
    home.href = `${baseURL}/`;
    home.textContent = strings.home;
    reload.href = window.location.href;
    reload.textContent = strings.reload;
    main.append(heading, message, home, document.createTextNode(' '), reload);
    document.body.replaceChildren(main);
    document.documentElement.lang = strings.lang;
    document.documentElement.dir = strings.dir;
    document.title = strings.title;
}

async function recoverStalledBoot() {
    let recovered = false;
    try {
        recovered = sessionStorage.getItem(bootRecoveryKey) === '1';
        if (!recovered) sessionStorage.setItem(bootRecoveryKey, '1');
    } catch {
        showBootFailure();
        return;
    }
    if (recovered) {
        showBootFailure();
        return;
    }

    await Promise.race([
        workerOfflineStrings,
        new Promise((resolve) => window.setTimeout(resolve, 250))
    ]);
    if (firstRenderCompleted) return;
    try {
        sessionStorage.setItem(bootOfflineStringsKey, JSON.stringify(bootOfflineStrings));
    } catch {
        // The reload recovery still works; the second failure uses English defaults.
    }

    const configuredBaseURL = document.body.dataset.baseurl || '/';
    await Promise.race([
        removeServiceWorkers(configuredBaseURL),
        new Promise((resolve) => window.setTimeout(resolve, 2000))
    ]);
    if (firstRenderCompleted) return;
    window.location.reload();
}

if (typeof window.requestAnimationFrame === 'function') {
    window.requestAnimationFrame(() => window.requestAnimationFrame(completeFirstRender));
} else {
    window.setTimeout(completeFirstRender, 0);
}

const navigationToggle = document.getElementById('nav-toggle');
const navigationToggleLabel = document.querySelector('label[for="nav-toggle"]');
const navigationPanel = document.querySelector('[data-js-nav-panel]');
const navigationClose = navigationPanel?.querySelector('[data-js-nav-close]');
const navigationFocusables = () => navigationPanel?.querySelectorAll(
    'a[href], button:not([disabled]), [tabindex]:not([tabindex="-1"])'
) || [];
if (navigationToggle && navigationPanel) {
    navigationPanel.inert = !navigationToggle.checked;
    navigationToggle.addEventListener('change', () => {
        navigationPanel.inert = !navigationToggle.checked;
        if (navigationToggle.checked) {
            const first = navigationFocusables()[0];
            (first || navigationPanel).focus();
        } else if (document.activeElement !== navigationToggle && document.activeElement !== navigationToggleLabel) {
            navigationToggle.focus();
        }
    });
    navigationClose?.addEventListener('keydown', (event) => {
        if (event.key !== 'Enter' && event.key !== ' ') return;
        event.preventDefault();
        navigationToggle.checked = false;
        navigationToggle.dispatchEvent(new Event('change', { bubbles: true }));
    });
    document.addEventListener('keydown', (event) => {
        if (!navigationToggle.checked) return;
        if (event.key === 'Escape') {
            event.preventDefault();
            navigationToggle.checked = false;
            navigationToggle.dispatchEvent(new Event('change', { bubbles: true }));
            return;
        }
        if (event.key !== 'Tab') return;
        const focusables = Array.from(navigationFocusables());
        if (!focusables.length) {
            event.preventDefault();
            navigationPanel.focus();
            return;
        }
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        if (event.shiftKey && (document.activeElement === first || !navigationPanel.contains(document.activeElement))) {
            event.preventDefault();
            last.focus();
        } else if (!event.shiftKey && (document.activeElement === last || !navigationPanel.contains(document.activeElement))) {
            event.preventDefault();
            first.focus();
        }
    });
}

const dirtyForms = new Set();
let formsDirty = false;
const updateNotice = document.getElementById('pwa-update-notice');
const updateButton = document.getElementById('pwa-update-button');
let waitingWorker;
let acceptingUpdate = false;
let reloadTimer;
let buildReloadScheduled = false;
const pageBuild = document.body?.dataset.build || '';
const recoveredBuildKey = 'jokes_recovered';
function readRecoveredBuild() {
    try {
        return sessionStorage.getItem(recoveredBuildKey);
    } catch {
        return null;
    }
}

function rememberRecoveredBuild(build) {
    try {
        sessionStorage.setItem(recoveredBuildKey, build);
    } catch {
        // Build-stamped HTML and the server worker still recover without storage.
    }
}

function clearRecoveredBuild() {
    try {
        sessionStorage.removeItem(recoveredBuildKey);
    } catch {
        // Storage can be unavailable in private browsing modes.
    }
}

if (readRecoveredBuild() === pageBuild) clearRecoveredBuild();

function promptBuildUpdate() {
    if (!updateNotice) return;
    document.querySelectorAll('[data-js-announcement]').forEach((banner) => { banner.hidden = true; });
    updateNotice.hidden = false;
    refreshUpdateNotice();
}

document.getElementById('pwa-update-later')?.addEventListener('click', () => {
    if (updateNotice) updateNotice.hidden = true;
    document.querySelectorAll('[data-js-announcement]').forEach((banner) => { banner.hidden = false; });
});

if (typeof window.fetch === 'function') {
    const nativeFetch = window.fetch.bind(window);
    window.fetch = async (...args) => {
        const [resource, options = {}] = args;
        const requestMethod = String(options.method || (typeof Request !== 'undefined' && resource instanceof Request ? resource.method : 'GET')).toUpperCase();
        const retryable = requestMethod === 'GET' || requestMethod === 'HEAD';
        const requestSignal = options.signal
            || (typeof Request !== 'undefined' && resource instanceof Request ? resource.signal : null);
        const maxAttempts = retryable ? 7 : 1;
        let response;
        for (let attempt = 0; attempt < maxAttempts; attempt += 1) {
            const controller = typeof AbortController === 'undefined' ? null : new AbortController();
            const timeout = controller ? window.setTimeout(() => controller.abort(), 30000) : null;
            const forwardAbort = () => controller?.abort(requestSignal.reason);
            if (requestSignal) {
                if (requestSignal.aborted) forwardAbort();
                else requestSignal.addEventListener('abort', forwardAbort, { once: true });
            }
            try {
                response = controller
                    ? await nativeFetch(resource, { ...options, signal: controller.signal })
                    : await nativeFetch(...args);
            } catch (error) {
                if (requestSignal?.aborted) throw error;
                if (attempt + 1 >= maxAttempts) {
                    setReconnecting(true);
                    throw error;
                }
                setReconnecting(true);
                await waitBeforeRetry(attempt, null);
                continue;
            } finally {
                if (timeout !== null) window.clearTimeout(timeout);
                if (requestSignal) requestSignal.removeEventListener('abort', forwardAbort);
            }
            if (response.status !== 503 || !retryable || attempt + 1 >= maxAttempts) break;
            setReconnecting(true);
            await waitBeforeRetry(attempt, response.headers.get('Retry-After'));
        }
        if (response?.status === 503) setReconnecting(true);
        else if (response?.ok) setReconnecting(false);
        const responseBuild = response.headers.get('X-Build');
        if (pageBuild && responseBuild && responseBuild !== pageBuild) {
            if (updateNotice) updateNotice.dataset.serverBuild = responseBuild;
            promptBuildUpdate();
        }
        return response;
    };
}

function waitBeforeRetry(attempt, retryAfter) {
    const retryDate = retryAfter && Number.isFinite(Number(retryAfter))
        ? Number(retryAfter) * 1000
        : retryAfter ? Date.parse(retryAfter) - Date.now() : NaN;
    const exponential = Math.min(30000, 1000 * (2 ** attempt));
    const delay = Number.isFinite(retryDate) ? Math.min(30000, Math.max(0, retryDate)) : exponential;
    const jittered = Number.isFinite(retryDate) ? delay : Math.min(30000, delay * (0.5 + Math.random()));
    return new Promise((resolve) => window.setTimeout(resolve, jittered));
}

let healthProbeRunning = false;
async function probeServerRecovery() {
    if (healthProbeRunning || document.visibilityState !== 'visible' || !navigator.onLine || !document.body.dataset.healthUrl) return;
    healthProbeRunning = true;
    try {
        const response = await window.fetch(document.body.dataset.healthUrl, { headers: { Accept: 'application/json' } });
        if (response.ok) setReconnecting(false);
        else setReconnecting(true);
    } catch {
        setReconnecting(true);
    } finally {
        healthProbeRunning = false;
    }
}

window.setInterval(probeServerRecovery, 30000);
document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') probeServerRecovery();
});

document.querySelectorAll('form').forEach((form) => {
    form.addEventListener('input', () => {
        dirtyForms.add(form);
        formsDirty = true;
        refreshUpdateNotice();
    });
    form.addEventListener('change', () => {
        dirtyForms.add(form);
        formsDirty = true;
        refreshUpdateNotice();
    });
    form.addEventListener('reset', () => {
        window.setTimeout(() => {
            dirtyForms.delete(form);
            formsDirty = dirtyForms.size > 0;
            refreshUpdateNotice();
        }, 0);
    });
    form.addEventListener('submit', () => {
        dirtyForms.delete(form);
        formsDirty = dirtyForms.size > 0;
        if (updateButton) updateButton.disabled = formsDirty;
    });
});

const originalSubmitAriaLabels = new WeakMap();
document.querySelectorAll('form').forEach((form) => {
    form.addEventListener('submit', (event) => {
        const button = event.submitter instanceof HTMLButtonElement
            ? event.submitter
            : form.querySelector('button[data-js-submit-button]');
        if (!(button instanceof HTMLButtonElement) || !button.matches('[data-js-submit-button]')) return;
        const loadingLabel = button.querySelector('[data-js-submit-loading]');
        if (!loadingLabel) return;
        if (!originalSubmitAriaLabels.has(button)) {
            originalSubmitAriaLabels.set(button, {
                present: button.hasAttribute('aria-label'),
                value: button.getAttribute('aria-label')
            });
        }
        button.disabled = true;
        button.setAttribute('aria-busy', 'true');
        button.setAttribute('aria-label', loadingLabel.textContent.trim());
        button.querySelector('[data-js-submit-label]')?.setAttribute('aria-hidden', 'true');
        loadingLabel.setAttribute('aria-hidden', 'false');
    });
});

function resetSubmitButtons() {
    document.querySelectorAll('button[data-js-submit-button]').forEach((button) => {
        button.disabled = false;
        button.setAttribute('aria-busy', 'false');
        const originalLabel = originalSubmitAriaLabels.get(button);
        if (originalLabel?.present) button.setAttribute('aria-label', originalLabel.value);
        else button.removeAttribute('aria-label');
        button.querySelector('[data-js-submit-label]')?.removeAttribute('aria-hidden');
        button.querySelector('[data-js-submit-loading]')?.setAttribute('aria-hidden', 'true');
        originalSubmitAriaLabels.delete(button);
    });
}

window.addEventListener('pageshow', resetSubmitButtons);

function refreshUpdateNotice() {
    if (!updateNotice || !updateButton) return;
    updateButton.disabled = formsDirty;
    const message = updateNotice.querySelector('[data-js-update-message]');
    if (message) message.textContent = formsDirty
        ? document.body.dataset.updateReadyDirty
        : document.body.dataset.updateReady;
    const serverBuild = updateNotice.dataset.serverBuild;
    if (serverBuild && readRecoveredBuild() !== serverBuild && !formsDirty && !buildReloadScheduled) {
        buildReloadScheduled = true;
        window.setTimeout(() => {
            if (formsDirty) {
                buildReloadScheduled = false;
                return;
            }
            rememberRecoveredBuild(serverBuild);
            window.location.reload();
        }, 1000);
    }
}

if ('serviceWorker' in navigator) {
    navigator.serviceWorker.addEventListener('controllerchange', () => {
        sendOfflineStrings(navigator.serviceWorker.controller);
        if (!acceptingUpdate) return;
        acceptingUpdate = false;
        window.clearTimeout(reloadTimer);
        window.location.reload();
    });

    if (updateButton) {
        updateButton.addEventListener('click', () => {
            if (formsDirty) return;
            acceptingUpdate = true;
            if (waitingWorker) waitingWorker.postMessage({ type: 'SKIP_WAITING' });
            else if (updateNotice.dataset.serverBuild) rememberRecoveredBuild(updateNotice.dataset.serverBuild);
            reloadTimer = window.setTimeout(() => {
                if (acceptingUpdate) {
                    acceptingUpdate = false;
                    window.location.reload();
                }
            }, 5000);
        });
    }

    window.addEventListener('load', async () => {
        try {
            const baseURL = document.body.dataset.baseurl || '/';
            const workerRequired = document.querySelector('meta[name="service-worker"][content="required"]') !== null;
            if (!isInstalledApp() && !workerRequired) {
                await removeServiceWorkers(baseURL);
                return;
            }
            const registration = await navigator.serviceWorker.register(`${baseURL}sw.js`, {
                scope: baseURL,
                updateViaCache: 'none'
            });
            sendOfflineStrings(navigator.serviceWorker.controller || registration.active);
            const checkForUpdate = () => registration.update().catch(() => {});
            checkForUpdate();
            document.addEventListener('visibilitychange', () => {
                if (document.visibilityState === 'visible') checkForUpdate();
            });
            window.addEventListener('online', checkForUpdate);
            window.setInterval(() => {
                if (document.visibilityState !== 'visible') return;
                checkForUpdate();
            }, 60 * 60 * 1000);
            const promptUpdate = (worker) => {
                waitingWorker = worker;
                promptBuildUpdate();
            };
            if (registration.waiting && navigator.serviceWorker.controller) {
                if (isInstalledApp()) {
                    promptUpdate(registration.waiting);
                } else {
                    registration.waiting.postMessage({ type: 'SKIP_WAITING' });
                }
            }
            registration.addEventListener('updatefound', () => {
                const worker = registration.installing;
                if (!worker) return;
                worker.addEventListener('statechange', () => {
                    if (worker.state !== 'installed' || !navigator.serviceWorker.controller) return;
                    if (isInstalledApp()) promptUpdate(worker);
                    else worker.postMessage({ type: 'SKIP_WAITING' });
                });
            });
        } catch {
            // The server-rendered site remains usable when PWA installation fails.
        }
    }, { once: true });
}

const installButton = document.querySelector('[data-install-action]');
if (installButton) {
    let deferredInstallPrompt;
    window.addEventListener('beforeinstallprompt', (event) => {
        event.preventDefault();
        deferredInstallPrompt = event;
        installButton.hidden = false;
    });
    installButton.addEventListener('click', async () => {
        if (!deferredInstallPrompt) return;
        deferredInstallPrompt.prompt();
        await deferredInstallPrompt.userChoice;
        installButton.hidden = true;
        deferredInstallPrompt = null;
    });
    window.addEventListener('appinstalled', () => {
        installButton.hidden = true;
        deferredInstallPrompt = null;
    });
}
