// Tesee service worker：应用壳缓存（静态 cache-first、页面 network-first 失败回离线页）
// SW_VERSION 与静态资源版本号（模板 ?v=）同源：协调者 bump 静态版本时同步修改此处与 app.js 的 SW_VERSION。
const SW_VERSION = "20261214-3";
const STATIC_CACHE = "tesee-static-" + SW_VERSION;
const APP_SHELL = [
  "/static/app.css?v=" + SW_VERSION,
  "/static/app.js?v=" + SW_VERSION,
  "/static/manifest.webmanifest?v=" + SW_VERSION,
  "/static/icon-180.png?v=" + SW_VERSION,
  "/static/icon-512.png?v=" + SW_VERSION,
  "/static/offline.html",
];

self.addEventListener("install", function (event) {
  event.waitUntil(
    caches.open(STATIC_CACHE)
      .then(function (cache) { return cache.addAll(APP_SHELL); })
      .then(function () { return self.skipWaiting(); })
  );
});

self.addEventListener("activate", function (event) {
  event.waitUntil(
    caches.keys()
      .then(function (keys) {
        return Promise.all(keys.map(function (key) {
          return key === STATIC_CACHE ? null : caches.delete(key);
        }));
      })
      .then(function () { return self.clients.claim(); })
  );
});

self.addEventListener("fetch", function (event) {
  var request = event.request;
  if (request.method !== "GET") return; // POST 等写操作直达网络，不缓存
  var url = new URL(request.url);
  if (url.origin !== self.location.origin) return;
  if (url.pathname.startsWith("/api/")) return; // 状态接口永不缓存，保证数据实时

  if (url.pathname.startsWith("/static/")) {
    // 静态资源 cache-first：命中直接返回，未命中回源并写入缓存
    event.respondWith(
      caches.match(request).then(function (cached) {
        if (cached) return cached;
        return fetch(request).then(function (response) {
          if (response && response.ok) {
            var copy = response.clone();
            caches.open(STATIC_CACHE).then(function (cache) { cache.put(request, copy); });
          }
          return response;
        });
      })
    );
    return;
  }

  if (request.mode === "navigate") {
    // 页面 network-first：在线取最新 HTML（不缓存页面，避免登录态陈旧），离线回离线页
    event.respondWith(
      fetch(request).catch(function () {
        return caches.match("/static/offline.html");
      })
    );
  }
});
