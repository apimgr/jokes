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
  if (event.data?.type === 'OFFLINE_VARIANT' && validVariant(event.data.variant) && event.source?.id) {
    event.waitUntil(storeCurrentVariant(event.data.variant, event.source.id));
  }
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
    event.respondWith(navigate(request, event.clientId));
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

async function navigate(request, clientId) {
  try {
    const response = await fetchNavigation(request);
    try {
      const cache = await caches.open(CACHE_NAME);
      const variant = response.headers.get('X-Offline-Variant') || '';
      if (response.ok && !response.redirected && response.headers.get('X-Offline-Cache') === 'public' && validVariant(variant)) {
        const size = await responseSize(response);
        if (size <= STATIC_CACHE_MAX_BYTES && await hasStorageCapacity(size)) {
          await cache.put(offlineKey(variant, request.url), responseWithCacheTimestamp(response));
          await enforceCacheLimit(cache);
        }
      } else {
        await deleteNavigationVariants(cache, request).catch(() => {});
      }
    } catch { /* A successful network navigation must survive cache failures. */ }
    return response;
  } catch {
    try {
      const cache = await caches.open(CACHE_NAME);
      const variant = await currentVariant(cache, clientId);
      if (variant && validVariant(variant)) {
        const cached = await Promise.race([
          cache.match(offlineKey(variant, request.url)),
          new Promise(resolve => setTimeout(() => resolve(null), 500))
        ]);
        if (cached) return cached;
      }
    } catch { /* Fall through to the guaranteed offline response. */ }
    return offlineResponse(request.url);
  }
}

async function fetchWithTimeout(request, remaining) {
  const controller = new AbortController();
  let timer;
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => {
      controller.abort();
      const error = new Error('navigation timeout');
      error.name = 'TimeoutError';
      reject(error);
    }, remaining);
  });
  try {
    return await Promise.race([fetch(request, { signal: controller.signal }), timeout]);
  } finally {
    clearTimeout(timer);
  }
}

async function fetchNavigation(request) {
  const deadline = Date.now() + NAV_TIMEOUT_MS;
  try {
    return await fetchWithTimeout(request, NAV_TIMEOUT_MS);
  } catch (error) {
    if (error.name === 'TimeoutError') throw error;
    const remaining = deadline - Date.now();
    if (remaining <= 0) throw error;
    return fetchWithTimeout(request, remaining);
  }
}

function validVariant(value) {
  return /^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(value);
}

function offlineKey(variant, requestURL) {
  const target = new URL(requestURL);
  return new Request(new URL(appPath(`/__offline/${variant}${target.pathname}${target.search}`), self.location.origin).href);
}

function currentVariantKey(clientId) {
  if (typeof clientId !== 'string' || clientId === '') return null;
  return new Request(new URL(appPath(`/__offline/current-variant/${encodeURIComponent(clientId)}`), self.location.origin).href);
}

async function currentVariant(cache, clientId) {
  try {
    const key = currentVariantKey(clientId);
    if (!key) return '';
    const response = await cache.match(key);
    return response ? await response.text() : '';
  } catch {
    return '';
  }
}

async function storeCurrentVariant(variant, clientId) {
  const key = currentVariantKey(clientId);
  if (!key) return;
  const cache = await caches.open(CACHE_NAME);
  await cache.put(key,
    responseWithCacheTimestamp(new Response(variant, { headers: { 'Cache-Control': 'no-store' } })));
}

async function deleteNavigationVariants(cache, request) {
  const target = new URL(request.url);
  const offlinePrefix = appPath('/__offline/');
  const entries = await cache.keys();
  await Promise.all(entries.filter(entry => {
    const candidate = new URL(entry.url);
    if (!candidate.pathname.startsWith(offlinePrefix)) return false;
    const storedPath = candidate.pathname.slice(offlinePrefix.length);
    const variantEnd = storedPath.indexOf('/');
    return variantEnd > 0 && storedPath.slice(variantEnd) + candidate.search === target.pathname + target.search;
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
    siteNotResponding: offlineText(strings.siteNotResponding, 'The site did not respond. Trying again…'),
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
    siteNotResponding: 'The site did not respond. Trying again…',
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
  const offline = self.navigator.onLine === false;
  const heading = offline ? strings.heading : strings.siteNotResponding;
  const body = `<!doctype html><html lang="${escape(strings.lang)}" dir="${strings.dir === 'rtl' ? 'rtl' : 'ltr'}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="color-scheme" content="dark light"><title>${escape(strings.title)}</title></head><body><main><h1>${escape(heading)}</h1><p>${escape(strings.message)}</p><a href="${escape(appPath('/'))}">${escape(strings.home)}</a> <a href="${escape(reloadURL)}">${escape(strings.reload)}</a></main></body></html>`;
  return new Response(body, {
    status: 503,
    statusText: 'Service Unavailable',
    headers: { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' }
  });
}
