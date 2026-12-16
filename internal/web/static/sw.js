'use strict';
/* Tesea service worker.
   - Navigations: network-first, cached shell as offline fallback.
   - /static/*?v=<asset fingerprint>: cache-first (immutable;
     a redeploy changes the fingerprint and the cache name).
   - other /static/*: stale-while-revalidate.
   - API and media streams: never cached (auth + live data). */
const CACHE = 'tesea-__ASSET_V__';
const SHELL = ['/', '/static/app.css?v=__ASSET_V__',
  '/static/app-core.js?v=__ASSET_V__', '/static/app-dashboard.js?v=__ASSET_V__',
  '/static/app-media.js?v=__ASSET_V__', '/static/app-subs.js?v=__ASSET_V__',
  '/static/app-records.js?v=__ASSET_V__', '/static/app-settings.js?v=__ASSET_V__',
  '/static/app-tools.js?v=__ASSET_V__', '/static/app-router.js?v=__ASSET_V__',
  '/manifest.webmanifest', '/static/icons/icon-192.png?v=__ASSET_V__',
  '/static/icons/icon-512.png?v=__ASSET_V__'];

self.addEventListener('install', e => {
  e.waitUntil(caches.open(CACHE).then(c => c.addAll(SHELL))
    .then(() => self.skipWaiting()));
});

self.addEventListener('activate', e => {
  e.waitUntil(caches.keys()
    .then(keys => Promise.all(keys.filter(k => k !== CACHE)
      .map(k => caches.delete(k))))
    .then(() => self.clients.claim()));
});

self.addEventListener('fetch', e => {
  const url = new URL(e.request.url);
  if (e.request.method !== 'GET' || url.origin !== self.location.origin) return;
  if (url.pathname.startsWith('/api/')) return; // live data, never cache
  if (e.request.mode === 'navigate') {
    // Cache per pathname (2026-12-15 A组串页 fix): every shell
    // used to be stored under '/', so an offline visit to /subs
    // could render the last-visited page's shell (wrong
    // data-page -> wrong page). Only cache successful shells.
    e.respondWith(fetch(e.request)
      .then(resp => {
        if (resp.ok) {
          const copy = resp.clone();
          caches.open(CACHE).then(c => c.put(url.pathname, copy));
        }
        return resp;
      })
      .catch(async () => (await caches.match(url.pathname)) ||
        caches.match('/')));
    return;
  }
  if (url.pathname.startsWith('/static/') ||
      url.pathname === '/manifest.webmanifest') {
    const versioned = url.searchParams.get('v') === '__ASSET_V__';
    e.respondWith(caches.open(CACHE).then(async cache => {
      const hit = await cache.match(e.request);
      if (hit && versioned) return hit; // immutable, no revalidate
      const refresh = fetch(e.request).then(resp => {
        if (resp.ok) cache.put(e.request, resp.clone());
        return resp;
      }).catch(() => hit);
      return hit || refresh;
    }));
  }
});
