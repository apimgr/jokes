'use strict';

const CACHE_VERSION = '__ASSET_STAMP__';
const NAV_TIMEOUT_MS = 8000;
const BASE_PATH = new URL(self.registration.scope).pathname.replace(/\/+$/, '');
const CACHE_PREFIX = `jokes-cache-${encodeURIComponent(BASE_PATH || '/')}-`;
const STRINGS_CACHE_NAME = `jokes-offline-strings-${encodeURIComponent(BASE_PATH || '/')}`;
const STATIC_CACHE_MAX_BYTES = 50 * 1024 * 1024;
const STATIC_CACHE_MAX_AGE_MS = 7 * 24 * 60 * 60 * 1000;
const appPath = path => `${BASE_PATH}/${String(path).replace(/^\/+/, '')}`;
const OFFLINE_STRINGS_KEY = new Request(new URL(appPath('/__offline_strings__'), self.location.origin).href);
const CACHE_NAME = `${CACHE_PREFIX}${CACHE_VERSION}`;
const PRECACHE_ASSETS = [
  `${appPath('/static/css/common.css')}?v=${CACHE_VERSION}`,
  `${appPath('/static/css/components.css')}?v=${CACHE_VERSION}`,
  `${appPath('/static/css/public.css')}?v=${CACHE_VERSION}`,
  `${appPath('/static/js/app.js')}?v=${CACHE_VERSION}`,
  `${appPath('/static/images/icon.svg')}?v=${CACHE_VERSION}`,
  `${appPath('/static/icons/icon-192.png')}?v=${CACHE_VERSION}`,
  `${appPath('/static/icons/icon-512.png')}?v=${CACHE_VERSION}`,
  `${appPath('/manifest.json')}?v=${CACHE_VERSION}`
];
self.addEventListener('install', event => {
  event.waitUntil((async () => {
    try {
      const cache = await caches.open(CACHE_NAME);
      await Promise.all(PRECACHE_ASSETS.map(async path => {
        try {
        const response = await fetch(path, { cache: 'reload' });
        if (response.ok && !response.redirected) await storeStaticResponse(cache, path, response);
        } catch { /* Offline install remains usable without a complete precache. */ }
      }));
    } catch { /* Storage failure must not prevent the service worker from installing. */ }
  })());
});

self.addEventListener('message', event => {
  if (event.data?.type === 'SKIP_WAITING') event.waitUntil(self.skipWaiting());
  if (event.data?.type === 'OFFLINE_STRINGS') event.waitUntil(storeOfflineStrings(event.data.strings));
});

self.addEventListener('activate', event => {
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.filter(key => key.startsWith(CACHE_PREFIX) && key !== CACHE_NAME).map(key => caches.delete(key)));
    await self.clients.claim();
  })());
});

self.addEventListener('fetch', event => {
  const request = event.request;
  const url = new URL(request.url);
  if (request.method !== 'GET' || url.origin !== self.location.origin || url.pathname.startsWith(appPath('/api/'))) return;

  if (request.mode === 'navigate') {
    event.respondWith(navigate(request, event));
    return;
  }

  if (url.pathname.startsWith(appPath('/static/')) || url.pathname === appPath('/manifest.json')) {
    event.respondWith((async () => {
      let cache;
      try {
        const cached = await Promise.race([
          caches.open(CACHE_NAME).then(async opened => {
            cache = opened;
            return opened.match(request);
          }),
          new Promise(resolve => setTimeout(() => resolve(null), 500))
        ]);
        if (cached && isExpiredStaticResponse(cached)) {
          await cache.delete(request);
        } else if (cached) {
          return cached;
        }
      } catch { /* Cache failure must not block a network response. */ }
      try {
        const response = await fetch(request);
        if (cache && response.ok && !response.redirected) await storeStaticResponse(cache, request, response);
        return response;
      } catch {
        if (cache) {
          try {
            const cached = await Promise.race([
              cache.match(request),
              new Promise(resolve => setTimeout(() => resolve(null), 500))
            ]);
            if (cached && !isExpiredStaticResponse(cached)) return cached;
          } catch { /* Fall through to the guaranteed subresource response. */ }
        }
        return new Response('', { status: 504, statusText: 'Gateway Timeout' });
      }
    })());
  }
});

function isExpiredStaticResponse(response) {
  const storedAt = Number(response.headers.get('X-Offline-Cached-At'));
  return !Number.isFinite(storedAt) || storedAt <= 0 || Date.now() - storedAt > STATIC_CACHE_MAX_AGE_MS;
}

async function storeStaticResponse(cache, request, response) {
  try {
    if (response.status === 204 || response.status === 205 || response.status === 304) return;
    const size = await responseSize(response);
    if (size > STATIC_CACHE_MAX_BYTES || !(await hasStorageCapacity(size))) return;
    await cache.put(request, responseWithCacheTimestamp(response));
    await enforceCacheLimit(cache);
  } catch { /* Cache failures never block a successful static response. */ }
}

function responseWithCacheTimestamp(response) {
  const headers = new Headers(response.headers);
  headers.set('X-Offline-Cached-At', String(Date.now()));
  headers.delete('Content-Length');
  return new Response(response.clone().body, {
    status: response.status,
    statusText: response.statusText,
    headers
  });
}

async function responseSize(response) {
  return (await response.clone().arrayBuffer()).byteLength;
}

async function hasStorageCapacity(size) {
  try {
    const estimate = await self.navigator.storage?.estimate?.();
    if (estimate?.quota && estimate.usage + size > estimate.quota * 0.9) return false;
  } catch { /* The fixed cache limit remains the fallback when quota estimates are unavailable. */ }
  return true;
}

async function enforceCacheLimit(cache) {
  try {
    const entries = [];
    let total = 0;
    for (const request of await cache.keys()) {
      const response = await cache.match(request);
      if (!response) continue;
      const url = new URL(request.url);
      const isStatic = url.pathname.startsWith(appPath('/static/')) || url.pathname === appPath('/manifest.json');
      if (!response.headers.has('X-Offline-Cached-At') || (isStatic && isExpiredStaticResponse(response))) {
        await cache.delete(request);
        continue;
      }
      const size = await responseSize(response);
      total += size;
      entries.push({ request, size, storedAt: Number(response.headers.get('X-Offline-Cached-At')) });
    }
    entries.sort((left, right) => left.storedAt - right.storedAt);
    while (total > STATIC_CACHE_MAX_BYTES && entries.length) {
      const oldest = entries.shift();
      await cache.delete(oldest.request);
      total -= oldest.size;
    }
  } catch { /* Cache eviction is best-effort and never interrupts response handling. */ }
}

async function navigate(request, event) {
  let timer;
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error('navigation timeout')), NAV_TIMEOUT_MS);
  });
  const network = Promise.race([fetch(request), timeout]);
  const preparation = (async () => {
    const cacheState = await navigationCacheState(request);
    let cache;
    try { cache = await caches.open(CACHE_NAME); } catch { /* Navigation works without cache storage. */ }
    return { cacheState, cache };
  })().catch(() => null);
  const boundedPreparation = Promise.race([
    preparation,
    new Promise(resolve => setTimeout(() => resolve(null), 500))
  ]);
  try {
    const response = await network;
    clearTimeout(timer);
    event.waitUntil(boundedPreparation.then(async prepared => {
      const { cacheState, cache } = prepared || {};
      if (!cache) return;
      if (cacheState?.eligible && response.ok && !response.redirected && response.headers.get('X-Offline-Cache') === 'public') {
        try {
          const size = await responseSize(response);
          if (size <= STATIC_CACHE_MAX_BYTES && await hasStorageCapacity(size)) {
            await cache.put(cacheState.key, responseWithCacheTimestamp(response));
            await enforceCacheLimit(cache);
          }
        } catch { /* A successful network navigation must survive cache failures. */ }
      } else {
        await deleteNavigationVariants(cache, request).catch(() => {});
      }
    }).catch(() => {}));
    return response;
  } catch {
    try {
      const prepared = await boundedPreparation;
      const cached = prepared?.cache && prepared.cacheState?.eligible
        ? await Promise.race([
          prepared.cache.match(prepared.cacheState.key),
          new Promise(resolve => setTimeout(() => resolve(null), 500))
        ])
        : null;
      if (cached) return cached;
    } catch { /* Fall through to the guaranteed offline response. */ }
    return offlineResponse(request.url);
  }
}

async function navigationCacheState(request) {
  if (!self.cookieStore || typeof self.cookieStore.getAll !== 'function') return null;
  try {
    const cookies = await self.cookieStore.getAll({ url: request.url });
    const values = Object.fromEntries(cookies.map(cookie => [cookie.name, cookie.value]));
    const allowed = new Set(['jokes_build', 'csrf_token', 'theme', 'lang', 'cookie_consent', 'ccpa_opt_out', 'dismissed_announcements', 'jokes_owner_context']);
    if (cookies.some(cookie => !allowed.has(cookie.name))) return { eligible: false };
    if (values.jokes_owner_context) return { eligible: false };
    if (values.jokes_build && values.jokes_build !== CACHE_VERSION) return { eligible: false };
    const url = new URL(request.url);
    url.searchParams.set('__offline_variant', JSON.stringify({
      theme: values.theme || '',
      language: values.lang || request.headers.get('Accept-Language') || '',
      consent: values.cookie_consent || '',
      ccpa: values.ccpa_opt_out || '',
      announcements: values.dismissed_announcements || ''
    }));
    return { eligible: true, key: new Request(url.href) };
  } catch {
    return null;
  }
}

async function deleteNavigationVariants(cache, request) {
  const target = new URL(request.url);
  const entries = await cache.keys();
  await Promise.all(entries.filter(entry => {
    const candidate = new URL(entry.url);
    candidate.searchParams.delete('__offline_variant');
    return candidate.href === target.href;
  }).map(entry => cache.delete(entry)));
}

async function storeOfflineStrings(strings) {
  if (!strings || typeof strings !== 'object') return;
  const stored = {
    lang: typeof strings.lang === 'string' && /^[a-z]{2,3}(?:-[A-Za-z0-9]+)*$/.test(strings.lang) ? strings.lang : 'en',
    dir: strings.dir === 'rtl' ? 'rtl' : 'ltr',
    title: offlineText(strings.title, 'Offline'),
    heading: offlineText(strings.heading, 'You are offline'),
    message: offlineText(strings.message, 'This page could not be loaded. Check your connection and try again.'),
    home: offlineText(strings.home, 'Home'),
    reload: offlineText(strings.reload, 'Reload')
  };
  try {
    const cache = await caches.open(STRINGS_CACHE_NAME);
    await cache.put(OFFLINE_STRINGS_KEY, new Response(JSON.stringify(stored), {
      headers: { 'Content-Type': 'application/json; charset=utf-8', 'Cache-Control': 'no-store' }
    }));
  } catch { /* English defaults remain available if storage is unavailable. */ }
}

function offlineText(value, fallback) {
  return typeof value === 'string' && value.trim() && value.length <= 300 ? value.trim() : fallback;
}

async function offlineResponse(reloadURL = '/') {
  const strings = {
    lang: 'en',
    dir: 'ltr',
    title: 'Offline',
    heading: 'You are offline',
    message: 'This page could not be loaded. Check your connection and try again.',
    home: 'Home',
    reload: 'Reload'
  };
  try {
    const response = await Promise.race([
      caches.open(STRINGS_CACHE_NAME).then(stringsCache => stringsCache.match(OFFLINE_STRINGS_KEY)),
      new Promise(resolve => setTimeout(() => resolve(null), 250))
    ]);
    if (response?.ok) Object.assign(strings, await response.json());
  } catch { /* Use English defaults if cached translation data is unavailable. */ }
  const escape = value => String(value).replace(/[&<>"']/g, character => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
  })[character]);
  const body = `<!doctype html><html lang="${escape(strings.lang)}" dir="${strings.dir === 'rtl' ? 'rtl' : 'ltr'}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>${escape(strings.title)}</title></head><body><main><h1>${escape(strings.heading)}</h1><p>${escape(strings.message)}</p><a href="${escape(appPath('/'))}">${escape(strings.home)}</a> <a href="${escape(reloadURL)}">${escape(strings.reload)}</a></main></body></html>`;
  return new Response(body, {
    status: 503,
    statusText: 'Service Unavailable',
    headers: { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' }
  });
}
