'use strict';
/* Tesea service worker.
   - Navigations: network-first, cached shell as offline fallback.
   - /static/*?v=<asset fingerprint>: cache-first (immutable;
     a redeploy changes the fingerprint and the cache name).
   - other /static/*: stale-while-revalidate.
   - API and media streams: never cached (auth + live data). */
const CACHE = 'tesea-__ASSET_V__';
/* Precache the login shell too: offline, an expired session
   redirects to /login — without it cached that navigation
   fell back to the dashboard shell, whose auth check bounced
   back to /login in an endless white-screen loop. */
/* Shells load only core + their page file(s) + router
   (web.go pageScripts, 2026-12-20 A组6), but the precache
   still carries every JS file so switching pages / offline
   never waits on a script fetch. */
const SHELL = ['/', '/login', '/static/app.css?v=__ASSET_V__',
  '/static/app-core.js?v=__ASSET_V__', '/static/app-dashboard.js?v=__ASSET_V__',
  '/static/app-media.js?v=__ASSET_V__', '/static/app-subs.js?v=__ASSET_V__',
  '/static/app-records.js?v=__ASSET_V__', '/static/app-settings.js?v=__ASSET_V__',
  '/static/app-tools.js?v=__ASSET_V__', '/static/app-router.js?v=__ASSET_V__',
  '/manifest.webmanifest', '/static/icons/icon-192.png?v=__ASSET_V__',
  '/static/icons/icon-512.png?v=__ASSET_V__'];
/* Only these page shells may be cached / served offline
   (mirrors the pages map in internal/web/web.go). Unknown
   paths get an explicit offline page instead of some other
   page's shell (wrong data-page renders the wrong page). */
const KNOWN_PAGES = new Set(['/', '/login', '/setup', '/discover',
  '/media', '/item', '/play', '/libraries', '/subs', '/pt',
  '/checkin', '/tasks', '/downloads', '/subtitles', '/recognize',
  '/cache', '/rapid', '/records', '/logs', '/ai', '/backup',
  '/settings', '/plugins', '/extensions', '/search',
  '/meta-weight', '/archive-settings', '/files']);
const offlinePage = () => new Response(
  '<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">' +
  '<meta name="viewport" content="width=device-width, initial-scale=1">' +
  '<title>Tesea</title></head><body style="font-family:sans-serif;' +
  'padding:40px 20px;text-align:center"><h1>无法连接服务器</h1>' +
  '<p>当前处于离线状态，或服务器暂时不可达。</p>' +
  '<p><a href="/">回到首页</a> · <a href="/login">去登录</a></p>' +
  '</body></html>',
  {status: 503, headers: {'Content-Type': 'text/html; charset=utf-8'}});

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
    // data-page -> wrong page). Only cache successful shells
    // of known pages, and only serve a known page's own shell
    // offline — never another page's.
    e.respondWith(fetch(e.request)
      .then(resp => {
        if (resp.ok && KNOWN_PAGES.has(url.pathname)) {
          const copy = resp.clone();
          caches.open(CACHE).then(c => c.put(url.pathname, copy));
        }
        return resp;
      })
      .catch(async () => {
        if (KNOWN_PAGES.has(url.pathname)) {
          const hit = await caches.match(url.pathname);
          if (hit) return hit;
        }
        return offlinePage();
      }));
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
