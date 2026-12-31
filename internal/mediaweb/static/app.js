'use strict';
/* Tesea SPA — vanilla JS, hash routing, cookie auth. */
const $ = (s, r) => (r || document).querySelector(s);
const $$ = (s, r) => Array.from((r || document).querySelectorAll(s));
const view = $('#view');
/* 外观主题跟随：8220 设置页存的 ui_theme 等由服务端注入首帧；
   回到本页时再拉一次，改完主题切回来不用手动刷新。 */
function applyServerTheme(th){
  if(!th)return;
  /* 本地主题选择优先（账号页 A9）：选过本地主题后，8220
     跟随不再覆盖；选「跟随管理端」会清掉本地选择。 */
  if (typeof hasLocalTheme === 'function' && hasLocalTheme()) return;
  const mode=['light','dark','system'].includes(th.mode)?th.mode:'dark';
  const eff=mode==='system'?(matchMedia('(prefers-color-scheme: light)').matches?'light':'dark'):mode;
  document.documentElement.dataset.theme=eff;
  document.documentElement.dataset.darkStyle=th.darkStyle==='deepblue'?'deepblue':'deepblack';
  document.documentElement.dataset.colorStyle=th.colorStyle==='vivid'?'vivid':'amber';
  const meta=document.querySelector('meta[name="theme-color"]');
  if(meta)meta.setAttribute('content',eff==='light'?'#f5f3ee':'#0a0c10');
  try{localStorage.setItem('tesea-theme',mode);
    localStorage.setItem('tesea-dark-style',document.documentElement.dataset.darkStyle);
    localStorage.setItem('tesea-color-style',document.documentElement.dataset.colorStyle);}catch(e){}
}
let themeFetchAt=0;
function refreshTheme(){
  const now=Date.now(); if(now-themeFetchAt<3000)return; themeFetchAt=now;
  fetch('/api/theme',{headers:{Accept:'application/json'}})
    .then(r=>r.ok?r.json():null).then(applyServerTheme).catch(()=>{});
}
document.addEventListener('visibilitychange',()=>{if(!document.hidden)refreshTheme();});
window.addEventListener('focus',refreshTheme);

const TICKS = 1e7;

const state = {
  me: null, libraries: [], setupRequired: false,
  routeSeq: 0, heroTimer: null, observer: null,
  items: new Map(), // id -> last seen item (favorite sync)
  prefs: null, prefsLoaded: false,
  // C1 list-return: scroll per hash + library/favorites
  // filter+loaded state, restored when returning from a
  // detail page (in-memory; hash routing keeps the session).
  scrollByHash: {}, prevRoute: '', returning: false,
  libReturn: {}, favReturn: null, navigating: false,
};
const LIST_ROUTES = ['home', 'library', 'favorites', 'collections',
  'search', 'history', 'missing', 'rules', 'rule'];
let scrollSaveQueued = false;
window.addEventListener('scroll', () => {
  if (scrollSaveQueued) return;
  scrollSaveQueued = true;
  requestAnimationFrame(() => {
    scrollSaveQueued = false;
    /* 路由切换中浏览器会把滚动钳到 0 并触发 scroll，
       此时记录会把已保存的返回位置冲掉，必须跳过。 */
    if (!state.navigating && LIST_ROUTES.includes(parseRoute().name)) {
      state.scrollByHash[location.hash] = window.scrollY;
    }
  });
}, { passive: true });
/* 8320 is the pure watching surface: management lives on
   :8220. Guests are read-only (favorite/progress/played writes
   are 403 server-side, so the UI never offers or sends them). */
const isAdmin = () => !!(state.me && state.me.is_admin);
const isGuest = () => !!(state.me && state.me.is_guest);
/* B2 三端统一 endBase(port)（8220/8320/8360 同一规则）：
   直连本端规范端口时同 protocol+hostname 换目标端口；
   反代域名访问（无规范端口）时 hostname:端口是死链，改用
   服务端注入的 public_url（__teseaAdminURL，8220 地址）的
   protocol+hostname 换端口，8220 本身即该地址；未配置
   public_url 才回退 hostname 推导。同页 location.assign
   （飞牛内置浏览器吞新标签页）。 */
function endBase(port) {
  if (location.port === '8320')
    return `${location.protocol}//${location.hostname}:${port}/`;
  if (window.__teseaAdminURL) {
    try {
      const u = new URL(window.__teseaAdminURL);
      if (port === 8220) return u.origin + '/';
      return `${u.protocol}//${u.hostname}:${port}/`;
    } catch (e) { /* fall through */ }
  }
  return `${location.protocol}//${location.hostname}:${port}/`;
}
function adminURL() { return endBase(8220); }
function goAdmin() { location.assign(adminURL()); }
function goMusic() { location.assign(endBase(8360)); }
/* B1 跨端深链 intake：8220 深链走 query（?route=/item/{id}
   或 ?item={id}），禁跨端口 hash（飞牛浏览器把跨端口 # 编码
   成 %23 致 404）。启动时校验白名单后换成本端 hash 路由，
   登录过期重登后仍落原条目（hash 在本端保留）。 */
(function intakeQueryRoute() {
  const q = new URLSearchParams(location.search);
  let route = q.get('route') || '';
  if (!route && q.get('item')) route = '/item/' + q.get('item');
  if (!route) return;
  const ok = /^\/(favorites|collections|search|settings|rules|missing|history)$/.test(route) ||
    /^\/(item|collection|person|library|rule|rule-edit)\/[\w-]+$/.test(route) ||
    /^\/admin\/(libraries|settings|users)$/.test(route) || route === '/';
  if (ok) history.replaceState(null, '', location.pathname + '#' + route);
})();
/* B6 端切换胶囊三端统一可见（顶栏 + 侧栏各一处）：管理8220/
   媒体8320/音乐8360/容器8420，同页 location.assign，地址走
   endBase，当前端（媒体）高亮；非管理员也可见（8220 对普通
   用户只给媒体入口，8420 有自己的登录），不再整排隐藏。 */
function buildEndSwitches() {
  document.querySelectorAll('[data-end-switch]').forEach((slot) => {
    slot.innerHTML = '';
    const nav = document.createElement('nav');
    nav.className = 'end-switch';
    nav.setAttribute('aria-label', '端切换');
    [['管理', 8220], ['媒体', 8320], ['音乐', 8360], ['容器', 8420]]
      .forEach(([label, port]) => {
        const a = document.createElement('a');
        a.className = 'end-pill' + (port === 8320 ? ' is-active' : '');
        a.innerHTML = `${label}<span class="end-port">${port}</span>`;
        a.href = endBase(port);
        a.title = `${label} ${port}`;
        if (port === 8320) a.setAttribute('aria-current', 'page');
        a.addEventListener('click', (e) => {
          if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
          e.preventDefault();
          if (port !== 8320) location.assign(a.href);
        });
        nav.append(a);
      });
    slot.append(nav);
  });
}
buildEndSwitches();
/* Sidebar music link: real href (was href="#" dead link relying
   on a view-scoped click handler that never sees the sidebar). */
document.querySelectorAll('[data-music-link]').forEach((a) => {
  a.href = endBase(8360);
  a.addEventListener('click', (e) => {
    if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault(); goMusic();
  });
});

/* ---------------- icons (inline SVG, no emoji) ---------------- */
const ICONS = {
  play: '<svg viewBox="0 0 24 24" fill="currentColor"><path d="M8 5.5v13l11-6.5z"/></svg>',
  heart: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 20.5s-7.5-4.6-9.3-9C1.3 8 3.4 4.8 6.7 4.8c2 0 3.9 1.1 5.3 3 1.4-1.9 3.3-3 5.3-3 3.3 0 5.4 3.2 4 6.7-1.8 4.4-9.3 9-9.3 9z"/></svg>',
  star: '<svg viewBox="0 0 24 24" fill="currentColor"><path d="m12 2.6 2.9 5.9 6.5.95-4.7 4.58 1.1 6.47L12 17.45l-5.8 3.05 1.1-6.47L2.6 9.45l6.5-.95z"/></svg>',
  check: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"><path d="M20 6 9 17l-5-5"/></svg>',
  back: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m15 18-6-6 6-6"/></svg>',
  refresh: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12a9 9 0 1 1-2.6-6.4"/><path d="M21 3v6h-6"/></svg>',
  film: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="5" width="18" height="14" rx="2"/><path d="M3 9h18M3 15h18M8 5v14M16 5v14"/></svg>',
  tv: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="7" width="18" height="13" rx="2"/><path d="m8 3 4 4 4-4"/></svg>',
  music: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/></svg>',
  headphones: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M4 15v-3a8 8 0 0 1 16 0v3"/><rect x="2.5" y="14" width="4.5" height="7" rx="2"/><rect x="17" y="14" width="4.5" height="7" rx="2"/></svg>',
  prev: '<svg viewBox="0 0 24 24" fill="currentColor"><path d="M6 5h2v14H6zM20 5.5v13L9.5 12z"/></svg>',
  next: '<svg viewBox="0 0 24 24" fill="currentColor"><path d="M16 5h2v14h-2zM4 5.5v13L14.5 12z"/></svg>',
  close: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round"><path d="M6 6l12 12M18 6L6 18"/></svg>',
  up: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 19V5M5 12l7-7 7 7"/></svg>',
  down: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 5v14M19 12l-7 7-7-7"/></svg>',
  detail: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="m9 5 7 7-7 7"/></svg>',
};
const icon = (n) => ICONS[n] || '';

/* ---------------- helpers ---------------- */
function esc(v) {
  return String(v == null ? '' : v)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}
const TYPE_LABEL = { movie: '电影', series: '剧集', season: '季', episode: '单集', video: '视频', folder: '文件夹', album: '专辑', audiobook: '有声书', audio: '音频', boxset: '合集' };
const typeLabel = (t) => TYPE_LABEL[t] || (t ? '其他' : '');
/* Collapsed two-part set card (type=boxset): opens the
   collection page listing both parts, not an item detail. */
const isBoxSet = (it) => !!it && it.type === 'boxset' && it.collection_id;
const itemHref = (it) => isBoxSet(it) ? `#/collection/${it.collection_id}` : `#/item/${it.id}`;
const isPlayable = (it) => it && (it.type === 'movie' || it.type === 'episode' || it.type === 'video');
/* Music / audiobooks: album+audiobook are parents, audio is the
   playable leaf (track / chapter, ordered by episode_no). */
const isAudioParent = (it) => !!it && (it.type === 'album' || it.type === 'audiobook');
const isAudioLeaf = (it) => !!it && it.type === 'audio';
const isAudioType = (t) => ['album', 'audiobook', 'audio', 'music', 'audiobooks'].includes(t);
const audioUnit = (it) => (it && it.type === 'audiobook' ? '章' : '首');
const audioListLabel = (it) => (it && it.type === 'audiobook' ? '章节' : '曲目');
const sortAudio = (items) => (items || []).filter(isAudioLeaf).slice().sort((a, b) =>
  ((a.episode_no || 0) - (b.episode_no || 0)) ||
  String(a.name || '').localeCompare(String(b.name || ''), 'zh-Hans-CN'));
function clockText(ticks) {
  const sec = Math.round((Number(ticks) || 0) / TICKS);
  if (!sec) return '';
  const p = (n) => String(n).padStart(2, '0');
  return sec >= 3600
    ? `${Math.floor(sec / 3600)}:${p(Math.floor(sec % 3600 / 60))}:${p(sec % 60)}`
    : `${Math.floor(sec / 60)}:${p(sec % 60)}`;
}
function ratingHTML(it) {
  const r = Number(it && it.community_rating) || 0;
  return r > 0 ? `<span class="rating">${icon('star')}${r.toFixed(1)}</span>` : '';
}
function runtimeText(ticks) {
  const min = Math.round((Number(ticks) || 0) / TICKS / 60);
  if (!min) return '';
  return min >= 60 ? `${Math.floor(min / 60)} 小时 ${min % 60 ? (min % 60) + ' 分钟' : ''}`.trim() : `${min} 分钟`;
}
function progressPct(it) {
  const p = Number(it.position_ticks) || 0, r = Number(it.runtime_ticks) || 0;
  return p > 0 && r > 0 ? Math.min(100, Math.max(2, (p / r) * 100)) : 0;
}
function epCount(it) {
  if (it.type === 'series') return Number(it.episode_count) || 0;
  if (it.type === 'season' || isAudioParent(it)) return Number(it.child_count) || 0;
  return 0;
}
function epBadgeHTML(it, cls) {
  if (isBoxSet(it) && it.child_count) {
    return `<span class="badge badge-ep ${cls || 'badge-tl'}" title="共 ${it.child_count} 部">${it.child_count}部</span>`;
  }
  const n = epCount(it);
  if (!n) return '';
  if (isAudioParent(it)) {
    return `<span class="badge badge-ep ${cls || 'badge-tl'}" title="已入库 ${n} ${audioUnit(it)}">${n}${audioUnit(it)}</span>`;
  }
  // Badge = total episodes in library, matching the player
  // badge (2026-12-19: 《沉默的荣耀》 must read 39集， not
  // the unwatched count).
  return `<span class="badge badge-ep ${cls || 'badge-tl'}" title="已入库 ${n} 集">${n}集</span>`;
}
/* Poster quality badges (4K/HDR/DD+…) bottom-left, coexisting
   with the episode-count badge top-left; absent field renders
   nothing. */
function qualityBadgesHTML(it) {
  const badges = (it && Array.isArray(it.quality_badges) ? it.quality_badges : [])
    .filter(Boolean).slice(0, 3);
  if (!badges.length) return '';
  return `<span class="badge-qualities">${badges.map((b) =>
    `<span class="badge-q">${esc(b)}</span>`).join('')}</span>`;
}
const hasQuality = (it) => !!(it && Array.isArray(it.quality_badges) &&
  it.quality_badges.filter(Boolean).length);
function epLabel(it) {
  if (it.type === 'episode' && (it.season_no || it.episode_no)) {
    return `S${String(it.season_no || 0).padStart(2, '0')}E${String(it.episode_no || 0).padStart(2, '0')}`;
  }
  return '';
}
function remember(items) {
  (items || []).forEach((it) => { if (it && it.id != null) state.items.set(String(it.id), it); });
  return items || [];
}
/* Thumb with letter placeholder behind; while the poster loads
   the thumb shimmers (is-loading), on error the img removes
   itself and the letter placeholder stays (is-error). */
const posterImg = (url) => `<img src="${esc(url)}" alt="" loading="lazy"
  onload="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-loaded')"
  onerror="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-error');this.remove()">`;
/* Audio items/libraries get a note/headphones placeholder
   (still behind the poster, so a broken cover falls back to it)
   instead of the title's first letter. */
const phHTML = (name, type) => isAudioType(type)
  ? `<span class="ph ph-audio" aria-hidden="true">${icon(type === 'audiobook' || type === 'audiobooks' ? 'headphones' : 'music')}</span>`
  : `<span class="ph">${esc((String(name || 'T').trim()[0] || 'T'))}</span>`;
function thumbHTML(url, name, cls, type) {
  return `<div class="thumb ${cls || ''}${url ? ' is-loading' : ''}">${phHTML(name, type)}${url ? posterImg(url) : ''}</div>`;
}
/* Hero backdrop: near-fullscreen cover crop. A single w780
   source upscales ~3x on a retina phone (blur + heavy side
   crop), so offer w780/w1280/w1920(=TMDB original) and let
   sizes account for the portrait crop: on mobile the cover
   scale is height-driven, needing ~1.7x viewport width. */
function heroThumbHTML(it, first) {
  const url = it.backdrop_url || it.poster_url;
  if (!url) return thumbHTML('', it.name, '', it.type);
  const sized = (w) => url.replace(/([?&])w=\d+/, `$1w=${w}`);
  const srcset = /[?&]w=\d+/.test(url)
    ? ` srcset="${esc(sized(780))} 780w, ${esc(sized(1280))} 1280w, ${esc(sized(1920))} 1920w"` +
      ' sizes="(max-width: 900px) 170vw, 100vw"'
    : '';
  return `<div class="thumb is-loading">${phHTML(it.name, it.type)}<img src="${esc(url)}"${srcset} alt=""` +
    ` ${first ? 'fetchpriority="high"' : 'loading="lazy"'} decoding="async"` +
    ` onload="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-loaded')"` +
    ` onerror="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-error');this.remove()"></div>`;
}
const toastSeen = new Map();
function toast(msg, isErr) {
  const now = Date.now();
  if (now - (toastSeen.get(msg) || 0) < 3000) return;
  toastSeen.set(msg, now);
  const el = document.createElement('div');
  el.className = 'toast' + (isErr ? ' err' : '');
  el.textContent = msg;
  $('#toast-wrap').appendChild(el);
  setTimeout(() => { el.style.opacity = '0'; setTimeout(() => el.remove(), 250); }, 3200);
}
function loadingHTML() { return '<div class="skeleton-grid" aria-label="加载中">' + '<div class="skeleton-card"></div>'.repeat(12) + '</div>'; }
function emptyHTML(title, sub) {
  return `<div class="state"><div class="state-icon">${icon('film')}</div><h2>${esc(title)}</h2><p>${esc(sub || '')}</p></div>`;
}
/* C4 说明收 i（与 8220 setting-hint / 8360 infoNote 同形）：
   长说明默认折叠，点 i 展开；风险提示仍常显不收。 */
function infoNote(text) {
  return `<button type="button" class="info-btn" aria-expanded="false" aria-label="查看说明" title="查看说明">i</button><span class="info-note" hidden>${esc(text)}</span>`;
}
document.addEventListener('click', (e) => {
  const b = e.target.closest('.info-btn');
  if (!b) return;
  const note = b.nextElementSibling;
  if (!note || !note.classList.contains('info-note')) return;
  note.hidden = !note.hidden;
  b.setAttribute('aria-expanded', note.hidden ? 'false' : 'true');
});
function errorHTML(msg) {
  return `<div class="state"><div class="state-icon">${icon('refresh')}</div><h2>加载失败</h2><p>${esc(msg || '请检查网络后重试')}</p>
    <button class="btn btn-primary" data-action="retry">重试</button></div>`;
}

/* ---------------- API ---------------- */
const friendlyErr = (m) => {
  const msg = String(m == null ? '' : m).trim();
  if (!msg || msg === 'internal') return '服务器内部错误，请稍后重试';
  if (msg === 'collection not found') return '合集不存在';
  if (/failed to fetch|load failed|networkerror|network request failed/i.test(msg)) {
    return '网络连接失败，请检查网络后重试';
  }
  return msg.replace(/（[a-z][a-z0-9_]*=[^）]*）/g, '');
};
async function api(path, opts) {
  const o = Object.assign({ credentials: 'same-origin', headers: {} }, opts || {});
  o.headers = Object.assign({}, o.headers, { 'X-Tesea-Request': '1' });
  if (o.body != null && typeof o.body !== 'string') {
    o.headers['Content-Type'] = 'application/json';
    o.body = JSON.stringify(o.body);
  }
  /* Every API call times out: a hung request used to leave
     pages on the spinner forever with no error state. */
  const timeout = o.timeout != null ? o.timeout : 30000;
  delete o.timeout;
  const ctl = new AbortController();
  let timedOut = false;
  const timer = timeout > 0
    ? setTimeout(() => { timedOut = true; ctl.abort(); }, timeout) : null;
  if (o.signal) {
    if (o.signal.aborted) ctl.abort();
    else o.signal.addEventListener('abort', () => ctl.abort(), { once: true });
  }
  o.signal = ctl.signal;
  let res;
  try {
    res = await fetch(path, o);
  } catch (e) {
    const err = new Error(timedOut ? '请求超时，请重试' : '网络连接失败，请检查网络后重试');
    err.network = true; err.timedOut = timedOut;
    throw err;
  } finally {
    if (timer) clearTimeout(timer);
  }
  let data = null;
  const text = await res.text();
  if (text) { try { data = JSON.parse(text); } catch (e) { data = null; } }
  if (res.status === 401 && !path.startsWith('/api/auth/')) {
    sessionExpired();
    const err = new Error('登录已过期，请重新登录');
    err.status = 401;
    throw err;
  }
  if (!res.ok) {
    const err = new Error(friendlyErr((data && (data.error || data.message)) || `请求失败（${res.status}）`));
    err.status = res.status;
    err.data = data;
    throw err;
  }
  return data;
}
const apiGet = (p, opts) => api(p, opts);
const apiPost = (p, body, opts) => api(p, Object.assign({ method: 'POST', body: body == null ? {} : body }, opts || {}));
const apiPut = (p, body) => api(p, { method: 'PUT', body: body == null ? {} : body });
const apiDelete = (p) => api(p, { method: 'DELETE' });

/* ---------------- prefs （首页货架 / 本地主题 / 最近搜索） ----------------
   GET/PUT /api/prefs；访客 PUT 403，前端访客只存 localStorage。
   theme.mode 为空 = 跟随 8220 管理端主题（不破坏原跟随）。 */
function defaultPrefs() {
  return {
    home: { order: [], hidden: [], style: 'poster' },
    theme: { mode: '', brand: '', perf: '' },
    recent_searches: [],
  };
}
function normalizePrefs(p) {
  const d = defaultPrefs();
  if (!p || typeof p !== 'object') return d;
  const home = (p.home && typeof p.home === 'object') ? p.home : {};
  const theme = (p.theme && typeof p.theme === 'object') ? p.theme : {};
  return {
    home: {
      order: Array.isArray(home.order) ? home.order.map(String) : [],
      hidden: Array.isArray(home.hidden) ? home.hidden.map(String) : [],
      style: home.style === 'compact' ? 'compact' : 'poster',
    },
    theme: {
      mode: ['light', 'dark', 'system'].includes(theme.mode) ? theme.mode : '',
      brand: ['amber', 'blue', 'vivid'].includes(theme.brand) ? theme.brand : '',
      perf: theme.perf === 'smooth' ? 'smooth' : (theme.perf === 'rich' ? 'rich' : ''),
    },
    recent_searches: Array.isArray(p.recent_searches)
      ? p.recent_searches.map(String).filter(Boolean).slice(0, 10) : [],
  };
}
function prefs() {
  if (!state.prefs) {
    let local = null;
    try { local = JSON.parse(localStorage.getItem('tesea-prefs') || 'null'); } catch (e) { /* ignore */ }
    state.prefs = normalizePrefs(local);
  }
  return state.prefs;
}
function hasLocalTheme() {
  const t = prefs().theme;
  return !!(t.mode || t.brand || t.perf);
}
function applyPrefsTheme() {
  const t = prefs().theme;
  const root = document.documentElement;
  if (!hasLocalTheme()) {
    try { localStorage.removeItem('tesea-local-theme'); } catch (e) { /* ignore */ }
    root.dataset.perf = 'rich';
    refreshTheme();
    return;
  }
  try {
    localStorage.setItem('tesea-local-theme',
      JSON.stringify({ mode: t.mode, brand: t.brand, perf: t.perf }));
  } catch (e) { /* ignore */ }
  if (t.mode) {
    const eff = t.mode === 'system'
      ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark') : t.mode;
    root.dataset.theme = eff;
    const meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute('content', eff === 'light' ? '#f5f3ee' : '#0a0c10');
  }
  if (t.brand) root.dataset.colorStyle = t.brand;
  root.dataset.perf = t.perf === 'smooth' ? 'smooth' : 'rich';
}
let prefsSaveTimer = null;
function savePrefs(showToast) {
  const p = prefs();
  try { localStorage.setItem('tesea-prefs', JSON.stringify(p)); } catch (e) { /* ignore */ }
  applyPrefsTheme();
  if (isGuest() || !state.me) {
    if (showToast) toast('已保存（访客仅存本机）');
    return Promise.resolve();
  }
  clearTimeout(prefsSaveTimer);
  return new Promise((resolve) => {
    prefsSaveTimer = setTimeout(async () => {
      try {
        await apiPut('/api/prefs', p);
        if (showToast) toast('已保存');
      } catch (ex) {
        toast(`保存失败：${ex.message}（已存本机）`, true);
      }
      resolve();
    }, 250);
  });
}
async function loadPrefs() {
  prefs(); /* local first: first paint already has shelf/theme */
  applyPrefsTheme();
  if (isGuest()) { state.prefsLoaded = true; return; }
  try {
    const remote = await apiGet('/api/prefs');
    state.prefs = normalizePrefs(remote);
    try { localStorage.setItem('tesea-prefs', JSON.stringify(state.prefs)); } catch (e) { /* ignore */ }
    applyPrefsTheme();
  } catch (e) { /* keep local prefs; endpoint may lag backend */ }
  state.prefsLoaded = true;
}
function recordRecentSearch(q) {
  const term = String(q || '').trim();
  if (!term) return;
  const p = prefs();
  p.recent_searches = [term].concat(p.recent_searches.filter((x) => x !== term)).slice(0, 10);
  savePrefs(false);
}
/* ---------------- auth ---------------- */
function showAuth(setup) {
  state.setupRequired = !!setup;
  $('#app').hidden = true;
  $('#auth-view').hidden = false;
  $('#auth-totp-wrap').hidden = true;
  $('#auth-totp').value = '';
  $('#auth-title').textContent = setup ? '首次设置' : '登录';
  $('#auth-sub').textContent = setup ? '创建管理员账号，开始使用 Tesea' : '登录后继续观看你的媒体库';
  $('#auth-submit').textContent = setup ? '创建并进入' : '登录';
  $('#auth-confirm-wrap').hidden = !setup;
  $('#auth-remember-wrap').hidden = !!setup;
  $('#auth-password').autocomplete = setup ? 'new-password' : 'current-password';
  $('#auth-error').hidden = true;
  setTimeout(() => $('#auth-username').focus(), 50);
}
async function enterApp() {
  const me = await apiGet('/api/auth/me');
  state.me = me;
  $('#auth-totp-wrap').hidden = true;
  $('#auth-totp').value = '';
  $('#auth-view').hidden = true;
  $('#app').hidden = false;
  $('#side-username').textContent = me.username || '';
  const teseaLink = $('#tesea-link'); if (teseaLink) teseaLink.hidden = !me.is_admin;
  document.querySelectorAll('[data-end-switch]')
    .forEach((slot) => { slot.hidden = false; });
  const adminSec = $('#side-admin-sec'), adminNav = $('#side-admin-nav');
  if (adminSec) adminSec.hidden = !me.is_admin;
  if (adminNav) adminNav.hidden = !me.is_admin;
  $('#side-avatar').textContent = (String(me.username || 'T').trim()[0] || 'T');
  await Promise.all([loadSidebarLibraries(), loadPrefs()]);
  route();
}
$('#auth-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const username = $('#auth-username').value.trim();
  const password = $('#auth-password').value;
  const err = $('#auth-error'), btn = $('#auth-submit');
  const fail = (m) => { err.textContent = m; err.hidden = false; };
  if (!username || !password) return fail('请输入用户名和密码');
  if (state.setupRequired && password !== $('#auth-confirm').value) return fail('两次输入的密码不一致');
  btn.disabled = true;
  try {
    if (state.setupRequired) await apiPost('/api/auth/setup', { username, password });
    else await apiPost('/api/auth/login', {
      username, password, remember: $('#auth-remember').checked,
      totp_code: $('#auth-totp').value.trim(),
    });
    $('#auth-password').value = ''; $('#auth-confirm').value = ''; $('#auth-totp').value = '';
    await enterApp();
  } catch (ex) {
    /* Backend: 401 {error:'需要二次验证码', totp_required:true}
       once the password checks out; resubmit with totp_code. */
    if (!state.setupRequired && ex.data && ex.data.totp_required) {
      $('#auth-totp-wrap').hidden = false;
      $('#auth-totp').value = '';
      fail(ex.message || '需要二次验证码');
      setTimeout(() => $('#auth-totp').focus(), 30);
    } else fail(ex.message || '操作失败，请重试');
  } finally { btn.disabled = false; }
});
$('#auth-username').addEventListener('input', () => {
  $('#auth-totp-wrap').hidden = true;
  $('#auth-totp').value = '';
});
/* 管理入口：端口推导见 adminURL()；点击同页直跳（会话
   cookie 不分端口，登录态直接有效）。 */
(() => {
  const a = $('#tesea-link');
  if (!a) return;
  a.href = adminURL();
  a.addEventListener('click', (e) => { e.preventDefault(); goAdmin(); });
})();
/* Logout / session expiry: stop music + video, close the
   player overlay and drop anything the next account must not
   see. Playback progress is reported first, while the
   session still works on the logout path. */
function cleanupSession() {
  stopRouteEffects();
  closePlayer();
  closeAudioDock();
  if ('mediaSession' in navigator) {
    try { navigator.mediaSession.metadata = null; } catch (e) { /* best effort */ }
  }
  state.me = null; state.libraries = []; state.librariesError = null;
  state.prefs = null; state.prefsLoaded = false;
  const adminSec = $('#side-admin-sec'), adminNav = $('#side-admin-nav');
  if (adminSec) adminSec.hidden = true;
  if (adminNav) adminNav.hidden = true;
  state.items.clear();
  searchResults = []; closeSearch(); searchInput.value = '';
  $('#toast-wrap').innerHTML = '';
  view.innerHTML = '';
  $('#side-libs').innerHTML = '';
  $('#side-username').textContent = '';
  $('#side-avatar').textContent = 'T';
  $('#auth-password').value = ''; $('#auth-confirm').value = '';
  closeSidebar();
}
let sessionExpiredAt = 0;
function sessionExpired() {
  const now = Date.now();
  if (now - sessionExpiredAt < 2000) return; /* parallel 401s */
  sessionExpiredAt = now;
  cleanupSession();
  showAuth(false);
}
$('#logout-btn').addEventListener('click', async () => {
  cleanupSession();
  try { await apiPost('/api/auth/logout', {}); } catch (e) { /* cookie may already be gone */ }
  showAuth(false);
});

/* ---------------- sidebar ---------------- */
async function loadSidebarLibraries() {
  try {
    const libs = await apiGet('/api/libraries');
    state.libraries = Array.isArray(libs) ? libs : [];
    state.librariesError = null;
  } catch (e) {
    /* A failed load is not an empty library list. */
    state.librariesError = e.message;
  }
  renderSidebarLibraries();
}
function renderSidebarLibraries() {
  const box = $('#side-libs');
  if (state.librariesError && !state.libraries.length) {
    box.innerHTML = `<div class="side-link" style="cursor:default"><span>媒体库加载失败</span></div>
      <button class="side-link" id="side-libs-retry" type="button"><span>重试</span></button>`;
    const retry = $('#side-libs-retry', box);
    if (retry) retry.addEventListener('click', () => loadSidebarLibraries());
    setSidebar($('#sidebar').classList.contains('open'));
    return;
  }
  if (!state.libraries.length) {
    box.innerHTML = '<div class="side-link" style="cursor:default"><span>暂无媒体库</span></div>';
    return;
  }
  box.innerHTML = state.libraries.map((lib) => `
    <a class="side-link" data-nav="library-${esc(lib.id)}" href="#/library/${esc(lib.id)}">
      ${lib.type === 'music' ? icon('music') : lib.type === 'audiobooks' ? icon('headphones') : lib.type === 'tvshows' || lib.type === 'series' || lib.type === 'tv' ? icon('tv') : icon('film')}
      <span>${esc(lib.name)}</span>
      <span class="side-count">${esc(lib.item_count != null ? lib.item_count : 0)}</span>
    </a>`).join('');
  markActiveNav();
  setSidebar($('#sidebar').classList.contains('open'));
}
function markActiveNav() {
  const r = parseRoute();
  const key = r.name === 'library' ? `library-${r.id}`
    : r.name === 'collection' ? 'collections'
    : r.name === 'rule' || r.name === 'rule-edit' ? 'rules'
    : r.name === 'item' || r.name === 'search' || r.name === 'person' ? '' : r.name;
  $$('[data-nav]').forEach((a) => a.classList.toggle('active', a.dataset.nav === key));
  placeTabIndicator();
}
/* C1 底栏胶囊滑动指示器 + C7 回到顶部（8320） */
function placeTabIndicator() {
  const bar = $('#tabbar');
  if (!bar) return;
  let ind = bar.querySelector('.tab-indicator');
  if (!ind) {
    ind = document.createElement('span');
    ind.className = 'tab-indicator';
    ind.setAttribute('aria-hidden', 'true');
    bar.prepend(ind);
  }
  const items = $$('.tab-link', bar);
  const active = items.find((a) => a.classList.contains('active')) || items[0];
  if (!active) return;
  requestAnimationFrame(() => {
    ind.style.width = active.offsetWidth + 'px';
    ind.style.transform = `translateX(${active.offsetLeft - 6}px)`;
  });
}
window.addEventListener('resize', placeTabIndicator, { passive: true });
(() => {
  const b = document.createElement('button');
  b.className = 'back-top'; b.type = 'button'; b.textContent = '↑';
  b.setAttribute('aria-label', '回到顶部');
  document.body.appendChild(b);
  const onScroll = () => b.classList.toggle('show', window.scrollY > 600);
  window.addEventListener('scroll', onScroll, { passive: true });
  onScroll();
  b.addEventListener('click', () => window.scrollTo({ top: 0,
    behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' }));
})();
/* inert fallback for older WKWebView without inert support. */
function setFocusable(root, enabled) {
  if (!root) return;
  root.inert = !enabled;
  $$('a[href],button,input,select,textarea,[tabindex]', root).forEach((el) => {
    if (!enabled) {
      if (el.dataset.inertTab === undefined) {
        el.dataset.inertTab = el.hasAttribute('tabindex') ? el.getAttribute('tabindex') : '';
      }
      el.setAttribute('tabindex', '-1');
    } else if (el.dataset.inertTab !== undefined) {
      if (el.dataset.inertTab === '') el.removeAttribute('tabindex');
      else el.setAttribute('tabindex', el.dataset.inertTab);
      delete el.dataset.inertTab;
    }
  });
}
const drawerMq = window.matchMedia('(max-width: 900px)');
function setSidebar(open) {
  const bar = $('#sidebar');
  bar.classList.toggle('open', open);
  /* Closed mobile drawer is off-canvas: keep its links out of
     the tab order / accessibility tree. Desktop capsule is
     always visible, never inert. */
  const offCanvas = drawerMq.matches && !open;
  setFocusable(bar, !offCanvas);
  if (offCanvas) bar.setAttribute('aria-hidden', 'true');
  else bar.removeAttribute('aria-hidden');
  $('#scrim').hidden = !open;
  $('#menu-btn').setAttribute('aria-expanded', open ? 'true' : 'false');
  document.body.style.overflow = open ? 'hidden' : '';
}
if (drawerMq.addEventListener) {
  drawerMq.addEventListener('change', () =>
    setSidebar($('#sidebar').classList.contains('open') && drawerMq.matches));
}
setSidebar(false);
function closeSidebar() { setSidebar(false); }
$('#menu-btn').addEventListener('click', () => {
  setSidebar(!$('#sidebar').classList.contains('open'));
});
$('#scrim').addEventListener('click', closeSidebar);
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && $('#sidebar').classList.contains('open')) closeSidebar();
});
/* Swipe left on the open drawer closes it. */
let drawerTouchX = null;
$('#sidebar').addEventListener('touchstart', (e) => {
  drawerTouchX = e.touches[0].clientX;
}, { passive: true });
$('#sidebar').addEventListener('touchend', (e) => {
  if (drawerTouchX != null && e.changedTouches[0].clientX - drawerTouchX < -56) closeSidebar();
  drawerTouchX = null;
}, { passive: true });
$('#sidebar').addEventListener('click', (e) => { if (e.target.closest('a')) closeSidebar(); });

/* Search lives in the top capsule on desktop and in the mobile
   topbar; move the one node across the breakpoint. */
(() => {
  const wrap = $('#search-wrap'), slot = $('#sidebar-search'), bar = $('.topbar');
  if (!wrap || !slot || !bar) return;
  const mq = window.matchMedia('(max-width: 900px)');
  const place = () => { (mq.matches ? bar : slot).appendChild(wrap); };
  place();
  if (mq.addEventListener) mq.addEventListener('change', place);
})();

/* ---------------- search ---------------- */
const searchInput = $('#search-input'), searchDrop = $('#search-drop');
let searchTimer = null, searchSeq = 0, searchSel = -1, searchResults = [];
function closeSearch() { searchDrop.hidden = true; searchSel = -1; }
searchInput.addEventListener('input', () => {
  clearTimeout(searchTimer);
  const q = searchInput.value.trim();
  if (!q) { closeSearch(); return; }
  searchTimer = setTimeout(() => runSearchDrop(q), 300);
});
/* Search covers films, series, albums, audiobooks and tracks;
   actor-name matches arrive as the credited works. */
function searchRowMeta(it) {
  return [it.year || '', typeLabel(it.type), epLabel(it),
    isAudioParent(it) && it.child_count ? `${it.child_count} ${audioUnit(it)}` : '',
    isBoxSet(it) && it.child_count ? `${it.child_count} 部` : '',
    isAudioLeaf(it) ? clockText(it.runtime_ticks) : '',
    it.series_name && it.type === 'episode' ? it.series_name : '',
  ].filter(Boolean).join(' · ');
}
let searchCtl = null;
async function runSearchDrop(q) {
  const seq = ++searchSeq;
  searchDrop.hidden = false;
  searchDrop.innerHTML = '<div class="search-empty">搜索中…</div>';
  /* 下拉只渲染 8 条：quick=1 走轻量路径（免 COUNT/全量去重
     扫描/徽章），旧键请求直接 abort 不在服务端排队。 */
  if (searchCtl) searchCtl.abort();
  searchCtl = new AbortController();
  try {
    const data = await apiGet(`/api/search?quick=1&limit=8&q=${encodeURIComponent(q)}`,
      { signal: searchCtl.signal });
    if (seq !== searchSeq) return;
    searchResults = remember((data && data.items) || []).slice(0, 8);
    searchSel = -1;
    if (!searchResults.length) {
      searchDrop.innerHTML = `<div class="search-empty">没有找到「${esc(q)}」</div>`;
      return;
    }
    searchDrop.innerHTML = searchResults.map((it, i) => `
      <div class="search-row" role="option" aria-selected="false" data-idx="${i}">
        ${thumbHTML(it.poster_url, it.name, '', it.type)}
        <div class="search-row-main">
          <div class="search-row-name">${esc(it.name)}</div>
          <div class="search-row-meta">${esc(searchRowMeta(it))}</div>
        </div>${isAudioType(it.type)
          ? `<span class="search-row-kind" aria-hidden="true">${icon(it.type === 'audiobook' ? 'headphones' : 'music')}</span>`
          : ratingHTML(it)}
      </div>`).join('') +
      `<button class="search-all" type="button">查看全部结果</button>`;
    $$('.search-row', searchDrop).forEach((row) => row.addEventListener('click', () => {
      const it = searchResults[Number(row.dataset.idx)];
      closeSearch(); if (it) location.hash = itemHref(it);
    }));
    $('.search-all', searchDrop).addEventListener('click', () => goSearchPage(q));
  } catch (ex) {
    if (seq === searchSeq) searchDrop.innerHTML = `<div class="search-empty">${esc(ex.message)}</div>`;
  }
}
function goSearchPage(q) {
  closeSearch(); searchInput.blur();
  location.hash = `#/search?q=${encodeURIComponent(q)}`;
}
searchInput.addEventListener('keydown', (e) => {
  if (e.key === 'Enter') {
    e.preventDefault();
    const q = searchInput.value.trim();
    if (!q) return;
    if (searchSel >= 0 && searchResults[searchSel]) {
      closeSearch(); location.hash = itemHref(searchResults[searchSel]);
    } else goSearchPage(q);
  } else if (e.key === 'Escape') { closeSearch(); searchInput.blur(); }
  else if ((e.key === 'ArrowDown' || e.key === 'ArrowUp') && !searchDrop.hidden && searchResults.length) {
    e.preventDefault();
    searchSel = e.key === 'ArrowDown'
      ? Math.min(searchResults.length - 1, searchSel + 1)
      : Math.max(-1, searchSel - 1);
    $$('.search-row', searchDrop).forEach((r, i) => {
      r.classList.toggle('sel', i === searchSel);
      r.setAttribute('aria-selected', i === searchSel ? 'true' : 'false');
    });
  }
});
searchInput.addEventListener('focus', () => {
  if (searchInput.value.trim() && searchDrop.innerHTML) searchDrop.hidden = false;
});
document.addEventListener('click', (e) => { if (!e.target.closest('.search-wrap')) closeSearch(); });
document.addEventListener('keydown', (e) => {
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
    e.preventDefault();
    if (!$('#app').hidden) { searchInput.focus(); searchInput.select(); }
  }
  if (e.key === 'Escape' && !$('#player').hidden) closePlayer();
});

/* ---------------- cards ---------------- */
function cardHTML(it, opts) {
  const o = opts || {};
  const pct = progressPct(it);
  const meta = [it.year || '', typeLabel(it.type),
    isAudioParent(it) && it.child_count ? `${it.child_count} ${audioUnit(it)}` : '',
    isBoxSet(it) && it.child_count ? `${it.child_count} 部` : '',
    isAudioLeaf(it) ? clockText(it.runtime_ticks) : ''].filter(Boolean).join(' · ');
  const label = o.resume
    ? `继续播放 ${it.series_name && it.type === 'episode' ? it.series_name : it.name}`
    : [it.name, typeLabel(it.type), it.year || ''].filter(Boolean).join('，');
  return `<article class="card ${o.cls || ''}" data-item="${esc(it.id)}"${isBoxSet(it) ? ` data-col="${esc(it.collection_id)}"` : ''}${o.resume ? ' data-resume="1"' : ''} tabindex="0" role="link" aria-label="${esc(label)}">
    <div class="thumb${(o.wide && it.backdrop_url) || it.poster_url ? ' is-loading' : ''}${hasQuality(it) ? ' has-quality' : ''}">${phHTML(it.name, it.type)}
      ${o.wide && it.backdrop_url ? posterImg(it.backdrop_url)
        : it.poster_url ? posterImg(it.poster_url) : ''}
      ${epLabel(it) ? `<span class="badge badge-tl">${esc(epLabel(it))}</span>` : epBadgeHTML(it)}
      ${it.played ? `<span class="badge badge-tr badge-check">${icon('check')}${isAudioType(it.type) ? '已听' : '已看'}</span>`
        : it.favorite ? `<span class="badge badge-tr">${icon('heart')}</span>`
        : ratingHTML(it) ? `<span class="badge badge-tr">${ratingHTML(it)}</span>` : ''}
      ${qualityBadgesHTML(it)}
      ${o.resume ? `<span class="resume-play" aria-hidden="true">${icon('play')}<span>继续播放</span></span>` : ''}
      <span class="card-hover" aria-hidden="true"><span>${icon(o.resume ? 'play' : isAudioParent(it) ? (it.type === 'audiobook' ? 'headphones' : 'music') : 'detail')}</span></span>
      <div class="card-overlay">
        <div class="card-name">${esc(it.series_name && it.type === 'episode' ? it.series_name : it.name)}</div>
      </div>
      ${pct ? `<span class="progress"><i style="width:${pct}%"></i></span>` : ''}
    </div>
  </article>`;
}
function sectionHTML(title, inner, moreHref, count) {
  if (!inner) return '';
  return `<section class="section"><div class="section-head"><h2>${esc(title)}</h2>${
    count != null && count !== '' ? `<span class="section-count">${esc(count)}</span>` : ''
  }<span class="section-line"></span>
    ${moreHref ? `<a class="more" href="${esc(moreHref)}">查看全部 →</a>` : ''}</div>${inner}</section>`;
}
/* 横版小卡（首页货架 compact 风格 / 列表视图共用骨架） */
function compactCardHTML(it) {
  const pct = progressPct(it);
  const meta = [it.year || '', typeLabel(it.type), ratingHTML(it) ? '' : '',
    isAudioParent(it) && it.child_count ? `${it.child_count} ${audioUnit(it)}` : '',
    isBoxSet(it) && it.child_count ? `${it.child_count} 部` : '',
    epLabel(it)].filter(Boolean).join(' · ');
  return `<article class="compact-card" data-item="${esc(it.id)}"${isBoxSet(it) ? ` data-col="${esc(it.collection_id)}"` : ''} tabindex="0" role="link"
      aria-label="${esc(it.name)}">
    ${thumbHTML(it.backdrop_url || it.poster_url, it.name, 'compact-thumb', it.type)}
    <div class="compact-main">
      <div class="compact-name">${esc(it.series_name && it.type === 'episode' ? it.series_name : it.name)}</div>
      <div class="compact-meta">${ratingHTML(it)}<span>${esc(meta)}</span></div>
      ${pct ? `<span class="audio-progress"><i style="width:${pct}%"></i></span>` : ''}
    </div>
    ${epBadgeHTML(it, 'compact-badge')}
  </article>`;
}
/* Shared display format across 8220/8320/8360: local
   MM-DD HH:MM:SS. Invalid / Go zero time shows —, never the
   raw ISO string. API wire formats are unchanged. */
function fmtTime(v) {
  if (!v) return '—';
  const d = new Date(v);
  if (Number.isNaN(d.getTime()) || d.getFullYear() <= 1) return '—';
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}
/* 通用确认 / 输入弹窗（删除、重置密码等）；不用原生
   confirm，飞牛内置浏览器里样式与触控都不可控。 */
function modalHTML(title, bodyHTML, okLabel, danger) {
  return `<div class="modal-scrim" data-modal>
    <div class="modal-card" role="dialog" aria-modal="true" aria-label="${esc(title)}">
      <h2>${esc(title)}</h2>
      <div class="modal-body">${bodyHTML}</div>
      <div class="modal-actions">
        <button class="btn btn-sm" type="button" data-modal-cancel>取消</button>
        <button class="btn btn-sm ${danger ? 'btn-danger' : 'btn-primary'}" type="button" data-modal-ok>${esc(okLabel || '确定')}</button>
      </div>
    </div>
  </div>`;
}
function openModal(title, bodyHTML, okLabel, danger) {
  return new Promise((resolve) => {
    const wrap = document.createElement('div');
    wrap.innerHTML = modalHTML(title, bodyHTML, okLabel, danger);
    const scrim = wrap.firstElementChild;
    document.body.appendChild(scrim);
    const done = (val) => { scrim.remove(); resolve(val); };
    $('[data-modal-cancel]', scrim).addEventListener('click', () => done(null));
    scrim.addEventListener('click', (e) => { if (e.target === scrim) done(null); });
    $('[data-modal-ok]', scrim).addEventListener('click', () => done(scrim));
    const input = $('input', scrim);
    if (input) setTimeout(() => input.focus(), 30);
    scrim.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') done(null);
      if (e.key === 'Enter' && e.target.tagName === 'INPUT') {
        e.preventDefault(); done(scrim);
      }
    });
  });
}
async function confirmAction(title, msg, okLabel) {
  const scrim = await openModal(title, `<p class="set-note">${esc(msg)}</p>`, okLabel || '确定', true);
  return !!scrim;
}
async function promptAction(title, label, type) {
  const scrim = await openModal(title,
    `<label class="field set-field"><span>${esc(label)}</span>
     <input class="txt" type="${esc(type || 'text')}" autocomplete="off"></label>`, '确定', false);
  if (!scrim) return null;
  const input = $('input', scrim);
  return input ? input.value : null;
}
/* Back buttons return through history when this session has
   navigated inside the app; a cold landing (shared link /
   reload on the detail page) falls back to a fixed target. */
function goBack(fallback) {
  if (state.routeSeq > 1 && history.length > 1) history.back();
  else location.hash = fallback;
}
const backLinkHTML = (fallback) =>
  `<button class="back-link" type="button" data-back="${esc(fallback)}">${icon('back')}返回</button>`;
function openCard(card) {
  /* 进详情前显式存滚动：不依赖 scroll 事件时序 */
  if (LIST_ROUTES.includes(parseRoute().name)) {
    state.scrollByHash[location.hash] = window.scrollY;
  }
  /* Collapsed set card opens the collection page (both parts). */
  if (card.dataset.col) { location.hash = `#/collection/${card.dataset.col}`; return; }
  /* Continue-watching cards resume playback directly; every
     other card opens the detail page. */
  if (card.dataset.resume) {
    const it = state.items.get(String(card.dataset.item));
    if (it) { playItem(it); return; }
  }
  location.hash = `#/item/${card.dataset.item}`;
}
view.addEventListener('click', (e) => {
  if (e.target.closest('a[href^="#/"]') &&
      LIST_ROUTES.includes(parseRoute().name)) {
    state.scrollByHash[location.hash] = window.scrollY;
  }
  if (e.target.closest('[data-action="retry"]')) { route(); return; }
  const back = e.target.closest('[data-back]');
  if (back) { goBack(back.dataset.back); return; }
  if (e.target.closest('[data-admin-link]')) { goAdmin(); return; }
  if (e.target.closest('[data-music-link]')) { goMusic(); return; }
  if (e.target.closest('button,a')) return;
  const card = e.target.closest('[data-item]');
  if (card) openCard(card);
});
view.addEventListener('keydown', (e) => {
  if (e.key !== 'Enter' && e.key !== ' ') return;
  const card = e.target.closest && e.target.closest('[data-item]');
  if (card) { e.preventDefault(); openCard(card); }
});

/* ---------------- router ---------------- */
function parseRoute() {
  const raw = location.hash.replace(/^#/, '') || '/';
  const [path, qs] = raw.split('?');
  const parts = path.split('/').filter(Boolean);
  const query = new URLSearchParams(qs || '');
  if (!parts.length) return { name: 'home', query };
  if (parts.length === 2 && parts[0] === 'library') return { name: 'library', id: parts[1], query };
  if (parts.length === 2 && parts[0] === 'item') return { name: 'item', id: parts[1], query };
  if (parts.length === 2 && parts[0] === 'collection') return { name: 'collection', id: parts[1], query };
  if (parts.length === 2 && parts[0] === 'person') return { name: 'person', id: parts[1], query };
  if (parts.length === 2 && parts[0] === 'rule') return { name: 'rule', id: parts[1], query };
  if (parts.length === 2 && parts[0] === 'rule-edit') return { name: 'rule-edit', id: parts[1], query };
  if (parts.length === 2 && parts[0] === 'admin' &&
      ['libraries', 'settings', 'users'].includes(parts[1])) {
    return { name: `admin-${parts[1]}`, query };
  }
  if (parts.length === 1 && ['favorites', 'collections', 'search', 'settings',
      'rules', 'missing', 'history'].includes(parts[0])) {
    return { name: parts[0], query };
  }
  return { name: 'notfound', query };
}
function stopRouteEffects() {
  if (state.heroTimer) { clearTimeout(state.heroTimer); state.heroTimer = null; }
  if (state.observer) { state.observer.disconnect(); state.observer = null; }
}
async function route() {
  if ($('#app').hidden) return;
  const seq = ++state.routeSeq;
  state.navigating = true;
  stopRouteEffects(); closeSidebar(); closeSearch();
  document.title = 'Tesea';
  const r = parseRoute();
  document.body.dataset.route = r.name;
  markActiveNav();
  // C1: returning from detail/collection/person to a list
  // restores scroll (+ filters, in the page functions)
  // instead of jumping to the top with reset filters.
  state.returning = ['item', 'collection', 'person'].includes(state.prevRoute) &&
    LIST_ROUTES.includes(r.name);
  state.prevRoute = r.name;
  if (!state.returning) window.scrollTo(0, 0);
  const alive = () => seq === state.routeSeq;
  try {
    if (r.name === 'home') await pageHome(alive);
    else if (r.name === 'library') await pageLibrary(r.id, alive);
    else if (r.name === 'item') await pageDetail(r.id, alive);
    else if (r.name === 'favorites') await pageFavorites(alive);
    else if (r.name === 'collections') await pageCollections(alive);
    else if (r.name === 'collection') await pageCollection(r.id, alive);
    else if (r.name === 'search') await pageSearch(r.query.get('q') || '', alive);
    else if (r.name === 'person') await pagePerson(r.id, alive);
    else if (r.name === 'settings') await pageAccount(alive);
    else if (r.name === 'rules') await pageRules(alive);
    else if (r.name === 'rule') await pageRule(r.id, alive);
    else if (r.name === 'rule-edit') await pageRuleEdit(r.id, alive);
    else if (r.name === 'missing') await pageMissing(alive);
    else if (r.name === 'history') await pageHistory(alive);
    else if (r.name.startsWith('admin-')) {
      if (!isAdmin()) {
        document.title = '无权限 · Tesea';
        view.innerHTML = emptyHTML('仅管理员可用', '这个页面需要管理员账号，访客与普通用户为只读观看。') +
          '<div style="text-align:center"><a class="btn btn-primary" href="#/">回到首页</a></div>';
      } else if (r.name === 'admin-libraries') await pageAdminLibraries(alive);
      else if (r.name === 'admin-settings') await pageAdminSettings(alive);
      else await pageAdminUsers(alive);
    }
    else {
      document.title = '页面不存在 · Tesea';
      view.innerHTML = emptyHTML('页面不存在', '这个链接已经失效或地址有误。') +
        '<div style="text-align:center"><a class="btn btn-primary" href="#/">回到首页</a></div>';
    }
  } catch (ex) {
    if (alive() && !$('#app').hidden) view.innerHTML = errorHTML(ex.message);
  }
  if (alive() && state.returning) {
    const y = state.scrollByHash[location.hash];
    if (y > 0) {
      /* 列表分页补载期间高度在长，单次 scrollTo 会被钳住；
         1.5 秒内反复校正到目标，用户一滚就停。 */
      let deadline = Date.now() + 4000;
      const cancel = () => { deadline = 0; };
      window.addEventListener('wheel', cancel, { once: true, passive: true });
      window.addEventListener('touchstart', cancel, { once: true, passive: true });
      const fix = () => {
        if (!alive() || Date.now() > deadline) return;
        if (Math.abs(window.scrollY - y) > 4) {
          window.scrollTo(0, y);
          setTimeout(fix, 150);
        }
      };
      requestAnimationFrame(fix);
    }
  }
  setTimeout(() => { if (seq === state.routeSeq) state.navigating = false; }, 4200);
}
window.addEventListener('hashchange', route);

/* ---------------- home ---------------- */
const STAT_COLORS = ['#f59e0b', '#2dd4bf', '#60a5fa', '#a78bfa', '#fb7185', '#4ade80', '#facc15', '#94a3b8'];
function statsCardHTML(stats) {
  if (!stats || !Array.isArray(stats.libraries) || !stats.libraries.length) return '';
  const total = Number(stats.total_items) ||
    stats.libraries.reduce((s, l) => s + (Number(l.item_count) || 0), 0);
  if (!total) return '';
  const rows = stats.libraries.map((l, i) => {
    const count = Number(l.item_count) || 0;
    let share = Number(l.share);
    if (!Number.isFinite(share) || share <= 0) share = count / total;
    else if (share > 1) share /= 100;
    return { name: l.name || '媒体库', count, share, color: STAT_COLORS[i % STAT_COLORS.length] };
  }).filter((r) => r.count > 0);
  if (!rows.length) return '';
  return `<section class="section stats-section">
    <div class="section-head"><h2>馆藏概览</h2>
      <span class="section-count">${esc(stats.total_libraries != null ? stats.total_libraries : rows.length)} 个库 · ${esc(total)} 项</span>
      <span class="section-line"></span></div>
    <div class="stats-card">
      <div class="stats-bar" role="img" aria-label="各媒体库占比">${rows.map((r) =>
        `<i style="width:${Math.max(1.5, r.share * 100)}%;background:${r.color}" title="${esc(r.name)} ${Math.round(r.share * 100)}%"></i>`).join('')}</div>
      <div class="stats-legend">${rows.map((r) => `
        <span class="stats-item"><i style="background:${r.color}"></i>
          <span class="stats-name">${esc(r.name)}</span>
          <span class="stats-num">${esc(r.count)} · ${Math.round(r.share * 100)}%</span></span>`).join('')}
      </div>
    </div>
  </section>`;
}
function orderedShelves(shelves) {
  const p = prefs().home;
  const hidden = new Set(p.hidden);
  const list = (Array.isArray(shelves) ? shelves : [])
    .filter((s) => s && s.key != null && !hidden.has(String(s.key)));
  const rank = new Map(p.order.map((k, i) => [String(k), i]));
  return list.slice().sort((a, b) => {
    const ra = rank.has(String(a.key)) ? rank.get(String(a.key)) : Infinity;
    const rb = rank.has(String(b.key)) ? rank.get(String(b.key)) : Infinity;
    return ra - rb;
  });
}
async function pageHome(alive) {
  view.innerHTML = loadingHTML();
  const [data, colsData, unplayedData] = await Promise.all([
    apiGet('/api/home'),
    apiGet('/api/collections?limit=14').catch(() => null),
    apiGet('/api/media/items?unplayed=1&sort=added_desc&limit=14').catch(() => null),
  ]);
  if (!alive()) return;
  const cols = (Array.isArray(colsData) ? colsData
    : (colsData && Array.isArray(colsData.items) ? colsData.items : [])).slice(0, 14);
  const libs = data.libraries || [], hero = remember(data.hero || []),
    resume = remember(data.resume || []), recent = remember(data.recent || []);
  const recentIds = new Set(recent.map((it) => String(it.id)));
  const recentAudio = remember(data.recent_audio || [])
    .filter((it) => it && !recentIds.has(String(it.id)));
  if (libs.length) { state.libraries = libs; state.librariesError = null; renderSidebarLibraries(); }
  const shelvesData = Array.isArray(data.shelves) ? data.shelves : [];
  if (!libs.length && !recent.length && !hero.length && !shelvesData.length) {
    view.innerHTML = isAdmin()
      ? emptyHTML('媒体库还是空的', '去 Tesea 管理添加媒体库，内容会出现在这里。') +
        '<div style="text-align:center"><button class="btn btn-primary" type="button" data-admin-link>打开 Tesea 管理</button></div>'
      : emptyHTML('媒体库还是空的', '管理员尚未添加内容，稍后再来看看。');
    return;
  }
  let html = '';
  if (hero.length) {
    html += `<div class="hero" id="hero">${hero.map((it, i) => `
      <div class="hero-slide ${i === 0 ? 'on' : ''}"${i === 0 ? '' : ' inert aria-hidden="true"'}>
        ${heroThumbHTML(it, i === 0)}
        <div class="hero-shade"></div>
        <div class="hero-body">
          <div class="hero-kicker">精选推荐 · ${esc(typeLabel(it.type) || '推荐')}</div>
          <h1 class="hero-title">${esc(it.name)}</h1>
          <div class="hero-meta">${ratingHTML(it) ? `<span class="chip">${ratingHTML(it)}</span>` : ''}
            ${it.year ? `<span class="chip">${esc(it.year)}</span>` : ''}
            ${it.episode_count ? `<span class="chip">${esc(it.episode_count)} 集</span>` : ''}
            ${isAudioParent(it) && it.child_count ? `<span class="chip">${esc(it.child_count)} ${audioUnit(it)}</span>` : ''}
            ${isBoxSet(it) && it.child_count ? `<span class="chip">${esc(it.child_count)} 部</span>` : ''}
            ${runtimeText(it.runtime_ticks) ? `<span class="chip">${esc(runtimeText(it.runtime_ticks))}</span>` : ''}
            ${(Array.isArray(it.quality_badges) ? it.quality_badges.filter(Boolean).slice(0, 3) : [])
              .map((b) => `<span class="chip chip-quality">${esc(b)}</span>`).join('')}
            ${(it.genres || []).slice(0, 3).map((g) => `<span class="chip chip-genre">${esc(g)}</span>`).join('')}
          </div>
          ${it.overview ? `<p class="hero-overview">${esc(it.overview)}</p>` : ''}
          <div class="hero-actions">
            ${isBoxSet(it)
              ? `<a class="btn btn-primary" href="${esc(itemHref(it))}"${i === 0 ? '' : ' tabindex="-1" data-inert-tab=""'}>${icon('detail')}查看合集</a>`
              : `<button class="btn btn-primary" data-hero-play="${esc(it.id)}"${i === 0 ? '' : ' tabindex="-1" data-inert-tab=""'}>${icon('play')}立即播放</button>
            <a class="btn btn-ghost" href="#/item/${esc(it.id)}"${i === 0 ? '' : ' tabindex="-1" data-inert-tab=""'}>查看详情</a>`}
          </div>
        </div>
        ${it.poster_url ? `<div class="hero-poster-wrap">${thumbHTML(it.poster_url, it.name, 'hero-poster', it.type)}${epBadgeHTML(it)}</div>` : ''}
      </div>`).join('')}
      ${hero.length > 1 ? `<div class="hero-dots">${hero.map((_, i) =>
        `<button class="hero-dot ${i === 0 ? 'on' : ''}" data-dot="${i}" aria-label="第 ${i + 1} 张"></button>`).join('')}</div>` : ''}
    </div>`;
  }
  let shelves = '';
  if (resume.length) {
    shelves += sectionHTML('继续观看',
      `<div class="row-scroll wide">${resume.map((it) => cardHTML(it, { wide: true, cls: 'resume-card', resume: true })).join('')}</div>`);
  }
  if (recent.length) {
    shelves += sectionHTML('最近添加',
      `<div class="row-scroll">${recent.map((it) => cardHTML(it)).join('')}</div>`);
  }
  if (cols.length) {
    shelves += sectionHTML('系列合集',
      `<div class="row-scroll">${cols.map((c) => collectionCardHTML(c)).join('')}</div>`, '#/collections');
  }
  const unplayed = remember((unplayedData && unplayedData.items) || [])
    .filter((it) => it && !it.played && ['movie','series','episode','video','boxset'].includes(it.type));
  if (unplayed.length) {
    shelves += sectionHTML('未看精选',
      `<div class="row-scroll">${unplayed.map((it) => cardHTML(it)).join('')}</div>`, '#/history');
  }
  /* A1 每库 / 规则库货架：顺序、显隐、风格按 prefs.home */
  const style = prefs().home.style;
  orderedShelves(shelvesData).forEach((shelf) => {
    const items = remember(shelf.items || []);
    if (!items.length) return;
    const href = shelf.kind === 'rule' && shelf.rule_id != null
      ? `#/rule/${shelf.rule_id}`
      : shelf.library_id != null ? `#/library/${shelf.library_id}` : '';
    const inner = style === 'compact'
      ? `<div class="row-scroll compact-row">${items.map((it) => compactCardHTML(it)).join('')}</div>`
      : `<div class="row-scroll">${items.map((it) => cardHTML(it)).join('')}</div>`;
    shelves += sectionHTML(shelf.title || '媒体库', inner, href,
      shelf.item_count != null ? `${shelf.item_count} 项` : '');
  });
  shelves += statsCardHTML(data.stats);
  html += shelves ? `<div class="home-body">${shelves}</div>` : '';
  view.innerHTML = html;
  bindCollectionCards(view);
  $$('[data-hero-play]', view).forEach((btn) => btn.addEventListener('click', () => {
    const it = state.items.get(String(btn.dataset.heroPlay));
    if (it) playItem(it);
  }));
  setupHero(hero.length);
}
function setupHero(count) {
  if (count <= 1) return;
  const heroEl = $('#hero');
  if (!heroEl) return;
  let cur = 0, hover = false, touching = false;
  const show = (i) => {
    cur = (i + count) % count;
    $$('.hero-slide', heroEl).forEach((s, j) => {
      s.classList.toggle('on', j === cur);
      /* Invisible slides must not take keyboard focus. */
      setFocusable(s, j === cur);
      if (j === cur) s.removeAttribute('aria-hidden');
      else s.setAttribute('aria-hidden', 'true');
    });
    $$('.hero-dot', heroEl).forEach((d, j) => d.classList.toggle('on', j === cur));
  };
  // Auto-advance every 6s; any interaction (dot tap, swipe, hover
  // end, tab visible again) restarts the full 6s instead of firing
  // on the old schedule. Paused while hovering, touching, the tab
  // is hidden, or the player is open.
  const reducedMotion = window.matchMedia('(prefers-reduced-motion: reduce)');
  const schedule = () => {
    if (state.heroTimer) clearTimeout(state.heroTimer);
    state.heroTimer = null;
    /* No auto-rotation for reduced-motion users; dots and
       swipe still work. */
    if (reducedMotion.matches) return;
    state.heroTimer = setTimeout(tick, 6000);
  };
  if (reducedMotion.addEventListener) {
    reducedMotion.addEventListener('change', schedule);
  }
  const tick = () => {
    if (!heroEl.isConnected) return;
    if (!hover && !touching && !document.hidden && $('#player').hidden) show(cur + 1);
    schedule();
  };
  $$('.hero-dot', heroEl).forEach((d) => d.addEventListener('click', () => {
    show(Number(d.dataset.dot));
    schedule();
  }));
  heroEl.addEventListener('mouseenter', () => { hover = true; });
  heroEl.addEventListener('mouseleave', () => { hover = false; schedule(); });
  // Touch swipe: left = next, right = previous. (The old code set
  // paused=true on touchstart and never cleared it, so the first
  // touch on mobile stopped the carousel for good.)
  let startX = 0, startY = 0, swiped = false;
  heroEl.addEventListener('touchstart', (e) => {
    touching = true;
    swiped = false;
    startX = e.touches[0].clientX;
    startY = e.touches[0].clientY;
  }, { passive: true });
  heroEl.addEventListener('touchend', (e) => {
    touching = false;
    const dx = e.changedTouches[0].clientX - startX;
    const dy = e.changedTouches[0].clientY - startY;
    if (Math.abs(dx) > 40 && Math.abs(dx) > Math.abs(dy)) {
      swiped = true;
      show(cur + (dx < 0 ? 1 : -1));
    }
    schedule();
  }, { passive: true });
  heroEl.addEventListener('touchcancel', () => { touching = false; schedule(); }, { passive: true });
  // A swipe must not also click the play/detail controls under it.
  heroEl.addEventListener('click', (e) => {
    if (swiped) { e.preventDefault(); e.stopPropagation(); swiped = false; }
  }, true);
  const onVisible = () => {
    if (!heroEl.isConnected) {
      document.removeEventListener('visibilitychange', onVisible);
      return;
    }
    if (!document.hidden) schedule();
  };
  document.addEventListener('visibilitychange', onVisible);
  schedule();
}

/* ---------------- library (grid + sort + infinite scroll) ---------------- */
const SORTS = [
  ['added_desc', '最近添加'], ['name', '名称'], ['year_desc', '年份'],
  ['rating_desc', '评分'],
];
const LIB_VIEWS = [['poster', '海报墙'], ['wide', '横版'], ['list', '列表']];
const COUNTRY_OPTS = [['', '全部地区'], ['CN', '中国大陆'], ['HK', '香港'], ['TW', '台湾'],
  ['US', '美国'], ['JP', '日本'], ['KR', '韩国'], ['other', '其他']];
function listRowHTML(it) {
  const pct = progressPct(it);
  const meta = [it.year || '', typeLabel(it.type),
    isAudioParent(it) && it.child_count ? `${it.child_count} ${audioUnit(it)}` : '',
    isBoxSet(it) && it.child_count ? `${it.child_count} 部` : '',
    epLabel(it), (it.genres || []).slice(0, 2).join(' / ')].filter(Boolean).join(' · ');
  return `<article class="list-row" data-item="${esc(it.id)}"${isBoxSet(it) ? ` data-col="${esc(it.collection_id)}"` : ''} tabindex="0" role="link"
      aria-label="${esc(it.name)}">
    ${thumbHTML(it.poster_url, it.name, 'list-thumb', it.type)}
    <div class="list-main">
      <div class="list-name">${esc(it.series_name && it.type === 'episode' ? it.series_name : it.name)}</div>
      <div class="list-meta">${ratingHTML(it)}<span>${esc(meta)}</span></div>
      ${it.overview ? `<div class="list-overview">${esc(it.overview)}</div>` : ''}
      ${pct ? `<span class="audio-progress"><i style="width:${pct}%"></i></span>` : ''}
    </div>
    ${epBadgeHTML(it, 'compact-badge')}
    ${it.played ? `<span class="list-played">${icon('check')}已看</span>` : ''}
  </article>`;
}
async function pageLibrary(id, alive) {
  const lib = state.libraries.find((l) => String(l.id) === String(id));
  let viewMode = 'poster';
  try { viewMode = localStorage.getItem('tesea-lib-view') || 'poster'; } catch (e) { /* ignore */ }
  if (!LIB_VIEWS.some(([v]) => v === viewMode)) viewMode = 'poster';
  view.innerHTML = `
    <div class="page-head"><h1>${esc(lib ? lib.name : '媒体库')}</h1>
      <span class="sub" id="lib-total"></span>
    </div>
    <div class="toolbar" id="lib-toolbar">
      <div class="seg" role="group" aria-label="视图">
        ${LIB_VIEWS.map(([v, t]) => `<button type="button" class="seg-btn ${v === viewMode ? 'on' : ''}"
          data-lib-view="${v}">${t}</button>`).join('')}
      </div>
      <label class="tool-field">排序
        <select id="lib-sort">${SORTS.map(([v, t]) =>
          `<option value="${v}">${t}</option>`).join('')}</select>
      </label>
      <button type="button" class="filter-more-btn" id="lib-more-btn" aria-expanded="false">更多筛选 <span class="filter-count" id="lib-filter-count" hidden>0</span><span class="chev" aria-hidden="true">⌄</span></button>
      <div class="filter-more-box" id="lib-more-box" hidden>
      <label class="tool-field">地区
        <select id="lib-country">${COUNTRY_OPTS.map(([v, t]) =>
          `<option value="${v}">${t}</option>`).join('')}</select>
      </label>
      <label class="tool-field tool-genre">题材
        <input id="lib-genre" type="text" placeholder="如 剧情" autocomplete="off">
      </label>
      <label class="tool-field tool-year">年份
        <span class="year-range">
          <input id="lib-year-min" type="number" inputmode="numeric" placeholder="起" aria-label="起始年份">
          <i>–</i>
          <input id="lib-year-max" type="number" inputmode="numeric" placeholder="止" aria-label="结束年份">
        </span>
      </label>
      <label class="unplayed-toggle tool-unplayed">
        <input type="checkbox" id="lib-unplayed"><span>只看未看</span></label>
      </div>
    </div>
    <div id="lib-empty"></div>
    <div id="lib-grid" class="grid"></div>
    <div class="sentinel" id="lib-sentinel"></div>
    <div class="load-more" id="lib-more"></div>`;
  const grid = $('#lib-grid'), more = $('#lib-more'), totalEl = $('#lib-total');
  const emptyBox = $('#lib-empty');
  const LIMIT = 60;
  const filters = { sort: 'added_desc', genre: '', year_min: '', year_max: '', country: '', unplayed: false };
  const savedLib = state.returning ? state.libReturn[String(id)] : null;
  if (savedLib && savedLib.filters) Object.assign(filters, savedLib.filters);
  let offset = 0, total = Infinity, loading = false, done = false, cursor = '';
  let items = [];
  /* Sort/filter changes during a load invalidate the in-flight
     response (seq) and queue a fresh reset. */
  let seq = 0, pendingReset = false;
  function itemHTML(it) {
    if (viewMode === 'wide') return cardHTML(it, { wide: true, cls: 'wide-card' });
    if (viewMode === 'list') return listRowHTML(it);
    return cardHTML(it);
  }
  function renderGrid() {
    grid.className = viewMode === 'wide' ? 'grid grid-wide'
      : viewMode === 'list' ? 'list-rows' : 'grid';
    grid.innerHTML = items.map(itemHTML).join('');
  }
  function queryString() {
    const q = new URLSearchParams({
      library_id: String(id), sort: filters.sort, limit: String(LIMIT),
    });
    if (filters.genre) q.set('genre', filters.genre);
    if (filters.year_min) q.set('year_min', filters.year_min);
    if (filters.year_max) q.set('year_max', filters.year_max);
    if (filters.country) q.set('country', filters.country);
    if (filters.unplayed) q.set('unplayed', '1');
    if (cursor) q.set('cursor', cursor);
    return q.toString();
  }
  async function loadPage(reset) {
    if (loading) {
      if (reset) { pendingReset = true; seq++; }
      return;
    }
    if (done && !reset) return;
    loading = true;
    const my = ++seq;
    if (reset) {
      offset = 0; cursor = ''; total = Infinity; done = false; items = [];
      grid.innerHTML = ''; emptyBox.innerHTML = '';
      grid.className = viewMode === 'list' ? 'list-rows' : 'grid';
      grid.innerHTML = '<div class="skeleton-card"></div>'.repeat(6);
    }
    more.textContent = '加载中…';
    try {
      const data = await apiGet(`/api/media/items?${queryString()}`);
      if (!alive() || my !== seq) return;
      const batch = remember((data && data.items) || []);
      total = data && data.total != null ? data.total : batch.length;
      totalEl.textContent = `共 ${total} 项`;
      if (!batch.length && offset === 0) {
        grid.innerHTML = '';
        const filtered = filters.genre || filters.year_min || filters.year_max ||
          filters.country || filters.unplayed;
        emptyBox.innerHTML = filtered
          ? emptyHTML('没有符合筛选的内容', '换个题材、年份或地区试试。')
          : emptyHTML('这个媒体库还是空的',
            isAdmin() ? '去媒体库管理添加内容后，会出现在这里。' : '管理员添加内容后，内容会出现在这里。');
        more.textContent = ''; done = true; return;
      }
      items = items.concat(batch);
      renderGrid();
      offset += batch.length;
      state.libReturn[String(id)] = { filters: { ...filters }, loaded: offset };
      cursor = (data && data.next_cursor) || '';
      done = offset >= total || batch.length === 0 || !cursor;
      more.textContent = done ? (total > LIMIT ? `已显示全部 ${total} 项` : '') : '';
    } catch (ex) {
      if (alive() && my === seq) {
        if (offset === 0) grid.innerHTML = '';
        more.innerHTML = '';
        const note = document.createElement('span');
        note.textContent = `加载失败：${ex.message} `;
        const retry = document.createElement('button');
        retry.className = 'btn btn-sm'; retry.type = 'button'; retry.textContent = '重试';
        retry.addEventListener('click', () => loadPage(offset === 0));
        more.append(note, retry);
        toast(`加载失败：${ex.message}`, true);
      }
    } finally {
      loading = false;
      if (pendingReset && alive()) {
        pendingReset = false;
        loadPage(true);
      }
    }
  }
  $$('[data-lib-view]', view).forEach((btn) => btn.addEventListener('click', () => {
    viewMode = btn.dataset.libView;
    try { localStorage.setItem('tesea-lib-view', viewMode); } catch (e) { /* ignore */ }
    $$('[data-lib-view]', view).forEach((b) => b.classList.toggle('on', b === btn));
    renderGrid();
  }));
  const saveLibReturn = () => {
    state.libReturn[String(id)] = { filters: { ...filters }, loaded: offset };
  };
  const moreBtn = $('#lib-more-btn'), moreBox = $('#lib-more-box');
  const paintFilterCount = () => {
    const n = (filters.country ? 1 : 0) + (filters.genre ? 1 : 0) +
      (filters.year_min || filters.year_max ? 1 : 0) + (filters.unplayed ? 1 : 0);
    const badge = $('#lib-filter-count');
    if (badge) { badge.textContent = n; badge.hidden = !n; }
  };
  if (moreBtn && moreBox) moreBtn.addEventListener('click', () => {
    moreBox.hidden = !moreBox.hidden;
    moreBtn.setAttribute('aria-expanded', moreBox.hidden ? 'false' : 'true');
  });
  $('#lib-sort').addEventListener('change', (e) => { filters.sort = e.target.value; saveLibReturn(); loadPage(true); });
  $('#lib-country').addEventListener('change', (e) => { filters.country = e.target.value; paintFilterCount(); saveLibReturn(); loadPage(true); });
  $('#lib-unplayed').addEventListener('change', (e) => { filters.unplayed = e.target.checked; paintFilterCount(); saveLibReturn(); loadPage(true); });
  let filterTimer = null;
  const debounced = () => {
    saveLibReturn();
    clearTimeout(filterTimer);
    filterTimer = setTimeout(() => loadPage(true), 450);
  };
  $('#lib-genre').addEventListener('input', (e) => { filters.genre = e.target.value.trim(); paintFilterCount(); debounced(); });
  $('#lib-year-min').addEventListener('input', (e) => { filters.year_min = e.target.value.trim(); paintFilterCount(); debounced(); });
  $('#lib-year-max').addEventListener('input', (e) => { filters.year_max = e.target.value.trim(); paintFilterCount(); debounced(); });
  if (savedLib) {
    $('#lib-sort').value = filters.sort;
    $('#lib-country').value = filters.country;
    $('#lib-genre').value = filters.genre;
    $('#lib-year-min').value = filters.year_min;
    $('#lib-year-max').value = filters.year_max;
    $('#lib-unplayed').checked = !!filters.unplayed;
    paintFilterCount();
    if (filters.country || filters.genre || filters.year_min ||
        filters.year_max || filters.unplayed) {
      const box = $('#lib-more-box');
      if (box) box.hidden = false;
    }
  }
  await loadPage(true);
  if (!alive()) return;
  // C1: reload the pages the user had already scrolled
  // through so the restored scroll position has content.
  if (savedLib && savedLib.loaded > offset) {
    while (alive() && offset < savedLib.loaded && !done) {
      const before = offset;
      await loadPage(false);
      if (offset === before) break;
    }
    if (!alive()) return;
  }
  const sentinel = $('#lib-sentinel');
  if (sentinel && 'IntersectionObserver' in window) {
    state.observer = new IntersectionObserver((entries) => {
      if (entries.some((en) => en.isIntersecting)) loadPage(false);
    }, { rootMargin: '600px 0px' });
    state.observer.observe(sentinel);
  }
}

/* ---------------- detail ---------------- */
async function fetchChildren(id) {
  /* Page through all children (sort=episode): a single
     limit=500 silently truncated long seasons. */
  const out = [];
  for (let off = 0; ; off += 500) {
    const data = await apiGet(`/api/media/items?parent_id=${encodeURIComponent(id)}&sort=episode&limit=500&offset=${off}`);
    const items = (data && data.items) || [];
    out.push(...items);
    const total = data && data.total != null ? data.total : out.length;
    if (!items.length || items.length < 500 || out.length >= total) break;
  }
  return remember(out);
}
function fmtSize(bytes) {
  const n = Number(bytes) || 0;
  if (!n) return '';
  if (n >= 1024 ** 3) return `${(n / 1024 ** 3).toFixed(1)} GB`;
  if (n >= 1024 ** 2) return `${Math.round(n / 1024 ** 2)} MB`;
  return `${Math.max(1, Math.round(n / 1024))} KB`;
}
function versionLabel(v, i) {
  const parts = [`版本 ${i + 1}`,
    (Array.isArray(v.quality_badges) ? v.quality_badges.filter(Boolean).join(' ') : ''),
    fmtSize(v.file_size), runtimeText(v.runtime_ticks)].filter(Boolean);
  return parts.join(' · ');
}
async function pageDetail(id, alive) {
  view.innerHTML = loadingHTML();
  const it = await apiGet(`/api/media/items/${encodeURIComponent(id)}`);
  if (!alive()) return;
  remember([it]);
  document.title = `${it.name} · Tesea`;
  const meta = [
    ratingHTML(it) ? `<span class="chip">${ratingHTML(it)}</span>` : '',
    it.year ? `<span class="chip">${esc(it.year)}</span>` : '',
    isAudioLeaf(it) && clockText(it.runtime_ticks) ? `<span class="chip">${esc(clockText(it.runtime_ticks))}</span>`
      : runtimeText(it.runtime_ticks) ? `<span class="chip">${esc(runtimeText(it.runtime_ticks))}</span>` : '',
    isAudioParent(it) && it.child_count ? `<span class="chip">${esc(it.child_count)} ${audioUnit(it)}</span>` : '',
    epLabel(it) ? `<span class="chip">${esc(epLabel(it))}</span>` : '',
    (Array.isArray(it.quality_badges) ? it.quality_badges.filter(Boolean).slice(0, 3) : [])
      .map((b) => `<span class="chip chip-quality">${esc(b)}</span>`).join(''),
    (it.genres || []).map((g) => `<span class="chip">${esc(g)}</span>`).join(''),
    (Array.isArray(it.countries) ? it.countries : [])
      .map((c) => `<span class="chip">${esc(typeof c === 'object' ? (c.name || c.code || '') : c)}</span>`).join(''),
  ].filter(Boolean).join('');
  const peopleNames = (list) => (Array.isArray(list) ? list : [])
    .map((p) => (typeof p === 'object' && p !== null
      ? (p.id != null
        ? `<a class="fact-link" href="#/person/${esc(p.id)}">${esc(p.name || '')}</a>`
        : esc(p.name || ''))
      : esc(p)))
    .filter(Boolean).join('、');
  const vi = (it.version_info && typeof it.version_info === 'object') ? it.version_info : null;
  const versionText = vi ? [vi.resolution, vi.codec, vi.audio,
    vi.size_bytes ? fmtSize(vi.size_bytes) : '', vi.container].filter(Boolean).join(' · ') : '';
  const facts = [
    peopleNames(it.directors) ? `<div class="detail-fact"><span>导演</span>${peopleNames(it.directors)}</div>` : '',
    peopleNames(it.writers) ? `<div class="detail-fact"><span>编剧</span>${peopleNames(it.writers)}</div>` : '',
    versionText ? `<div class="detail-fact"><span>版本</span>${esc(versionText)}</div>` : '',
  ].filter(Boolean).join('');
  const guest = isGuest();
  const playedLabel = () => it.played
    ? (isAudioType(it.type) ? '标记未听' : '标记未看')
    : (isAudioType(it.type) ? '标记已听' : '标记已看');
  view.innerHTML = `
    ${backLinkHTML('#/')}
    <div class="detail-hero">
      ${thumbHTML(it.backdrop_url || it.poster_url, it.name, 'backdrop', it.type)}
      <div class="detail-shade"></div>
      <div class="detail-main">
        <div class="detail-poster-wrap">${thumbHTML(it.poster_url || it.backdrop_url, it.name, 'detail-poster', it.type)}${epBadgeHTML(it)}</div>
        <div class="detail-info">
          <div class="hero-kicker">${esc(typeLabel(it.type) || '详情')}${it.year ? ` · ${esc(it.year)}` : ''}</div>
          <h1>${esc(it.series_name && it.type === 'episode' ? it.series_name : it.name)}</h1>
          ${it.series_name && it.type === 'episode' ? `<div class="detail-meta"><span>${esc(it.name)}</span></div>` : ''}
          <div class="detail-meta">${meta}</div>
          ${it.overview ? `<p class="detail-overview">${esc(it.overview)}</p>` : ''}
          ${facts ? `<div class="detail-facts">${facts}</div>` : ''}
          <div class="detail-actions">
            ${(it.type === 'series' && !it.episode_count) || (it.type === 'season' && !it.child_count) ||
                (isAudioParent(it) && !it.child_count)
              ? '<button class="btn btn-ghost" disabled>待入库</button>'
              : `<button class="btn btn-primary" id="detail-play">${icon('play')}${isAudioParent(it) ? '播放全部' : it.position_ticks ? '继续播放' : '立即播放'}</button>`}
            ${isPlayable(it) ? `<label class="version-wrap" id="version-wrap" hidden><span>版本</span>
              <select id="detail-version" aria-label="选择版本"></select></label>` : ''}
            ${guest ? '' : `<button class="btn btn-ghost btn-fav ${it.favorite ? 'on' : ''}" id="detail-fav" aria-label="${it.favorite ? '取消收藏' : '收藏'}" title="${it.favorite ? '已收藏' : '收藏'}">
              ${icon('heart')}<span>${it.favorite ? '已收藏' : '收藏'}</span></button>
            <button class="btn btn-ghost ${it.played ? 'on' : ''}" id="detail-played" aria-pressed="${it.played ? 'true' : 'false'}" aria-label="${playedLabel()}" title="${playedLabel()}">
              ${icon('check')}<span>${playedLabel()}</span></button>`}
          </div>
        </div>
      </div>
    </div>
    <div class="detail-body">
      <div id="detail-children"></div>
      <div id="detail-people"></div>
      <div id="detail-similar"></div>
    </div>`;
  let playTarget = it;
  const playBtn = $('#detail-play');
  if (playBtn) playBtn.addEventListener('click', () => playItem(playTarget));
  const favBtn = $('#detail-fav');
  if (favBtn) favBtn.addEventListener('click', (e) => toggleFavorite(it, e.currentTarget));
  const playedBtn = $('#detail-played');
  if (playedBtn) playedBtn.addEventListener('click', async () => {
    const next = !it.played;
    playedBtn.disabled = true;
    try {
      await apiPost(`/api/media/items/${encodeURIComponent(it.id)}/played`, { played: next });
      it.played = next;
      if (next) it.position_ticks = 0;
      playedBtn.classList.toggle('on', next);
      playedBtn.setAttribute('aria-pressed', next ? 'true' : 'false');
      const label = $('span', playedBtn);
      if (label) label.textContent = playedLabel();
      toast(next ? '已标记为已看' : '已标记为未看');
    } catch (ex) { toast(`操作失败：${ex.message}`, true); }
    finally { playedBtn.disabled = false; }
  });
  /* Multi-version picker: only appears when the versions
     endpoint actually returns more than one version (the
     route is not mounted on :8320 yet, so this stays hidden
     rather than showing a dead control). */
  if (isPlayable(it)) {
    apiGet(`/api/media/items/${encodeURIComponent(it.id)}/versions`)
      .then((versions) => {
        if (!alive() || !Array.isArray(versions) || versions.length < 2) return;
        const wrap = $('#version-wrap'), sel = $('#detail-version');
        if (!wrap || !sel) return;
        remember(versions);
        sel.innerHTML = versions.map((v, i) =>
          `<option value="${esc(v.id)}"${String(v.id) === String(it.id) ? ' selected' : ''}>${esc(versionLabel(v, i))}</option>`).join('');
        wrap.hidden = false;
        sel.addEventListener('change', () => {
          playTarget = versions.find((v) => String(v.id) === sel.value) || it;
        });
      }).catch(() => { /* no versions route: single version */ });
  }
  renderPeople(it);
  renderSimilar(it, alive);
  if (it.type === 'series' || it.type === 'season') {
    await renderChildren(it, alive);
  } else if (isAudioParent(it)) {
    await renderAudioChildren(it, alive);
  } else if (isAudioLeaf(it) && it.parent_id) {
    /* Leaf opened directly (search / resume): list its siblings
       so playback can still auto-advance within the parent. */
    await renderAudioChildren({ id: it.parent_id, type: 'album', name: it.series_name || '' }, alive, it);
  }
}
const KIND_LABEL = {
  actor: '演员', actress: '演员', director: '导演', writer: '编剧',
  producer: '制片人', guest: '客串', composer: '配乐', editor: '剪辑',
};
const kindLabel = (k) => KIND_LABEL[String(k || '').toLowerCase()] || '';
function personSub(p) {
  const kind = kindLabel(p && p.kind);
  const role = p && p.role ? String(p.role).trim() : '';
  if (role && (!kind || kind === '演员' || kind === '客串')) return `饰 ${role}`;
  return [kind, role].filter(Boolean).join(' · ');
}
function renderPeople(it) {
  const box = $('#detail-people');
  const people = (it && Array.isArray(it.people) ? it.people : [])
    .filter((p) => p && p.id != null && p.name);
  if (!box || !people.length) return;
  box.innerHTML = sectionHTML('演员表', `<div class="people-row">${people.map((p) => `
    <a class="person-card" href="#/person/${esc(p.id)}" aria-label="${esc(p.name)}">
      ${thumbHTML(p.poster_url, p.name, 'person-thumb')}
      <div class="person-name">${esc(p.name)}</div>
      ${personSub(p) ? `<div class="person-role">${esc(personSub(p))}</div>` : ''}
    </a>`).join('')}</div>`);
}
async function renderSimilar(it, alive) {
  const box = $('#detail-similar');
  if (!box) return;
  let items = [];
  try {
    const data = await apiGet(`/api/media/items/${encodeURIComponent(it.id)}/similar`);
    items = remember((data && data.items) || [])
      .filter((x) => x && String(x.id) !== String(it.id));
  } catch (e) { return; /* similar is best-effort */ }
  if (!alive() || !items.length || !document.body.contains(box)) return;
  box.innerHTML = sectionHTML('相似推荐',
    `<div class="row-scroll">${items.map((x) => cardHTML(x)).join('')}</div>`);
}

/* ---------------- person ---------------- */
async function pagePerson(id, alive) {
  view.innerHTML = loadingHTML();
  const data = await apiGet(`/api/people/${encodeURIComponent(id)}`);
  if (!alive()) return;
  const person = (data && data.person) || {};
  const items = remember((data && data.items) || [])
    .slice().sort((a, b) => (Number(b.year) || 0) - (Number(a.year) || 0));
  document.title = `${person.name || '人物'} · Tesea`;
  view.innerHTML = `
    ${backLinkHTML('#/')}
    <div class="person-hero">
      ${thumbHTML(person.poster_url, person.name, 'person-poster')}
      <div class="person-info">
        <h1>${esc(person.name || '人物')}</h1>
        ${items.length ? `<div class="detail-meta"><span>参演作品 ${data.total != null ? data.total : items.length} 部</span></div>` : ''}
        ${person.overview ? `<p class="detail-overview">${esc(person.overview)}</p>` : ''}
      </div>
    </div>` +
    (items.length
      ? sectionHTML('参演作品', `<div class="grid">${items.map((x) => cardHTML(x, {
          sub: [personSub(x), x.year || '', typeLabel(x.type)].filter(Boolean).join(' · '),
        })).join('')}</div>`)
      : emptyHTML('暂无参演作品', '该人物关联的影片会显示在这里。'));
}
async function renderChildren(it, alive) {
  const box = $('#detail-children');
  if (!box) return;
  box.innerHTML = loadingHTML();
  let children;
  try { children = await fetchChildren(it.id); }
  catch (ex) { if (alive()) box.innerHTML = errorHTML(ex.message); return; }
  if (!alive()) return;
  if (!children.length) { box.innerHTML = emptyHTML('暂无剧集', '剧集入库后，季与集会出现在这里。'); return; }
  /* Season 0 （特别篇） goes last and is never the default tab:
     it used to sort first, so a series opened on specials. */
  const seasonOrder = (a, b) => {
    const sa = a.season_no || 0, sb = b.season_no || 0;
    return (sa === 0) - (sb === 0) || sa - sb;
  };
  const seasons = children.filter((c) => c.type === 'season').sort(seasonOrder);
  const episodes = children.filter((c) => c.type !== 'season')
    .sort((a, b) => (a.episode_no || 0) - (b.episode_no || 0));
  /* 只看未看：前端按 played 字段过滤，跨季切换保持。 */
  let onlyUnplayed = false;
  const unplayedToggleHTML = `<label class="unplayed-toggle">
      <input type="checkbox" id="only-unplayed"><span>只看未看</span></label>`;
  const visibleEps = (eps) => onlyUnplayed ? eps.filter((ep) => !ep.played) : eps;
  /* 长季分页（C3）：288 集国漫一季全量渲染 DOM 卡顿，
     首屏 60 集 + 加载更多逐批追加；换季/筛选重置。 */
  const EP_PAGE = 60;
  let epShown = EP_PAGE;
  const epsHTML = (eps, emptyTitle) => {
    const list = visibleEps(eps);
    if (list.length) {
      const page = list.slice(0, epShown);
      const more = list.length > epShown
        ? `<button class="btn btn-ghost ep-more" type="button" data-ep-more>加载更多剧集（已显示 ${page.length} / ${list.length}）</button>`
        : '';
      return episodeListHTML(page) + more;
    }
    return onlyUnplayed && eps.length
      ? emptyHTML('已全部看完', '关闭「只看未看」可查看全部剧集。')
      : emptyHTML(emptyTitle, '剧集入库后，季与集会出现在这里。');
  };
  const bindEps = (root, rerender) => {
    bindEpisodes(root);
    const more = $('[data-ep-more]', root);
    if (more) more.addEventListener('click', () => {
      epShown += EP_PAGE;
      rerender();
    });
  };
  if (!seasons.length) {
    const renderFlat = () => {
      $('#season-episodes', box).innerHTML = epsHTML(episodes, '暂无剧集');
      bindEps(box, renderFlat);
    };
    box.innerHTML = `
      <div class="section-head"><h2>剧集</h2><span class="section-line"></span>${unplayedToggleHTML}</div>
      <div id="season-episodes">${epsHTML(episodes, '暂无剧集')}</div>`;
    bindEps(box, renderFlat);
    $('#only-unplayed', box).addEventListener('change', (e) => {
      onlyUnplayed = e.target.checked;
      epShown = EP_PAGE;
      renderFlat();
    });
    return;
  }
  const defaultSeason = seasons.find((x) => (x.season_no || 0) > 0) || seasons[0];
  const cache = new Map();
  let currentSeasonId = String(defaultSeason.id);
  box.innerHTML = `
    <div class="section-head"><h2>剧集</h2><span class="section-line"></span>${unplayedToggleHTML}</div>
    <div class="season-tabs">${seasons.map((s) => `
      <button class="season-tab season-card ${s.id === defaultSeason.id ? 'on' : ''}" data-season="${esc(s.id)}">
        ${thumbHTML(s.poster_url || s.backdrop_url, s.name, 'season-thumb', s.type)}
        <span class="season-label">${esc(s.season_no != null && s.season_no !== 0 ? `第 ${s.season_no} 季` : (s.name || '特别篇'))}${s.child_count ? ` · ${esc(s.child_count)}集` : ''}</span>
      </button>`).join('')}</div>
    <div id="season-episodes">${loadingHTML()}</div>`;
  $('#only-unplayed', box).addEventListener('change', (e) => {
    onlyUnplayed = e.target.checked;
    epShown = EP_PAGE;
    if (cache.has(currentSeasonId)) renderSeasonEps();
  });
  const epBox = $('#season-episodes');
  function renderSeasonEps() {
    epBox.innerHTML = epsHTML(cache.get(currentSeasonId), '本季暂无剧集');
    bindEps(epBox, renderSeasonEps);
  }
  /* Rapid tab switches: a slow earlier season must not
     overwrite the tab the user actually picked. */
  let seasonSeq = 0;
  async function showSeason(seasonId) {
    const my = ++seasonSeq;
    if (!cache.has(seasonId)) {
      epBox.innerHTML = loadingHTML();
      let eps = [];
      try {
        eps = (await fetchChildren(seasonId))
          .sort((a, b) => (a.episode_no || 0) - (b.episode_no || 0));
      } catch (ex) {
        if (alive() && my === seasonSeq) epBox.innerHTML = errorHTML(ex.message);
        return;
      }
      cache.set(seasonId, eps);
    }
    if (!alive() || my !== seasonSeq) return;
    currentSeasonId = String(seasonId);
    epShown = EP_PAGE;
    renderSeasonEps();
  }
  $$('.season-tab', box).forEach((tab) => tab.addEventListener('click', () => {
    $$('.season-tab', box).forEach((t) => t.classList.toggle('on', t === tab));
    showSeason(tab.dataset.season);
  }));
  await showSeason(String(defaultSeason.id));
}
function episodeListHTML(eps) {
  return `<div class="ep-list">${eps.map((ep) => {
    const pct = progressPct(ep);
    return `<article class="ep-row" data-ep="${esc(ep.id)}" tabindex="0" role="button"
        aria-label="播放 ${esc(ep.name)}">
      <div class="thumb ep-thumb${ep.backdrop_url || ep.poster_url ? ' is-loading' : ''}"><span class="ph">${esc((String(ep.name || 'T').trim()[0] || 'T'))}</span>
        ${ep.backdrop_url || ep.poster_url ? posterImg(ep.backdrop_url || ep.poster_url) : ''}
        <span class="ep-no">${ep.episode_no ? `EP ${esc(ep.episode_no)}` : 'EP'}</span>
        <span class="ep-play">${icon('play')}</span>
        ${pct ? `<span class="progress"><i style="width:${pct}%"></i></span>` : ''}
      </div>
      <div class="ep-main">
        <div class="ep-name">${esc(ep.name)}</div>
        <div class="ep-meta">${ratingHTML(ep)}
          ${runtimeText(ep.runtime_ticks) ? `<span>${esc(runtimeText(ep.runtime_ticks))}</span>` : ''}
          ${ep.played ? `<span class="ep-done">${icon('check')}已看完</span>`
            : pct ? `<span>已看 ${Math.round(pct)}%</span>` : ''}
        </div>
        ${ep.overview ? `<div class="ep-overview">${esc(ep.overview)}</div>` : ''}
      </div>
    </article>`;
  }).join('')}</div>`;
}
function bindEpisodes(box) {
  $$('[data-ep]', box).forEach((row) => {
    const go = () => {
      const ep = state.items.get(String(row.dataset.ep));
      if (ep) playItem(ep);
    };
    row.addEventListener('click', go);
    row.addEventListener('keydown', (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); go(); } });
  });
}
/* ---------------- audio children (tracks / chapters) ---------------- */
async function renderAudioChildren(parent, alive, leaf) {
  const box = $('#detail-children');
  if (!box) return;
  box.innerHTML = loadingHTML();
  let tracks;
  try {
    if (leaf) { /* resolve the real parent type/name for labels */
      const p = await apiGet(`/api/media/items/${encodeURIComponent(parent.id)}`).catch(() => null);
      if (p && isAudioParent(p)) parent = p;
    }
    tracks = sortAudio(await fetchChildren(parent.id));
  } catch (ex) { if (alive()) box.innerHTML = errorHTML(ex.message); return; }
  if (!alive()) return;
  if (!tracks.length) {
    box.innerHTML = emptyHTML(`暂无${audioListLabel(parent)}`,
      '内容入库后会出现在这里。');
    return;
  }
  box.innerHTML = `
    <div class="section-head"><h2>${audioListLabel(parent)}</h2><span class="section-line"></span>
      <span class="audio-count">共 ${tracks.length} ${audioUnit(parent)}</span></div>
    <div class="audio-list">${tracks.map((t, i) => audioRowHTML(t, i, parent)).join('')}</div>`;
  $$('[data-audio-row]', box).forEach((row) => {
    const go = () => playAudioQueue(tracks, Number(row.dataset.audioIdx), parent);
    row.addEventListener('click', go);
    row.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); go(); }
    });
  });
  markAudioRows();
}
function audioRowHTML(t, i, parent) {
  const pct = progressPct(t);
  const no = t.episode_no || (i + 1);
  return `<article class="audio-row" data-audio-row="${esc(t.id)}" data-audio-idx="${i}"
      tabindex="0" role="button" aria-label="播放 ${esc(t.name)}">
    <span class="audio-no">${esc(no)}</span>
    <span class="audio-row-icon" aria-hidden="true">${icon(parent && parent.type === 'audiobook' ? 'headphones' : 'music')}</span>
    <span class="audio-main">
      <span class="audio-name">${esc(t.name)}</span>
      <span class="audio-meta">${[clockText(t.runtime_ticks),
        t.played ? '已听完' : pct ? `已听 ${Math.round(pct)}%` : ''].filter(Boolean)
        .map((x) => `<span>${esc(x)}</span>`).join('')}</span>
      ${pct && !t.played ? `<span class="audio-progress"><i style="width:${pct}%"></i></span>` : ''}
    </span>
    <span class="audio-state" aria-hidden="true">${icon('play')}</span>
  </article>`;
}
async function toggleFavorite(it, btn) {
  if (isGuest()) return;
  const next = !it.favorite;
  btn.disabled = true;
  try {
    await apiPost(`/api/media/items/${encodeURIComponent(it.id)}/favorite`, { favorite: next });
    it.favorite = next;
    btn.classList.toggle('on', next);
    const label = $('span', btn);
    if (label) label.textContent = next ? '已收藏' : '收藏';
    toast(next ? '已加入收藏' : '已取消收藏');
  } catch (ex) { toast(`操作失败：${ex.message}`, true); }
  finally { btn.disabled = false; }
}

/* ---------------- favorites / collections / search ---------------- */
async function pageFavorites(alive) {
  view.innerHTML = `<div class="page-head"><h1>我的收藏</h1></div>${loadingHTML()}`;
  const pageSize = 60;
  let offset = 0, total = 0, loading = false, cursor = '', loadError = '';
  let onlyUnplayed = !!(state.returning && state.favReturn && state.favReturn.onlyUnplayed);
  const items = [];
  const seen = new Set();
  async function loadMore() {
    if (loading || (total && offset >= total)) return;
    loading = true;
    loadError = '';
    try {
      const data = await apiGet(`/api/favorites?limit=${pageSize}` + (cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''));
      if (!alive()) return;
      total = (data && data.total) || 0;
      const batch = remember((data && data.items) || []);
      let added = 0;
      batch.forEach((it) => {
        if (!seen.has(String(it.id))) { seen.add(String(it.id)); items.push(it); added++; }
      });
      offset += batch.length; cursor = (data && data.next_cursor) || '';
      state.favReturn = { onlyUnplayed, loaded: offset };
      /* No progress (empty page / all duplicates / no cursor)
         means the tail is unreachable: stop offering more. */
      if (!added || !cursor) total = Math.min(total || offset, offset);
      render();
    } catch (ex) {
      if (!alive()) return;
      /* A failed later page must not throw away the list the
         user is looking at; only a failed first page is a
         full-page error. */
      if (items.length) { loadError = ex.message; render(); }
      else view.innerHTML = errorHTML(ex.message);
    } finally { loading = false; }
  }
  function render() {
    const shown = onlyUnplayed ? items.filter((it) => !it.played) : items;
    view.innerHTML = `<div class="page-head"><h1>我的收藏</h1>
        <span class="sub">${total ? `共 ${total} 项` : ''}</span><span class="spacer"></span>
        <label class="unplayed-toggle"><input type="checkbox" id="fav-unplayed"
          ${onlyUnplayed ? 'checked' : ''}><span>只看未看</span></label></div>` +
      (items.length
        ? (shown.length
          ? `<div class="grid">${shown.map((it) => cardHTML(it)).join('')}</div>`
          : emptyHTML('收藏都看完了', '关闭「只看未看」可查看全部收藏。')) +
          (loadError
            ? `<div style="text-align:center;margin:18px 0"><p class="set-note err">加载失败：${esc(loadError)}</p>
               <button class="btn" id="fav-retry">重试</button></div>`
            : offset < total
              ? `<div style="text-align:center;margin:18px 0"><button class="btn" id="fav-more">加载更多（${offset}/${total}）</button></div>`
              : '')
        : emptyHTML('还没有收藏', '在影片详情页点「收藏」，就会出现在这里。'));
    const unplayedBox = $('#fav-unplayed', view);
    if (unplayedBox) unplayedBox.addEventListener('change', (e) => {
      onlyUnplayed = e.target.checked;
      state.favReturn = { onlyUnplayed, loaded: offset };
      render();
    });
    const btn = $('#fav-more', view);
    if (btn) btn.addEventListener('click', () => { btn.disabled = true; loadMore(); });
    const retry = $('#fav-retry', view);
    if (retry) retry.addEventListener('click', () => { retry.disabled = true; loadMore(); });
  }
  const savedFavLoaded = state.returning && state.favReturn
    ? state.favReturn.loaded : 0;
  await loadMore();
  // C1: reload already-scrolled pages on return from detail.
  if (savedFavLoaded > offset) {
    while (alive() && offset < savedFavLoaded && offset < total) {
      const before = offset;
      await loadMore();
      if (offset === before) break;
    }
  }
}
/* Backend collection.source is 'tmdb' (auto) or 'manual'. */
function collectionSource(c) {
  if (!c) return '';
  if (c.source === 'tmdb') return '自动生成';
  if (c.source === 'manual') return '手动创建';
  return '';
}
function collectionCardHTML(c) {
  return `<article class="card col-card" data-col="${esc(c.id)}" tabindex="0" role="link" aria-label="${esc(c.name)}">
    <div class="thumb${c.cover_url ? ' is-loading' : ''}"><span class="ph">${esc((String(c.name || 'T').trim()[0] || 'T'))}</span>
      ${c.cover_url ? posterImg(c.cover_url) : ''}
      ${collectionSource(c) ? `<span class="badge badge-tl">${esc(collectionSource(c))}</span>` : ''}
      <span class="badge badge-tr">${esc(c.item_count != null ? c.item_count : 0)} 部</span>
      <div class="card-overlay">
        <div class="card-name">${esc(c.name)}</div>
      </div>
    </div>
  </article>`;
}
function bindCollectionCards(root) {
  $$('[data-col]', root).forEach((el) => {
    if (el.dataset.bound) return;
    el.dataset.bound = '1';
    const go = () => { location.hash = `#/collection/${el.dataset.col}`; };
    el.addEventListener('click', go);
    el.addEventListener('keydown', (e) => { if (e.key === 'Enter') go(); });
  });
}
/* Paged like the library grid (60/page + sentinel): rendering
   every auto-generated collection at once (509 poster cards)
   could keep the phone webview from opening this page at all. */
async function pageCollections(alive) {
  view.innerHTML = `
    <div class="page-head"><h1>系列合集</h1>
      <span class="sub" id="col-total"></span></div>
    <div id="col-empty"></div>
    <div id="col-grid" class="grid"></div>
    <div class="sentinel" id="col-sentinel"></div>
    <div class="load-more" id="col-more"></div>`;
  const grid = $('#col-grid'), more = $('#col-more'), totalEl = $('#col-total');
  const emptyBox = $('#col-empty');
  const LIMIT = 60;
  let offset = 0, total = Infinity, loading = false, done = false;
  async function loadPage() {
    if (loading || done) return;
    loading = true;
    more.textContent = '加载中…';
    try {
      const data = await apiGet(`/api/collections?limit=${LIMIT}&offset=${offset}`);
      if (!alive()) return;
      /* Tolerate the pre-pagination plain-array shape too, so a
         rollback or a stale backend never reads as 「暂无合集」. */
      const cols = Array.isArray(data) ? data
        : (data && Array.isArray(data.items)) ? data.items : [];
      total = data && !Array.isArray(data) && data.total != null ? data.total : cols.length;
      totalEl.textContent = total ? `共 ${total} 个合集` : '';
      if (!cols.length && offset === 0) {
        emptyBox.innerHTML = emptyHTML('暂无合集', '系列合集创建后会出现在这里。');
        more.textContent = ''; done = true; return;
      }
      grid.insertAdjacentHTML('beforeend', cols.map((c) => collectionCardHTML(c)).join(''));
      bindCollectionCards(grid);
      offset += cols.length;
      done = offset >= total || cols.length === 0;
      more.textContent = done ? (total > LIMIT ? `已显示全部 ${total} 个合集` : '') : '';
    } catch (ex) {
      if (alive()) {
        /* Keep whatever already loaded; retry at the bottom. */
        more.innerHTML = '';
        const note = document.createElement('span');
        note.textContent = `加载失败：${ex.message} `;
        const retry = document.createElement('button');
        retry.className = 'btn btn-sm'; retry.type = 'button'; retry.textContent = '重试';
        retry.addEventListener('click', () => loadPage());
        more.append(note, retry);
      }
    } finally {
      loading = false;
    }
  }
  await loadPage();
  if (!alive()) return;
  const sentinel = $('#col-sentinel');
  if (sentinel && 'IntersectionObserver' in window) {
    state.observer = new IntersectionObserver((entries) => {
      if (entries.some((en) => en.isIntersecting)) loadPage();
    }, { rootMargin: '600px 0px' });
    state.observer.observe(sentinel);
  }
}
async function pageCollection(id, alive) {
  view.innerHTML = loadingHTML();
  const data = await apiGet(`/api/collections/${encodeURIComponent(id)}`);
  if (!alive()) return;
  const items = remember((data && data.items) || []);
  document.title = `${data.name || '合集'} · Tesea`;
  const covers = (data.cover_url ? [data.cover_url] : [])
    .concat(items.map((x) => x.backdrop_url || x.poster_url).filter(Boolean)).slice(0, 4);
  const coverCls = covers.length <= 1 ? 'single' : covers.length === 2 ? 'pair' : '';
  view.innerHTML = `
    ${backLinkHTML('#/collections')}
    <div class="col-hero">
      <div class="col-hero-covers ${coverCls}">${covers.length
        ? covers.map((u) => thumbHTML(u, data.name)).join('')
        : thumbHTML('', data.name)}</div>
      <div class="col-hero-shade"></div>
      <div class="col-hero-body">
        <div class="hero-kicker">系列合集${collectionSource(data) ? ` · ${esc(collectionSource(data))}` : ''}</div>
        <h1>${esc(data.name || '合集')}</h1>
        <div class="detail-meta"><span>共 ${esc(data.item_count != null ? data.item_count : items.length)} 部</span></div>
        ${data.overview ? `<p class="detail-overview">${esc(data.overview)}</p>` : ''}
      </div>
    </div>` +
    (items.length
      ? `<div class="grid">${items.map((it) => cardHTML(it)).join('')}</div>`
      : emptyHTML('合集是空的', '系列影片入库并归入合集后会出现在这里。'));
}
function searchChipsHTML(title, words) {
  const list = (words || []).map((w) => String(w && w.term != null ? w.term : w)).filter(Boolean);
  if (!list.length) return '';
  return `<section class="section"><div class="section-head"><h2>${esc(title)}</h2>
    <span class="section-line"></span></div>
    <div class="chip-row">${list.map((w) =>
      `<button type="button" class="word-chip" data-search-word="${esc(w)}">${esc(w)}</button>`).join('')}
    </div></section>`;
}
function bindSearchChips(root) {
  $$('[data-search-word]', root).forEach((btn) => btn.addEventListener('click', () => {
    location.hash = `#/search?q=${encodeURIComponent(btn.dataset.searchWord)}`;
  }));
}
async function pageSearch(q, alive) {
  if (!q) {
    view.innerHTML = `<div class="page-head"><h1>搜索</h1></div>${loadingHTML()}`;
    const hot = await apiGet('/api/search/hot').catch(() => null);
    if (!alive()) return;
    const recent = (hot && Array.isArray(hot.recent) && hot.recent.length)
      ? hot.recent : prefs().recent_searches;
    const chips = searchChipsHTML('最近搜索', recent) +
      searchChipsHTML('热门搜索', hot && hot.hot);
    view.innerHTML = `<div class="page-head"><h1>搜索</h1>${infoNote('在顶部输入影片、剧集、专辑、有声书、拼音首字母或演员名。')}</div>` +
      (chips || emptyHTML('暂无搜索记录', '搜过的内容与热门词会出现在这里。'));
    bindSearchChips(view);
    return;
  }
  recordRecentSearch(q);
  view.innerHTML = `<div class="page-head"><h1>「${esc(q)}」</h1></div>${loadingHTML()}`;
  const pageSize = 60;
  let total = 0, loading = false, loadError = '', started = false;
  let people = [];
  const items = [];
  const seen = new Set();
  async function loadMore() {
    if (loading || (started && items.length >= total)) return;
    loading = true;
    loadError = '';
    try {
      const data = await apiGet(`/api/search?q=${encodeURIComponent(q)}` +
        `&limit=${pageSize}&offset=${items.length}`);
      if (!alive()) return;
      started = true;
      total = data && data.total != null ? data.total : items.length;
      if (data && Array.isArray(data.people)) people = data.people;
      const batch = remember((data && data.items) || []);
      let added = 0;
      batch.forEach((it) => {
        if (!seen.has(String(it.id))) { seen.add(String(it.id)); items.push(it); added++; }
      });
      if (!added) total = items.length;
      render();
    } catch (ex) {
      if (!alive()) return;
      if (items.length) { loadError = ex.message; render(); }
      else view.innerHTML = errorHTML(ex.message);
    } finally { loading = false; }
  }
  function render() {
    const groups = [
      ['电影', items.filter((it) => ['movie', 'video'].includes(it.type))],
      ['剧集', items.filter((it) => ['series', 'season', 'episode'].includes(it.type))],
      ['专辑与有声书', items.filter((it) => isAudioType(it.type))],
      ['演员相关', items.filter((it) => it.matched_person || it.person_name)],
    ];
    const grouped = new Set();
    groups.forEach(([, list]) => list.forEach((it) => grouped.add(String(it.id))));
    const rest = items.filter((it) => !grouped.has(String(it.id)));
    if (rest.length) groups.push(['其他', rest]);
    let body = '';
    if (people.length) {
      body += sectionHTML('演员', `<div class="people-row">${people.map((person) => `
        <a class="person-card" href="#/person/${esc(person.id)}" aria-label="${esc(person.name)}">
          ${thumbHTML(person.poster_url, person.name, 'person-thumb')}
          <div class="person-name">${esc(person.name)}</div>
        </a>`).join('')}</div>`, '', `${people.length} 位`);
    }
    groups.forEach(([title, list]) => {
      if (!list.length) return;
      body += sectionHTML(title,
        `<div class="grid">${list.map((it) => cardHTML(it)).join('')}</div>`,
        '', `${list.length} 项`);
    });
    view.innerHTML = `<div class="page-head"><h1>「${esc(q)}」</h1>
        <span class="sub">${items.length ? `共 ${total} 个结果` : ''}</span></div>` +
      (items.length || people.length
        ? body +
          (loadError
            ? `<div style="text-align:center;margin:18px 0"><p class="set-note err">加载失败：${esc(loadError)}</p>
               <button class="btn" id="search-retry">重试</button></div>`
            : items.length < total
              ? `<div style="text-align:center;margin:18px 0"><button class="btn" id="search-more">加载更多（${items.length}/${total}）</button></div>`
              : '')
        : emptyHTML('没有找到结果', `没有与「${q}」匹配的内容，试试拼音首字母。`));
    const btn = $('#search-more', view);
    if (btn) btn.addEventListener('click', () => { btn.disabled = true; loadMore(); });
    const retry = $('#search-retry', view);
    if (retry) retry.addEventListener('click', () => { retry.disabled = true; loadMore(); });
  }
  await loadMore();
}

/* ---------------- account ----------------
   Pure watching surface: system settings / library / user /
   API-key management all live in Tesea 管理 (:8220). This
   page only carries the account itself. Route stays
   #/settings so old links keep working. */
async function pageAccount(alive) {
  document.title = '账号 · Tesea';
  view.innerHTML = `<div class="page-head"><h1>账号</h1></div>${loadingHTML()}`;
  const me = await apiGet('/api/auth/me').catch(() => state.me);
  if (!alive()) return;
  if (me) state.me = me;
  const guest = isGuest();
  const role = guest ? '访客（只读）' : isAdmin() ? '管理员' : '用户';
  view.innerHTML = `
    <div class="page-head"><h1>账号</h1></div>
    <div class="set-grid">
      <section class="set-card">
        <h2>账号信息</h2>
        <dl style="margin:0">
          <div class="kv"><dt>用户名</dt><dd>${esc(state.me ? state.me.username : '')}</dd></div>
          <div class="kv"><dt>角色</dt><dd>${esc(role)}</dd></div>
        </dl>
        ${guest
          ? `<p class="set-note">访客账号为只读，不能修改用户名或密码；如需修改，请联系管理员。</p>
             <div class="set-actions">
               <button class="btn btn-sm" type="button" id="set-logout">退出登录</button>
             </div>`
          : `<form id="acct-form">
               <label class="field set-field"><span>用户名</span>
                 <input class="txt" id="acct-username" type="text" required maxlength="64"
                        autocomplete="username" value="${esc(state.me ? state.me.username : '')}"></label>
               <label class="field set-field"><span>当前密码</span>
                 <input class="txt" id="acct-cur" type="password" required autocomplete="current-password"></label>
               <label class="field set-field"><span>新密码（至少 8 位，留空不改）</span>
                 <input class="txt" id="acct-new" type="password" minlength="8" autocomplete="new-password"></label>
               <label class="field set-field"><span>确认新密码</span>
                 <input class="txt" id="acct-confirm" type="password" minlength="8" autocomplete="new-password"></label>
               <div class="set-actions">
                 <button class="btn btn-primary btn-sm" type="submit" id="acct-save">保存</button>
                 <button class="btn btn-sm" type="button" id="set-logout">退出登录</button>
                 <span class="set-note" id="acct-status" role="status"></span>
               </div>
             </form>`}
      </section>
      <section class="set-card">
        <h2>首页货架${guest ? infoNote('访客的货架与主题设置只保存在本机。') : ''}</h2>
        <div class="seg" role="group" aria-label="货架风格" id="shelf-style">
          <button type="button" class="seg-btn ${prefs().home.style === 'poster' ? 'on' : ''}" data-shelf-style="poster">海报墙</button>
          <button type="button" class="seg-btn ${prefs().home.style === 'compact' ? 'on' : ''}" data-shelf-style="compact">横版小卡</button>
        </div>
        <div id="shelf-list"><p class="set-note">加载货架中…</p></div>
      </section>
      <section class="set-card">
        <h2>外观${infoNote('本地选择优先于管理端主题；选「跟随管理端」恢复 8220 设置跟随。流畅档关闭动画与阴影。')}</h2>
        <div class="theme-group"><span>主题</span>
          <div class="seg" role="group" aria-label="主题" id="theme-mode">
            ${[['', '跟随管理端'], ['light', '浅色'], ['dark', '深色'], ['system', '跟随系统']]
              .map(([v, t]) => `<button type="button" class="seg-btn ${prefs().theme.mode === v ? 'on' : ''}" data-theme-mode="${v}">${t}</button>`).join('')}
          </div>
        </div>
        <div class="theme-group"><span>品牌色</span>
          <div class="seg" role="group" aria-label="品牌色" id="theme-brand">
            ${[['', '跟随管理端'], ['amber', '琥珀'], ['blue', '蓝'], ['vivid', '多彩']]
              .map(([v, t]) => `<button type="button" class="seg-btn ${prefs().theme.brand === v ? 'on' : ''}" data-theme-brand="${v}">${t}</button>`).join('')}
          </div>
        </div>
        <div class="theme-group"><span>性能</span>
          <div class="seg" role="group" aria-label="性能档" id="theme-perf">
            ${[['rich', '精致'], ['smooth', '流畅']]
              .map(([v, t]) => `<button type="button" class="seg-btn ${(prefs().theme.perf || 'rich') === v ? 'on' : ''}" data-theme-perf="${v}">${t}</button>`).join('')}
          </div>
        </div>
      </section>
      ${isAdmin() ? `<section class="set-card">
        <h2>管理${infoNote('订阅、归档、网盘等完整管理仍在 Tesea 管理（8220）。')}</h2>
        <div class="entry-list">
          <a class="entry-row" href="#/admin/libraries"><span>媒体库管理</span><span class="entry-arrow">›</span></a>
          <a class="entry-row" href="#/rules"><span>规则库</span><span class="entry-arrow">›</span></a>
          <a class="entry-row" href="#/missing"><span>缺集巡检</span><span class="entry-arrow">›</span></a>
          <a class="entry-row" href="#/admin/settings"><span>设置中心（管理端 8220）</span><span class="entry-arrow">›</span></a>
          <a class="entry-row" href="#/admin/users"><span>用户与密钥</span><span class="entry-arrow">›</span></a>
        </div>
        <div class="set-actions">
          <button class="btn btn-sm" type="button" data-admin-link>打开 Tesea 管理</button>
        </div>
      </section>` : ''}
    </div>`;
  const out = $('#set-logout');
  if (out) out.addEventListener('click', () => $('#logout-btn').click());
  bindAccountPrefs(alive);
  const form = $('#acct-form');
  if (!form) return;
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const btn = $('#acct-save'), status = $('#acct-status');
    const username = $('#acct-username').value.trim();
    const cur = $('#acct-cur').value;
    const next = $('#acct-new').value, confirm = $('#acct-confirm').value;
    if (!username) { status.textContent = '用户名不能为空'; return; }
    if (next && next.length < 8) { status.textContent = '新密码至少 8 位'; return; }
    if (next !== confirm) { status.textContent = '两次新密码不一致'; return; }
    if (username === (state.me && state.me.username) && !next) {
      status.textContent = '没有需要保存的修改'; return;
    }
    btn.disabled = true; status.textContent = '保存中…';
    try {
      const r = await apiPost('/api/auth/credentials',
        { username, current_password: cur, new_password: next });
      const saved = (r && r.username) || username;
      if (state.me) state.me.username = saved;
      $('#side-username').textContent = saved;
      $('#side-avatar').textContent = (String(saved || 'T').trim()[0] || 'T');
      $('#acct-cur').value = ''; $('#acct-new').value = ''; $('#acct-confirm').value = '';
      status.textContent = '已保存，其他设备需重新登录';
    } catch (ex) {
      status.textContent = `保存失败：${ex.message}`;
    } finally { btn.disabled = false; }
  });
}

/* ---------------- audio player (music / audiobooks) ----------------
   Docked bar with native <audio controls> (pause / seek), the
   current track title, prev/next and auto-advance within the
   parent album/audiobook queue. It survives hash-route changes
   (music keeps playing while browsing) until closed. */
let audioDock = null, audioEl = null;
let audioQueue = [], audioIdx = -1, audioParent = null;
let audioSeekDone = false, audioEnded = false, audioLastReport = 0;
function ensureAudioDock() {
  if (audioDock) return;
  audioDock = document.createElement('div');
  audioDock.id = 'audio-dock';
  audioDock.hidden = true;
  audioDock.innerHTML = `
    <div class="audio-dock-head">
      <span class="audio-dock-icon" aria-hidden="true">${icon('music')}</span>
      <span class="audio-dock-titles">
        <span id="audio-title"></span>
        <span id="audio-sub"></span>
      </span>
      <button class="icon-btn" id="audio-prev" type="button" aria-label="上一首">${icon('prev')}</button>
      <button class="icon-btn" id="audio-next" type="button" aria-label="下一首">${icon('next')}</button>
      <button class="icon-btn" id="audio-close" type="button" aria-label="关闭播放器">${icon('close')}</button>
    </div>
    <audio id="audio-el" controls preload="metadata"></audio>`;
  document.body.appendChild(audioDock);
  audioEl = $('#audio-el', audioDock);
  $('#audio-prev', audioDock).addEventListener('click', () => stepAudio(-1));
  $('#audio-next', audioDock).addEventListener('click', () => stepAudio(1));
  $('#audio-close', audioDock).addEventListener('click', closeAudioDock);
  audioEl.addEventListener('loadedmetadata', () => {
    const it = audioQueue[audioIdx];
    if (audioSeekDone || !it) return;
    audioSeekDone = true;
    const pos = (Number(it.position_ticks) || 0) / TICKS;
    if (pos > 10 && Number.isFinite(audioEl.duration) && pos < audioEl.duration - 30) {
      try { audioEl.currentTime = pos; toast('已从上次位置继续播放'); } catch (e) { /* ignore */ }
    }
  });
  audioEl.addEventListener('timeupdate', () => {
    const now = Date.now();
    if (now - audioLastReport > 10000) { audioLastReport = now; reportAudio('progress'); }
  });
  audioEl.addEventListener('pause', () => { if (!audioEnded) reportAudio('pause'); });
  audioEl.addEventListener('ended', () => {
    const it = audioQueue[audioIdx];
    if (!it || audioEnded) return;
    audioEnded = true;
    reportAudio('stop', true);
    postPlayed(it);
    it.played = true; it.position_ticks = 0;
    if (audioIdx + 1 < audioQueue.length) {
      audioIdx++;
      startAudio();
    } else {
      toast('播放结束');
      markAudioRows();
    }
  });
  audioEl.addEventListener('error', () => {
    if (audioDock && !audioDock.hidden && audioEl.src) {
      toast('播放失败：源不可达或浏览器不支持该编码', true);
    }
  });
}
function markAudioRows() {
  const cur = audioQueue[audioIdx];
  $$('[data-audio-row]').forEach((row) => {
    const on = !!cur && !!audioDock && !audioDock.hidden &&
      String(row.dataset.audioRow) === String(cur.id);
    row.classList.toggle('is-playing', on);
    if (on) row.setAttribute('aria-current', 'true');
    else row.removeAttribute('aria-current');
  });
}
/* Fire-and-forget played mark; guests are read-only, so no
   request is sent at all (the write would 403). */
function postPlayed(it) {
  if (!it || isGuest()) return;
  fetch(`/api/media/items/${encodeURIComponent(it.id)}/played`, {
    method: 'POST', credentials: 'same-origin', keepalive: true,
    headers: { 'Content-Type': 'application/json', 'X-Tesea-Request': '1' },
    body: JSON.stringify({ played: true }),
  }).catch(() => {});
}
function reportAudio(event, keepalive) {
  const it = audioQueue[audioIdx];
  if (!it || !audioEl || isGuest()) return;
  const secs = Number.isFinite(audioEl.currentTime) ? audioEl.currentTime : 0;
  if (!audioSeekDone && secs <= 0) return;
  if (event === 'progress' && secs <= 0) return;
  it.position_ticks = Math.round(secs * TICKS);
  fetch(`/api/media/items/${encodeURIComponent(it.id)}/progress`, {
    method: 'POST', credentials: 'same-origin', keepalive: !!keepalive,
    headers: { 'Content-Type': 'application/json', 'X-Tesea-Request': '1' },
    body: JSON.stringify({
      position_ticks: Math.round(secs * TICKS),
      duration_ticks: Number.isFinite(audioEl.duration) ? Math.round(audioEl.duration * TICKS) : 0,
      event,
    }),
  }).catch(() => {});
}
function startAudio() {
  const it = audioQueue[audioIdx];
  if (!it) return;
  ensureAudioDock();
  audioSeekDone = false; audioEnded = false; audioLastReport = Date.now();
  const unit = audioUnit(audioParent);
  $('#audio-title', audioDock).textContent = it.name || '';
  $('#audio-sub', audioDock).textContent = [
    audioParent && audioParent.name ? audioParent.name : '',
    it.episode_no ? `第 ${it.episode_no} ${unit}` : '',
    `${audioIdx + 1} / ${audioQueue.length}`,
  ].filter(Boolean).join(' · ');
  $('.audio-dock-icon', audioDock).innerHTML =
    icon(audioParent && audioParent.type === 'audiobook' ? 'headphones' : 'music');
  const prev = $('#audio-prev', audioDock), next = $('#audio-next', audioDock);
  prev.disabled = audioIdx <= 0;
  next.disabled = audioIdx >= audioQueue.length - 1;
  prev.setAttribute('aria-label', `上一${unit}`);
  next.setAttribute('aria-label', `下一${unit}`);
  audioDock.hidden = false;
  document.body.classList.add('audio-open');
  audioEl.src = `/api/media/items/${encodeURIComponent(it.id)}/stream`;
  audioEl.load();
  const p = audioEl.play();
  if (p && p.catch) p.catch(() => { /* autoplay blocked: native controls remain */ });
  if ('mediaSession' in navigator && window.MediaMetadata) {
    try {
      navigator.mediaSession.metadata = new MediaMetadata({
        title: it.name || '', album: (audioParent && audioParent.name) || '',
        artwork: it.poster_url ? [{ src: it.poster_url }] : [],
      });
    } catch (e) { /* best effort */ }
  }
  markAudioRows();
}
function playAudioQueue(queue, idx, parent) {
  ensureAudioDock();
  const it = queue[idx];
  if (!it) return;
  /* Tapping the current row toggles pause/play. */
  const cur = audioQueue[audioIdx];
  if (cur && String(cur.id) === String(it.id) && !audioDock.hidden && !audioEnded) {
    if (audioEl.paused) { const p = audioEl.play(); if (p && p.catch) p.catch(() => {}); }
    else audioEl.pause();
    return;
  }
  if (cur && !audioEnded) reportAudio('pause');
  audioQueue = queue; audioIdx = idx; audioParent = parent || null;
  startAudio();
}
function stepAudio(dir) {
  const next = audioIdx + dir;
  if (next < 0 || next >= audioQueue.length) return;
  if (!audioEnded) reportAudio('pause');
  audioIdx = next;
  startAudio();
}
function closeAudioDock() {
  if (!audioDock) return;
  if (!audioDock.hidden && !audioEnded && audioQueue[audioIdx]) reportAudio('pause', true);
  audioEl.pause(); audioEl.removeAttribute('src'); audioEl.load();
  audioQueue = []; audioIdx = -1; audioParent = null; audioEnded = false;
  audioDock.hidden = true;
  document.body.classList.remove('audio-open');
  markAudioRows();
}
window.addEventListener('beforeunload', () => {
  if (audioDock && !audioDock.hidden && !audioEnded) reportAudio('pause', true);
});

/* ---------------- player ---------------- */
const playerEl = $('#player'), video = $('#player-video');
let playing = null, progressTimer = null, idleTimer = null, seekDone = false, endedReported = false;
let nextEpisode = null;
/* C2 recoverable player: buffering indicator + bounded
   auto-retry on transient failure + manual retry that keeps
   the playback position. */
let playerRetries = 0, playerRetryTimer = null, bufferingTimer = null;
function showBuffering(slow) {
  const box = $('#player-buffering');
  if (!box || playerEl.hidden) return;
  box.hidden = false;
  $('#player-buffering-text').textContent = slow
    ? '缓冲较慢，正在等待数据…' : '缓冲中…';
  clearTimeout(bufferingTimer);
  if (!slow) {
    bufferingTimer = setTimeout(() => {
      if (!box.hidden) $('#player-buffering-text').textContent =
        '缓冲较慢，正在等待数据…';
    }, 12000);
  }
}
function hideBuffering() {
  const box = $('#player-buffering');
  if (box) box.hidden = true;
  clearTimeout(bufferingTimer);
}
function playerErrorText() {
  const code = video.error && video.error.code;
  switch (code) {
    case 1: return '播放被中断，可重试播放。';
    case 2: return '网络中断或源站无响应，可重试播放（将从当前位置继续）。';
    case 3: return '解码失败，浏览器可能不支持该编码格式，可重试或换一个版本。';
    case 4: return '无法加载播放源（链接可能已过期或格式不受支持），可重试播放。';
    default: return '无法播放此文件，可重试播放（将从当前位置继续）。';
  }
}
function retryPlayer() {
  if (!playing || playerEl.hidden) return;
  clearTimeout(playerRetryTimer); playerRetryTimer = null;
  $('#player-error').hidden = true;
  const pos = Number.isFinite(video.currentTime) && video.currentTime > 0
    ? video.currentTime
    : (Number(playing.position_ticks) || 0) / TICKS;
  if (pos > 0) playing.position_ticks = Math.round(pos * TICKS);
  seekDone = false;
  showBuffering(false);
  video.src = `/api/media/items/${encodeURIComponent(playing.id)}/stream`;
  video.load();
  const p = video.play();
  if (p && p.catch) p.catch(() => { /* native controls remain */ });
}
async function resolvePlayable(it) {
  if (isPlayable(it)) return it;
  if (it.type !== 'series' && it.type !== 'season') return null;
  const children = await fetchChildren(it.id);
  /* 立即播放 must not start on a special: season 0 sorts after
     every real season, both for direct episodes and seasons. */
  const epOrder = (a, b) => {
    const sa = a.season_no || 0, sb = b.season_no || 0;
    return (sa === 0) - (sb === 0) || sa - sb ||
      (a.episode_no || 0) - (b.episode_no || 0);
  };
  const direct = children.filter(isPlayable).sort(epOrder);
  if (direct.length) {
    const positive = direct.filter((e) => (e.season_no || 0) > 0);
    return pickEpisode(positive.length ? positive : direct);
  }
  const seasons = children.filter((c) => c.type === 'season')
    .sort((a, b) => {
      const sa = a.season_no || 0, sb = b.season_no || 0;
      return (sa === 0) - (sb === 0) || sa - sb;
    });
  let first = null;
  for (const season of seasons) {
    const eps = (await fetchChildren(season.id)).filter(isPlayable)
      .sort((a, b) => (a.episode_no || 0) - (b.episode_no || 0));
    if (!eps.length) continue;
    if (!first) first = eps[0];
    const pick = eps.find((e) => e.position_ticks > 0) || eps.find((e) => !e.played);
    if (pick) return pick;
  }
  return first;
}
function pickEpisode(eps) {
  return eps.find((e) => e.position_ticks > 0) || eps.find((e) => !e.played) || eps[0] || null;
}
async function playItem(it) {
  if (isAudioParent(it) || isAudioLeaf(it)) {
    try {
      if (isAudioParent(it)) {
        toast('正在准备播放…');
        const tracks = sortAudio(await fetchChildren(it.id));
        if (!tracks.length) { toast(`没有可播放的${audioListLabel(it)}`, true); return; }
        playAudioQueue(tracks, tracks.indexOf(pickEpisode(tracks)), it);
      } else if (it.parent_id) {
        const cur = audioQueue[audioIdx];
        if (cur && String(cur.id) === String(it.id) && audioDock && !audioDock.hidden) {
          playAudioQueue(audioQueue, audioIdx, audioParent);
          return;
        }
        toast('正在准备播放…');
        const [children, parent] = await Promise.all([
          fetchChildren(it.parent_id),
          apiGet(`/api/media/items/${encodeURIComponent(it.parent_id)}`).catch(() => null),
        ]);
        const tracks = sortAudio(children);
        const idx = tracks.findIndex((t) => String(t.id) === String(it.id));
        if (idx < 0) { playAudioQueue([it], 0, parent); return; }
        playAudioQueue(tracks, idx,
          parent && isAudioParent(parent) ? parent : { id: it.parent_id, name: it.series_name || '' });
      } else {
        playAudioQueue([it], 0, null);
      }
    } catch (ex) { toast(`无法播放：${ex.message}`, true); }
    return;
  }
  let target = it;
  try {
    if (!isPlayable(it)) {
      toast('正在准备播放…');
      target = await resolvePlayable(it);
    }
  } catch (ex) { toast(`无法播放：${ex.message}`, true); return; }
  if (!target) { toast('没有可播放的剧集', true); return; }
  openPlayer(target);
}
function openPlayer(it) {
  if (audioEl && !audioEl.paused) audioEl.pause();
  playing = it; seekDone = false; endedReported = false;
  nextEpisode = null;
  $('#player-next').hidden = true;
  /* 下一集（C3 跨季）：走后端 /next（NextEpisode 跨季跨壳，
     与 8220 同口径），季末自动跳下一季首集；旧实现只在
     同季 children 里找，季末按钮消失且不自动跳。404 =
     真没有下一集（按钮不显示）；其他失败 toast 明示，
     不静默。 */
  if (it.type === 'episode') {
    apiGet(`/api/media/items/${encodeURIComponent(it.id)}/next`)
      .then((next) => {
        if (playing !== it || playerEl.hidden) return;
        nextEpisode = next && next.id ? remember([next])[0] : null;
        $('#player-next').hidden = !nextEpisode;
        if (nextEpisode) {
          $('#player-next').title =
            `下一集 ${epLabel(nextEpisode)} ${nextEpisode.name || ''}`.trim();
        }
      })
      .catch((ex) => {
        if (playing !== it || playerEl.hidden) return;
        if (ex && ex.status === 404) return; // 全剧最后一集
        toast(`下一集获取失败：${ex.message || '请稍后重试'}`, true);
      });
  }
  $('#player-error').hidden = true;
  playerRetries = 0;
  clearTimeout(playerRetryTimer); playerRetryTimer = null;
  $('#player-title').textContent = it.series_name && it.type === 'episode' ? it.series_name : it.name;
  $('#player-sub').textContent = it.type === 'episode'
    ? [epLabel(it), it.name].filter(Boolean).join(' · ')
    : [it.year || '', typeLabel(it.type)].filter(Boolean).join(' · ');
  playerEl.hidden = false;
  showBuffering(false);
  document.body.style.overflow = 'hidden';
  resetPlayerTools();
  video.src = `/api/media/items/${encodeURIComponent(it.id)}/stream`;
  video.load();
  const p = video.play();
  if (p && p.catch) p.catch(() => { /* autoplay blocked: native controls remain */ });
  if (playerEl.requestFullscreen) {
    const fp = playerEl.requestFullscreen();
    if (fp && fp.catch) fp.catch(() => {});
  }
  clearInterval(progressTimer);
  progressTimer = setInterval(() => reportProgress('progress'), 10000);
  pokeIdle();
}
function reportProgress(event, keepalive) {
  if (!playing || !video || isGuest()) return;
  const secs = Number.isFinite(video.currentTime) ? video.currentTime : 0;
  if (event === 'progress' && secs <= 0) return;
  /* Before the resume seek lands currentTime is 0: a stop/pause
     then must not overwrite the saved resume point. */
  if (!seekDone && secs <= 0) return;
  const body = JSON.stringify({
    position_ticks: Math.round(secs * TICKS),
    duration_ticks: Number.isFinite(video.duration) ? Math.round(video.duration * TICKS) : 0,
    event,
  });
  if (playing) playing.position_ticks = Math.round(secs * TICKS);
  fetch(`/api/media/items/${encodeURIComponent(playing.id)}/progress`, {
    method: 'POST', credentials: 'same-origin', keepalive: !!keepalive,
    headers: { 'Content-Type': 'application/json', 'X-Tesea-Request': '1' }, body,
  }).catch(() => {});
}
function closePlayer() {
  if (playerEl.hidden) return;
  clearTimeout(playerRetryTimer); playerRetryTimer = null;
  hideBuffering();
  closePlayerMenus();
  if (!endedReported) reportProgress('stop', true);
  clearInterval(progressTimer); progressTimer = null;
  video.pause(); video.removeAttribute('src'); video.load();
  playing = null; nextEpisode = null;
  $('#player-next').hidden = true;
  playerEl.hidden = true;
  document.body.style.overflow = '';
  if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
}
function pokeIdle() {
  playerEl.classList.remove('idle');
  clearTimeout(idleTimer);
  idleTimer = setTimeout(() => {
    if (!video.paused && !playerEl.classList.contains('menu-open')) {
      playerEl.classList.add('idle');
    }
  }, 3200);
}
/* A10 播放器工具：倍速菜单、音轨/字幕（浏览器真有才显示，
   没有就隐藏不冒充）、双击左右快进/快退 10 秒。 */
const PLAYER_RATES = [0.5, 0.75, 1, 1.25, 1.5, 2];
let playerRate = 1;
try { playerRate = Number(localStorage.getItem('tesea-player-rate')) || 1; } catch (e) { /* ignore */ }
if (!PLAYER_RATES.includes(playerRate)) playerRate = 1;
function closePlayerMenus() {
  $$('.player-menu', playerEl).forEach((m) => { m.hidden = true; });
  $$('.player-tool', playerEl).forEach((b) => b.setAttribute('aria-expanded', 'false'));
  playerEl.classList.remove('menu-open');
}
function togglePlayerMenu(btn, menu) {
  const willOpen = menu.hidden;
  closePlayerMenus();
  if (willOpen) {
    menu.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    playerEl.classList.add('menu-open');
    pokeIdle();
  }
}
function playerMenuItem(label, on, onPick) {
  const btn = document.createElement('button');
  btn.type = 'button';
  btn.className = 'player-menu-item' + (on ? ' on' : '');
  btn.setAttribute('role', 'menuitemradio');
  btn.setAttribute('aria-checked', on ? 'true' : 'false');
  btn.textContent = label;
  btn.addEventListener('click', () => { onPick(); closePlayerMenus(); pokeIdle(); });
  return btn;
}
function renderSpeedMenu() {
  const menu = $('#player-speed-menu');
  menu.innerHTML = '';
  PLAYER_RATES.forEach((rate) => {
    menu.appendChild(playerMenuItem(`${rate}x`, rate === playerRate, () => {
      playerRate = rate;
      video.playbackRate = rate;
      $('#player-speed').textContent = `${rate}x`;
      try { localStorage.setItem('tesea-player-rate', String(rate)); } catch (e) { /* ignore */ }
      renderSpeedMenu();
    }));
  });
  $('#player-speed').textContent = `${playerRate}x`;
}
function renderTrackMenus() {
  const audioWrap = $('#player-audio-wrap'), audioMenu = $('#player-audio-menu');
  const tracks = video.audioTracks;
  if (tracks && tracks.length > 1) {
    audioWrap.hidden = false;
    audioMenu.innerHTML = '';
    for (let i = 0; i < tracks.length; i++) {
      const track = tracks[i];
      audioMenu.appendChild(playerMenuItem(
        track.label || track.language || `音轨 ${i + 1}`, !!track.enabled, () => {
          for (let j = 0; j < tracks.length; j++) tracks[j].enabled = j === i;
          renderTrackMenus();
        }));
    }
  } else {
    audioWrap.hidden = true;
    audioMenu.innerHTML = '';
  }
  const subsWrap = $('#player-subs-wrap'), subsMenu = $('#player-subs-menu');
  const textTracks = Array.from(video.textTracks || [])
    .filter((t) => ['subtitles', 'captions'].includes(t.kind));
  if (textTracks.length) {
    subsWrap.hidden = false;
    subsMenu.innerHTML = '';
    const anyOn = textTracks.some((t) => t.mode === 'showing');
    subsMenu.appendChild(playerMenuItem('关闭字幕', !anyOn, () => {
      textTracks.forEach((t) => { t.mode = 'disabled'; });
      renderTrackMenus();
    }));
    textTracks.forEach((track, i) => {
      subsMenu.appendChild(playerMenuItem(
        track.label || track.language || `字幕 ${i + 1}`, track.mode === 'showing', () => {
          textTracks.forEach((t) => { t.mode = t === track ? 'showing' : 'disabled'; });
          renderTrackMenus();
        }));
    });
  } else {
    subsWrap.hidden = true;
    subsMenu.innerHTML = '';
  }
}
function resetPlayerTools() {
  closePlayerMenus();
  renderSpeedMenu();
  video.playbackRate = playerRate;
  $('#player-audio-wrap').hidden = true;
  $('#player-subs-wrap').hidden = true;
  const hint = $('#player-seek-hint');
  if (hint) hint.hidden = true;
}
let seekHintTimer = null;
function seekBy(delta, clientX) {
  if (!Number.isFinite(video.duration) || video.duration <= 0) return;
  video.currentTime = Math.min(video.duration, Math.max(0, video.currentTime + delta));
  const hint = $('#player-seek-hint');
  hint.textContent = delta > 0 ? '快进 10 秒' : '快退 10 秒';
  hint.className = delta > 0 ? 'seek-right' : 'seek-left';
  hint.hidden = false;
  clearTimeout(seekHintTimer);
  seekHintTimer = setTimeout(() => { hint.hidden = true; }, 700);
  pokeIdle();
}
(() => {
  const speedBtn = $('#player-speed');
  if (speedBtn) {
    speedBtn.addEventListener('click', (e) => {
      e.stopPropagation();
      renderSpeedMenu();
      togglePlayerMenu(speedBtn, $('#player-speed-menu'));
    });
  }
  const audioBtn = $('#player-audio');
  if (audioBtn) {
    audioBtn.addEventListener('click', (e) => {
      e.stopPropagation();
      renderTrackMenus();
      togglePlayerMenu(audioBtn, $('#player-audio-menu'));
    });
  }
  const subsBtn = $('#player-subs');
  if (subsBtn) {
    subsBtn.addEventListener('click', (e) => {
      e.stopPropagation();
      renderTrackMenus();
      togglePlayerMenu(subsBtn, $('#player-subs-menu'));
    });
  }
  playerEl.addEventListener('click', (e) => {
    if (!e.target.closest('.player-menu-wrap')) closePlayerMenus();
  });
  /* 双击左右半区 ±10s；按钮/菜单/顶栏区域不触发，避免与
     关闭、下一集冲突。原生 controls 的双击全屏一并拦下。 */
  const seekZone = (e) => {
    if (playerEl.hidden) return;
    if (e.target.closest('button,.player-bar,.player-menu')) return;
    const rect = playerEl.getBoundingClientRect();
    const x = (e.clientX != null ? e.clientX
      : e.changedTouches && e.changedTouches[0].clientX) - rect.left;
    seekBy(x < rect.width / 2 ? -10 : 10, x);
  };
  playerEl.addEventListener('dblclick', (e) => { e.preventDefault(); seekZone(e); });
  let lastTapAt = 0, lastTapX = 0;
  playerEl.addEventListener('touchend', (e) => {
    if (e.target.closest('button,.player-bar,.player-menu')) return;
    const touch = e.changedTouches[0];
    const now = Date.now();
    if (now - lastTapAt < 320 && Math.abs(touch.clientX - lastTapX) < 80) {
      e.preventDefault();
      seekZone(e);
      lastTapAt = 0;
    } else {
      lastTapAt = now;
      lastTapX = touch.clientX;
    }
  }, { passive: false });
  video.addEventListener('loadedmetadata', renderTrackMenus);
  video.addEventListener('canplay', renderTrackMenus);
  if (video.textTracks && video.textTracks.addEventListener) {
    video.textTracks.addEventListener('addtrack', renderTrackMenus);
  }
  if (video.audioTracks && video.audioTracks.addEventListener) {
    video.audioTracks.addEventListener('addtrack', renderTrackMenus);
  }
})();
video.addEventListener('loadedmetadata', () => {
  if (seekDone || !playing) return;
  seekDone = true;
  const pos = (Number(playing.position_ticks) || 0) / TICKS;
  if (pos > 10 && Number.isFinite(video.duration) && pos < video.duration - 30) {
    try { video.currentTime = pos; toast('已从上次位置继续播放'); } catch (e) { /* ignore */ }
  }
});
video.addEventListener('pause', () => { if (!video.ended) reportProgress('pause'); pokeIdle(); });
video.addEventListener('play', pokeIdle);
video.addEventListener('ended', () => {
  if (endedReported) return;
  endedReported = true;
  reportProgress('stop', true);
  /* Mark played explicitly: runtime=0 items never cross the
     backend 90% threshold and would stay in continue-watching. */
  if (playing) {
    postPlayed(playing);
    playing.played = true; playing.position_ticks = 0;
  }
  /* Auto-advance only on a natural end with a known next
     episode; the button covers manual skipping. */
  if (nextEpisode && !playerEl.hidden) {
    const next = nextEpisode;
    toast(`正在播放下一集${epLabel(next) ? ` ${epLabel(next)}` : ''}`);
    openPlayer(next);
    return;
  }
  toast('播放结束');
  closePlayer();
});
video.addEventListener('error', () => {
  if (playerEl.hidden || !video.src || !playing) return;
  hideBuffering();
  // Transient failures (network / expired 302) auto-retry
  // twice with backoff before surfacing the error overlay;
  // the overlay always offers a manual retry at position.
  const code = video.error && video.error.code;
  if ((code === 2 || code === 4 || !code) && playerRetries < 2) {
    playerRetries++;
    toast(`播放中断，正在重试（${playerRetries}/2）…`);
    clearTimeout(playerRetryTimer); playerRetryTimer = null;
    playerRetryTimer = setTimeout(retryPlayer, 1500 * playerRetries);
    showBuffering(false);
    return;
  }
  $('#player-error-text').textContent = playerErrorText();
  $('#player-error').hidden = false;
}, true);
['loadstart', 'waiting', 'stalled', 'seeking'].forEach((ev) =>
  video.addEventListener(ev, () => {
    if (!playerEl.hidden && !video.paused) showBuffering(ev === 'stalled');
  }));
['playing', 'canplay'].forEach((ev) =>
  video.addEventListener(ev, () => { hideBuffering(); playerRetries = 0; }));
video.addEventListener('pause', () => {
  /* 自动重试等待期间 error 会连带 pause，不能把缓冲指示藏掉 */
  if (!playerRetryTimer) hideBuffering();
});
playerEl.addEventListener('mousemove', pokeIdle);
playerEl.addEventListener('focusin', pokeIdle);
playerEl.addEventListener('touchstart', pokeIdle, { passive: true });
$('#player-close').addEventListener('click', closePlayer);
$('#player-next').addEventListener('click', () => {
  if (nextEpisode) openPlayer(nextEpisode);
});
$('#player-error-close').addEventListener('click', closePlayer);
$('#player-error-retry').addEventListener('click', () => {
  playerRetries = 0;
  retryPlayer();
});
document.addEventListener('fullscreenchange', () => {
  /* Leaving fullscreen keeps the overlay player open; Esc again closes it. */
  pokeIdle();
});
window.addEventListener('beforeunload', () => {
  if (!playerEl.hidden) reportProgress('stop', true);
});


/* ---------------- account prefs （货架 / 主题） ---------------- */
function switchHTML(checked, attrs, label) {
  return `<label class="unplayed-toggle switch-only">
    <input type="checkbox" ${checked ? 'checked' : ''} ${attrs || ''}
      aria-label="${esc(label || '开关')}"></label>`;
}
function bindSeg(root, attr, onPick) {
  $$('[' + attr + ']', root).forEach((btn) => btn.addEventListener('click', () => {
    $$('[' + attr + ']', root).forEach((b) => b.classList.toggle('on', b === btn));
    onPick(btn.getAttribute(attr));
  }));
}
async function bindAccountPrefs(alive) {
  bindSeg(view, 'data-shelf-style', (v) => {
    prefs().home.style = v === 'compact' ? 'compact' : 'poster';
    savePrefs(true);
  });
  bindSeg(view, 'data-theme-mode', (v) => { prefs().theme.mode = v; savePrefs(true); });
  bindSeg(view, 'data-theme-brand', (v) => { prefs().theme.brand = v; savePrefs(true); });
  bindSeg(view, 'data-theme-perf', (v) => {
    prefs().theme.perf = v === 'smooth' ? 'smooth' : '';
    savePrefs(true);
  });
  const box = $('#shelf-list');
  if (!box) return;
  let shelves = [];
  try {
    const data = await apiGet('/api/home');
    shelves = Array.isArray(data && data.shelves) ? data.shelves : [];
  } catch (ex) {
    if (alive()) {
      box.innerHTML = `<p class="set-note err">货架加载失败：${esc(ex.message)}</p>
        <div class="set-actions"><button class="btn btn-sm" type="button" id="shelf-retry">重试</button></div>`;
      const retry = $('#shelf-retry', box);
      if (retry) retry.addEventListener('click', () => bindAccountPrefs(alive));
    }
    return;
  }
  if (!alive() || !document.body.contains(box)) return;
  if (!shelves.length) {
    box.innerHTML = '<p class="set-note">暂无货架，添加媒体库或规则库后会出现在这里。</p>';
    return;
  }
  const renderRows = () => {
    const p = prefs().home;
    const rank = new Map(p.order.map((k, i) => [String(k), i]));
    const rows = shelves.slice().sort((a, b) => {
      const ra = rank.has(String(a.key)) ? rank.get(String(a.key)) : Infinity;
      const rb = rank.has(String(b.key)) ? rank.get(String(b.key)) : Infinity;
      return ra - rb;
    });
    const hidden = new Set(p.hidden);
    box.innerHTML = rows.map((s, i) => `
      <div class="shelf-row" data-shelf="${esc(s.key)}">
        <span class="shelf-name">${esc(s.title || s.key)}
          <small>${s.kind === 'rule' ? '规则库' : '媒体库'}${s.item_count != null ? ` · ${esc(s.item_count)} 项` : ''}</small></span>
        <button type="button" class="icon-btn shelf-move" data-shelf-up="${esc(s.key)}"
          ${i === 0 ? 'disabled' : ''} aria-label="上移">${icon('up')}</button>
        <button type="button" class="icon-btn shelf-move" data-shelf-down="${esc(s.key)}"
          ${i === rows.length - 1 ? 'disabled' : ''} aria-label="下移">${icon('down')}</button>
        ${switchHTML(!hidden.has(String(s.key)), `data-shelf-visible="${esc(s.key)}"`, '在首页显示')}
      </div>`).join('');
    const move = (key, dir) => {
      const keys = rows.map((s) => String(s.key));
      const idx = keys.indexOf(String(key));
      const swap = idx + dir;
      if (idx < 0 || swap < 0 || swap >= keys.length) return;
      [keys[idx], keys[swap]] = [keys[swap], keys[idx]];
      prefs().home.order = keys;
      savePrefs(false);
      renderRows();
    };
    $$('[data-shelf-up]', box).forEach((b) =>
      b.addEventListener('click', () => move(b.dataset.shelfUp, -1)));
    $$('[data-shelf-down]', box).forEach((b) =>
      b.addEventListener('click', () => move(b.dataset.shelfDown, 1)));
    $$('[data-shelf-visible]', box).forEach((input) =>
      input.addEventListener('change', () => {
        const key = String(input.dataset.shelfVisible);
        const p2 = prefs().home;
        p2.hidden = input.checked
          ? p2.hidden.filter((k) => String(k) !== key)
          : Array.from(new Set(p2.hidden.concat(key)));
        savePrefs(false);
        toast(input.checked ? '已在首页显示' : '已从首页隐藏');
      }));
  };
  renderRows();
}

/* ---------------- rule libraries (A2/B2) ---------------- */
const LIB_TYPE_LABEL = {
  movies: '电影', tvshows: '剧集', homevideos: '家庭视频',
  mixed: '综合', music: '音乐', audiobooks: '有声书',
};
const libTypeLabel = (t) => LIB_TYPE_LABEL[t] || typeLabel(t) || '综合';
function ruleEditable(rule) {
  if (isGuest()) return false;
  if (isAdmin()) return true;
  if (rule.owner_id == null) return false;
  const myId = state.me && (state.me.id != null ? state.me.id : state.me.user_id);
  /* me 不带 id 时，后端只回公共 + 本人规则库，有 owner 即本人 */
  return myId == null || String(rule.owner_id) === String(myId);
}
function ruleIsMine(rule) {
  if (rule.owner_id == null) return false;
  const myId = state.me && (state.me.id != null ? state.me.id : state.me.user_id);
  return myId == null || String(rule.owner_id) === String(myId);
}
async function pageRules(alive) {
  document.title = '规则库 · Tesea';
  view.innerHTML = `<div class="page-head"><h1>规则库</h1></div>${loadingHTML()}`;
  /* Templates (hit counts) load async and fill in after the
     rule list renders: the counts endpoint is the slow one
     (4K HDR quality scan), and Promise.all used to hold the
     whole page hostage to it — 2026-12-21 it timed out at
     30s and the page showed only the failure line. */
  const templatesPromise = apiGet('/api/media/rule-templates')
    .then((d) => ({ templates: Array.isArray(d) ? d : (d && d.items) || [], error: '' }))
    .catch((ex) => ({ templates: [], error: ex.message }));
  let rules;
  try {
    rules = await apiGet('/api/media/rule-libraries');
  } catch (ex) {
    if (alive()) view.innerHTML = errorHTML(ex.message);
    return;
  }
  if (!alive()) return;
  rules = Array.isArray(rules) ? rules : (rules && rules.items) || [];
  const guest = isGuest();
  const sorted = rules.slice().sort((a, b) =>
    (Number(a.sort_order) || 0) - (Number(b.sort_order) || 0));
  const mine = sorted.filter(ruleIsMine);
  const pub = sorted.filter((r) => !ruleIsMine(r));
  const ruleCard = (r, siblings) => {
    const editable = ruleEditable(r);
    const idx = siblings.indexOf(r);
    return `<article class="rule-card ${r.enabled === false ? 'is-off' : ''}">
      <div class="rule-main">
        <a class="rule-name" href="#/rule/${esc(r.id)}">${esc(r.name)}</a>
        <div class="rule-meta">
          <span>${esc(libTypeLabel(r.type))}</span>
          <span>${esc(r.item_count != null ? r.item_count : 0)} 项</span>
          ${r.owner_id != null ? '<span>个人</span>' : '<span>公共</span>'}
          ${r.enabled === false ? '<span class="rule-off-tag">已停用</span>' : ''}
        </div>
      </div>
      <div class="rule-actions">
        ${editable ? `
          <button type="button" class="icon-btn" data-rule-up="${esc(r.id)}" ${idx === 0 ? 'disabled' : ''} aria-label="上移">↑</button>
          <button type="button" class="icon-btn" data-rule-down="${esc(r.id)}" ${idx === siblings.length - 1 ? 'disabled' : ''} aria-label="下移">↓</button>
          <label class="rule-home-toggle"><span>首页</span>
            ${switchHTML(!!r.show_home, `data-rule-home="${esc(r.id)}"`, '首页展示')}</label>
          <a class="btn btn-sm" href="#/rule-edit/${esc(r.id)}">编辑</a>
          <button type="button" class="btn btn-sm" data-rule-toggle="${esc(r.id)}">${r.enabled === false ? '启用' : '停用'}</button>
          <button type="button" class="btn btn-sm btn-danger-ghost" data-rule-delete="${esc(r.id)}">删除</button>`
        : `<a class="btn btn-sm" href="#/rule/${esc(r.id)}">查看</a>`}
      </div>
    </article>`;
  };
  view.innerHTML = `
    <div class="page-head"><h1>规则库</h1>
      <span class="sub">共 ${rules.length} 个</span><span class="spacer"></span>
      ${guest ? '' : '<a class="btn btn-primary btn-sm" href="#/rule-edit/new">新建规则库</a>'}
    </div>
    <section class="section" id="rule-templates-section">
      <div class="section-head"><h2>模板</h2><span class="section-line"></span></div>
      <div id="rule-templates-body"><p class="set-note">模板加载中…</p></div>
    </section>
    ${mine.length ? sectionHTML('我的规则库',
      `<div class="rule-list">${mine.map((r) => ruleCard(r, mine)).join('')}</div>`) : ''}
    ${pub.length ? sectionHTML('公共规则库',
      `<div class="rule-list">${pub.map((r) => ruleCard(r, pub)).join('')}</div>`) : ''}
    ${!rules.length ? emptyHTML('暂无规则库',
      guest ? '管理员创建规则库后会出现在这里。' : '用上面的模板一键创建，或新建一个自定义规则库。') : ''}`;
  const byId = new Map(rules.map((r) => [String(r.id), r]));
  const refresh = () => { if (alive()) pageRules(alive); };
  templatesPromise.then(({ templates, error }) => {
    if (!alive()) return;
    const body = $('#rule-templates-body', view);
    if (!body) return;
    if (error) {
      body.innerHTML = `<p class="set-note err">模板加载失败：${esc(error)}</p>`;
      return;
    }
    if (!templates.length) {
      const section = $('#rule-templates-section', view);
      if (section) section.remove();
      return;
    }
    body.innerHTML = `<div class="template-grid">${templates.map((t) => `
        <article class="template-card">
          <div class="template-name">${esc(t.name)}</div>
          ${t.description ? `<p class="template-desc">${esc(t.description)}</p>` : ''}
          <div class="rule-meta"><span>${esc(libTypeLabel(t.type))}</span>
            ${t.count != null ? `<span>命中 ${esc(t.count)} 项</span>` : ''}
            ${t.personal ? '<span>个人</span>' : ''}</div>
          ${guest ? '' : `<button type="button" class="btn btn-sm btn-primary"
            data-template="${esc(t.key)}">一键创建</button>`}
        </article>`).join('')}</div>`;
    $$('[data-template]', body).forEach((btn) => btn.addEventListener('click', async () => {
      btn.disabled = true;
      try {
        const created = await apiPost('/api/media/rule-libraries/from-template',
          { key: btn.dataset.template });
        if (created && created.existed) {
          toast('该模板的规则库已存在');
          if (created.id != null) location.hash = `#/rule/${created.id}`;
          else refresh();
        } else {
          toast('规则库已创建，可继续调整条件');
          if (created && created.id != null) location.hash = `#/rule-edit/${created.id}`;
          else refresh();
        }
      } catch (ex) { toast(`创建失败：${ex.message}`, true); btn.disabled = false; }
    }));
  });
  const swapOrder = async (id, dir) => {
    const rule = byId.get(String(id));
    const siblings = (ruleIsMine(rule) ? mine : pub);
    const idx = siblings.indexOf(rule);
    const other = siblings[idx + dir];
    if (!rule || !other) return;
    try {
      const a = Number(rule.sort_order) || 0, b = Number(other.sort_order) || 0;
      await apiPut(`/api/media/rule-libraries/${encodeURIComponent(rule.id)}`,
        Object.assign({}, rule, { sort_order: a === b ? idx + dir : b }));
      await apiPut(`/api/media/rule-libraries/${encodeURIComponent(other.id)}`,
        Object.assign({}, other, { sort_order: a === b ? idx : a }));
      refresh();
    } catch (ex) { toast(`排序失败：${ex.message}`, true); }
  };
  $$('[data-rule-up]', view).forEach((b) =>
    b.addEventListener('click', () => swapOrder(b.dataset.ruleUp, -1)));
  $$('[data-rule-down]', view).forEach((b) =>
    b.addEventListener('click', () => swapOrder(b.dataset.ruleDown, 1)));
  $$('[data-rule-home]', view).forEach((input) => input.addEventListener('change', async () => {
    const rule = byId.get(String(input.dataset.ruleHome));
    try {
      await apiPut(`/api/media/rule-libraries/${encodeURIComponent(rule.id)}`,
        Object.assign({}, rule, { show_home: input.checked }));
      rule.show_home = input.checked;
      toast(input.checked ? '已展示到首页' : '已从首页移除');
    } catch (ex) {
      input.checked = !input.checked;
      toast(`保存失败：${ex.message}`, true);
    }
  }));
  $$('[data-rule-toggle]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const rule = byId.get(String(btn.dataset.ruleToggle));
    btn.disabled = true;
    try {
      await apiPut(`/api/media/rule-libraries/${encodeURIComponent(rule.id)}`,
        Object.assign({}, rule, { enabled: rule.enabled === false }));
      toast(rule.enabled === false ? '已启用' : '已停用');
      refresh();
    } catch (ex) { toast(`操作失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-rule-delete]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const rule = byId.get(String(btn.dataset.ruleDelete));
    if (!await confirmAction('删除规则库', `删除「${rule.name}」？只删规则，不删媒体文件。`, '删除')) return;
    try {
      await apiDelete(`/api/media/rule-libraries/${encodeURIComponent(rule.id)}`);
      toast('规则库已删除');
      refresh();
    } catch (ex) { toast(`删除失败：${ex.message}`, true); }
  }));
}
async function pageRule(id, alive) {
  view.innerHTML = loadingHTML();
  const LIMIT = 60;
  let offset = 0, total = Infinity, loading = false, done = false, sort = 'added_desc';
  let seq = 0, pendingReset = false;
  view.innerHTML = `
    ${backLinkHTML('#/rules')}
    <div class="page-head sub-head"><h1 id="rule-title">规则库</h1>
      <span class="sub" id="rule-total"></span><span class="spacer"></span>
      <label class="tool-field">排序
        <select id="rule-sort">${SORTS.map(([v, t]) =>
          `<option value="${v}">${t}</option>`).join('')}</select>
      </label>
    </div>
    <div id="rule-empty"></div>
    <div id="rule-grid" class="grid"></div>
    <div class="sentinel" id="rule-sentinel"></div>
    <div class="load-more" id="rule-more"></div>`;
  const grid = $('#rule-grid'), more = $('#rule-more');
  async function loadPage(reset) {
    if (loading) { if (reset) { pendingReset = true; seq++; } return; }
    if (done && !reset) return;
    loading = true;
    const my = ++seq;
    if (reset) {
      offset = 0; total = Infinity; done = false;
      grid.innerHTML = '<div class="skeleton-card"></div>'.repeat(6);
      $('#rule-empty').innerHTML = '';
    }
    more.textContent = '加载中…';
    try {
      const data = await apiGet(`/api/media/rule-libraries/${encodeURIComponent(id)}/items` +
        `?limit=${LIMIT}&offset=${offset}&sort=${encodeURIComponent(sort)}`);
      if (!alive() || my !== seq) return;
      const rule = data && data.rule_library;
      if (rule && rule.name) {
        $('#rule-title').textContent = rule.name;
        document.title = `${rule.name} · Tesea`;
      }
      const items = remember((data && data.items) || []);
      total = data && data.total != null ? data.total : items.length;
      $('#rule-total').textContent = `共 ${total} 项`;
      if (!items.length && offset === 0) {
        grid.innerHTML = '';
        $('#rule-empty').innerHTML = emptyHTML('没有命中内容', '调整规则条件后，命中的内容会出现在这里。');
        more.textContent = ''; done = true; return;
      }
      if (reset) grid.innerHTML = '';
      grid.insertAdjacentHTML('beforeend', items.map((it) => cardHTML(it)).join(''));
      offset += items.length;
      done = offset >= total || items.length === 0;
      more.textContent = done ? (total > LIMIT ? `已显示全部 ${total} 项` : '') : '';
    } catch (ex) {
      if (alive() && my === seq) {
        if (offset === 0) { grid.innerHTML = ''; $('#rule-empty').innerHTML = errorHTML(ex.message); }
        else toast(`加载失败：${ex.message}`, true);
        more.textContent = '';
      }
    } finally {
      loading = false;
      if (pendingReset && alive()) { pendingReset = false; loadPage(true); }
    }
  }
  $('#rule-sort').addEventListener('change', (e) => { sort = e.target.value; loadPage(true); });
  await loadPage(true);
  if (!alive()) return;
  const sentinel = $('#rule-sentinel');
  if (sentinel && 'IntersectionObserver' in window) {
    state.observer = new IntersectionObserver((entries) => {
      if (entries.some((en) => en.isIntersecting)) loadPage(false);
    }, { rootMargin: '600px 0px' });
    state.observer.observe(sentinel);
  }
}
const RULE_TYPE_OPTS = [['movie', '电影'], ['series', '剧集'], ['video', '视频'],
  ['album', '专辑'], ['audiobook', '有声书']];
const RULE_COUNTRY_OPTS = [['CN', '中国大陆'], ['HK', '香港'], ['TW', '台湾'],
  ['US', '美国'], ['JP', '日本'], ['KR', '韩国']];
const splitList = (v) => String(v || '').split(/[,，\n]/).map((s) => s.trim()).filter(Boolean);
async function pageRuleEdit(id, alive) {
  document.title = '编辑规则库 · Tesea';
  if (isGuest()) {
    view.innerHTML = emptyHTML('访客只读', '访客不能创建或编辑规则库。') +
      '<div style="text-align:center"><a class="btn btn-primary" href="#/rules">回到规则库</a></div>';
    return;
  }
  view.innerHTML = loadingHTML();
  const isNew = id === 'new';
  let rule = null;
  if (!isNew) {
    try {
      const rules = await apiGet('/api/media/rule-libraries');
      const list = Array.isArray(rules) ? rules : (rules && rules.items) || [];
      rule = list.find((r) => String(r.id) === String(id)) || null;
    } catch (ex) {
      if (alive()) view.innerHTML = errorHTML(ex.message);
      return;
    }
    if (!alive()) return;
    if (!rule) {
      view.innerHTML = emptyHTML('规则库不存在', '它可能已被删除。') +
        '<div style="text-align:center"><a class="btn btn-primary" href="#/rules">回到规则库</a></div>';
      return;
    }
    if (!ruleEditable(rule)) {
      view.innerHTML = emptyHTML('无编辑权限', '只有管理员或规则库创建者可以编辑。') +
        `<div style="text-align:center"><a class="btn btn-primary" href="#/rule/${esc(id)}">查看内容</a></div>`;
      return;
    }
  }
  const spec = (rule && rule.rules && typeof rule.rules === 'object') ? rule.rules : {};
  const checked = (list, v) => (Array.isArray(list) && list.map(String).includes(String(v))) ? 'checked' : '';
  const joinList = (list) => (Array.isArray(list) ? list.join(', ') : '');
  view.innerHTML = `
    ${backLinkHTML('#/rules')}
    <div class="page-head sub-head"><h1>${isNew ? '新建规则库' : '编辑规则库'}</h1></div>
    <form id="rule-form" class="editor-grid">
      <section class="set-card">
        <h2>基本</h2>
        <label class="field set-field"><span>名称</span>
          <input class="txt" id="rf-name" type="text" required maxlength="64"
            value="${esc(rule ? rule.name : '')}" placeholder="如 华语精选"></label>
        <label class="field set-field"><span>类型</span>
          <select class="txt" id="rf-type">
            ${Object.entries(LIB_TYPE_LABEL).map(([v, t]) =>
              `<option value="${v}" ${rule && rule.type === v ? 'selected' : ''}>${t}</option>`).join('')}
          </select></label>
        <div class="theme-group"><span>可见范围${isAdmin() ? '' : infoNote('普通用户创建的是个人规则库，只有自己可见。')}</span>
          <div class="seg" role="group" aria-label="可见范围" id="rf-scope">
            <button type="button" class="seg-btn ${rule && rule.owner_id != null ? '' : 'on'}"
              data-rf-personal="0" ${isAdmin() ? '' : 'disabled'}>公共</button>
            <button type="button" class="seg-btn ${!isAdmin() || (rule && rule.owner_id != null) ? 'on' : ''}"
              data-rf-personal="1">个人</button>
          </div>
        </div>
        <label class="field set-field"><span>排序（越小越靠前）</span>
          <input class="txt" id="rf-sort" type="number" inputmode="numeric"
            value="${esc(rule && rule.sort_order != null ? rule.sort_order : 0)}"></label>
        <div class="toggle-row"><span>启用</span>
          ${switchHTML(!rule || rule.enabled !== false, 'id="rf-enabled"', '启用')}</div>
        <div class="toggle-row"><span>首页展示</span>
          ${switchHTML(!!(rule && rule.show_home), 'id="rf-show-home"', '首页展示')}</div>
      </section>
      <section class="set-card">
        <h2>条件</h2>
        <div class="field set-field"><span>内容类型（不选 = 全部）</span>
          <div class="check-row">${RULE_TYPE_OPTS.map(([v, t]) => `
            <label class="check-chip"><input type="checkbox" data-rf-type="${v}" ${checked(spec.types, v)}><span>${t}</span></label>`).join('')}
          </div>
        </div>
        <div class="form-2col">
          <label class="field set-field"><span>年份起</span>
            <input class="txt" id="rf-year-min" type="number" inputmode="numeric"
              value="${esc(spec.year_min || '')}" placeholder="如 1990"></label>
          <label class="field set-field"><span>年份止</span>
            <input class="txt" id="rf-year-max" type="number" inputmode="numeric"
              value="${esc(spec.year_max || '')}" placeholder="如 1999"></label>
        </div>
        <label class="field set-field"><span>最低评分</span>
          <input class="txt" id="rf-rating" type="number" inputmode="decimal" step="0.1" min="0" max="10"
            value="${esc(spec.rating_min || '')}" placeholder="如 8.0，留空不限"></label>
        <label class="field set-field"><span>题材包含任一（逗号分隔）</span>
          <input class="txt" id="rf-genres" type="text" value="${esc(joinList(spec.genres_any))}"
            placeholder="如 剧情, 喜剧"></label>
        <label class="field set-field"><span>题材排除（逗号分隔）</span>
          <input class="txt" id="rf-genres-ex" type="text" value="${esc(joinList(spec.genres_exclude_any))}"
            placeholder="如 恐怖"></label>
        <div class="field set-field"><span>地区（不选 = 不限）</span>
          <div class="check-row">${RULE_COUNTRY_OPTS.map(([v, t]) => `
            <label class="check-chip"><input type="checkbox" data-rf-country="${v}" ${checked(spec.countries_any, v)}><span>${t}</span></label>`).join('')}
          </div>
        </div>
        <label class="field set-field"><span>最低分辨率</span>
          <select class="txt" id="rf-resolution">
            ${[['', '不限'], ['720', '720p'], ['1080', '1080p'], ['2160', '4K']]
              .map(([v, t]) => `<option value="${v}" ${String(spec.resolution_min || '') === v ? 'selected' : ''}>${t}</option>`).join('')}
          </select></label>
        <div class="toggle-row"><span>只要 HDR</span>
          ${switchHTML(!!spec.hdr_only, 'id="rf-hdr"', '只要 HDR')}</div>
        <div class="toggle-row"><span>只看未看</span>
          ${switchHTML(!!spec.unplayed_only, 'id="rf-unplayed"', '只看未看')}</div>
        <label class="field set-field"><span>路径包含任一（逗号分隔）</span>
          <input class="txt" id="rf-path-any" type="text" value="${esc(joinList(spec.path_contains_any))}"></label>
        <label class="field set-field"><span>路径包含全部（逗号分隔）</span>
          <input class="txt" id="rf-path-all" type="text" value="${esc(joinList(spec.path_contains_all))}"></label>
        <label class="field set-field"><span>路径排除（逗号分隔）</span>
          <input class="txt" id="rf-path-ex" type="text" value="${esc(joinList(spec.path_excludes_any))}"></label>
        <div class="field set-field"><span>限定媒体库（不选 = 全部）</span>
          <div class="check-row">${state.libraries.length
            ? state.libraries.map((lib) => `
              <label class="check-chip"><input type="checkbox" data-rf-lib="${esc(lib.id)}"
                ${checked(spec.library_ids, lib.id)}><span>${esc(lib.name)}</span></label>`).join('')
            : '<span class="set-note">暂无媒体库</span>'}
          </div>
        </div>
      </section>
      <section class="set-card editor-preview">
        <h2>预览</h2>
        <p class="set-note" id="rf-preview-note">调整条件后自动预览命中数。</p>
        <div class="preview-grid" id="rf-preview"></div>
        <div class="set-actions">
          <button class="btn btn-primary btn-sm" type="submit" id="rf-save">保存</button>
          <a class="btn btn-sm" href="#/rules">取消</a>
        </div>
      </section>
    </form>`;
  let personal = !isAdmin() || !!(rule && rule.owner_id != null);
  bindSeg(view, 'data-rf-personal', (v) => { personal = v === '1'; });
  const collectSpec = () => {
    const out = Object.assign({}, spec);
    const types = $$('[data-rf-type]:checked', view).map((el) => el.dataset.rfType);
    const countries = $$('[data-rf-country]:checked', view).map((el) => el.dataset.rfCountry);
    const libIds = $$('[data-rf-lib]:checked', view).map((el) => Number(el.dataset.rfLib));
    const num = (sel) => {
      const v = $(sel, view).value.trim();
      return v === '' ? 0 : Number(v);
    };
    out.types = types;
    out.year_min = num('#rf-year-min') || undefined;
    out.year_max = num('#rf-year-max') || undefined;
    out.rating_min = num('#rf-rating') || undefined;
    out.genres_any = splitList($('#rf-genres', view).value);
    out.genres_exclude_any = splitList($('#rf-genres-ex', view).value);
    out.countries_any = countries;
    const res = $('#rf-resolution', view).value;
    out.resolution_min = res ? Number(res) : undefined;
    out.hdr_only = $('#rf-hdr', view).checked || undefined;
    out.unplayed_only = $('#rf-unplayed', view).checked || undefined;
    out.path_contains_any = splitList($('#rf-path-any', view).value);
    out.path_contains_all = splitList($('#rf-path-all', view).value);
    out.path_excludes_any = splitList($('#rf-path-ex', view).value);
    out.library_ids = libIds;
    Object.keys(out).forEach((k) => {
      if (out[k] === undefined || (Array.isArray(out[k]) && !out[k].length)) delete out[k];
    });
    return out;
  };
  let previewTimer = null, previewSeq = 0;
  const runPreview = () => {
    clearTimeout(previewTimer);
    previewTimer = setTimeout(async () => {
      const my = ++previewSeq;
      const note = $('#rf-preview-note'), box = $('#rf-preview');
      if (!note || !box) return;
      note.textContent = '预览中…';
      try {
        const data = await apiPost('/api/media/rule-libraries/preview',
          { rules: collectSpec() });
        if (!alive() || my !== previewSeq) return;
        const items = remember((data && data.items) || []).slice(0, 12);
        note.textContent = `命中 ${data && data.count != null ? data.count : items.length} 项`;
        box.innerHTML = items.length
          ? items.map((it) => cardHTML(it)).join('')
          : '<p class="set-note">没有命中内容，放宽条件试试。</p>';
      } catch (ex) {
        if (!alive() || my !== previewSeq) return;
        note.textContent = `预览失败：${ex.message}`;
        box.innerHTML = '';
      }
    }, 500);
  };
  $('#rule-form').addEventListener('input', runPreview);
  $('#rule-form').addEventListener('change', runPreview);
  runPreview();
  $('#rule-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const name = $('#rf-name', view).value.trim();
    if (!name) { toast('请填写名称', true); return; }
    const btn = $('#rf-save', view);
    btn.disabled = true;
    const body = {
      name,
      type: $('#rf-type', view).value,
      rules: collectSpec(),
      enabled: $('#rf-enabled', view).checked,
      sort_order: Number($('#rf-sort', view).value) || 0,
      show_home: $('#rf-show-home', view).checked,
      personal,
    };
    try {
      if (isNew) {
        const created = await apiPost('/api/media/rule-libraries', body);
        toast('规则库已创建');
        location.hash = created && created.id != null ? `#/rule/${created.id}` : '#/rules';
      } else {
        await apiPut(`/api/media/rule-libraries/${encodeURIComponent(id)}`, body);
        toast('规则库已保存');
        location.hash = `#/rule/${id}`;
      }
    } catch (ex) {
      toast(`保存失败：${ex.message}`, true);
      btn.disabled = false;
    }
  });
}

/* ---------------- missing / history (A6/A8) ---------------- */
async function pageMissing(alive) {
  document.title = '缺集巡检 · Tesea';
  view.innerHTML = `<div class="page-head"><h1>缺集巡检</h1></div>${loadingHTML()}`;
  let data;
  try {
    data = await apiGet('/api/missing');
  } catch (ex) {
    if (alive()) view.innerHTML = errorHTML(ex.message);
    return;
  }
  if (!alive()) return;
  const items = (data && data.items) || [];
  view.innerHTML = `
    <div class="page-head"><h1>缺集巡检</h1>
      <span class="sub">${esc(data && data.total != null ? data.total : items.length)} 部剧有缺集</span>${infoNote('这里只做巡检展示。补集请到 Tesea 管理（8220）的订阅里处理，本页不会自动订阅。')}</div>` +
    (items.length ? `<div class="missing-list">${items.map((it) => `
      <article class="missing-row" data-item="${esc(it.id)}" tabindex="0" role="link"
          aria-label="${esc(it.name)}">
        ${thumbHTML(it.poster_url, it.name, 'missing-thumb', 'series')}
        <div class="missing-main">
          <div class="missing-name">${esc(it.name)}${it.year ? ` <small>${esc(it.year)}</small>` : ''}</div>
          <div class="missing-seasons">${(it.seasons || []).map((s) =>
            `<span class="missing-chip">第 ${esc(s.season)} 季缺 ${(s.missing || []).map((n) => `E${esc(n)}`).join('、')}</span>`).join('')}
          </div>
        </div>
        <span class="badge badge-ep missing-count">缺 ${esc(it.missing_count != null ? it.missing_count : '')} 集</span>
      </article>`).join('')}</div>`
      : emptyHTML('没有缺集', '所有剧集都完整，太好了。'));
}
async function pageHistory(alive) {
  document.title = '观看历史 · Tesea';
  view.innerHTML = `<div class="page-head"><h1>观看历史</h1></div>${loadingHTML()}`;
  const LIMIT = 60;
  let offset = 0, total = 0, loading = false, started = false, loadError = '';
  const items = [];
  const seen = new Set();
  async function loadMore() {
    if (loading || (started && offset >= total)) return;
    loading = true;
    loadError = '';
    try {
      const data = await apiGet(`/api/history?limit=${LIMIT}&offset=${offset}`);
      if (!alive()) return;
      started = true;
      total = data && data.total != null ? data.total : 0;
      const batch = remember((data && data.items) || []);
      let added = 0;
      batch.forEach((it) => {
        if (!seen.has(String(it.id))) { seen.add(String(it.id)); items.push(it); added++; }
      });
      offset += batch.length;
      if (!added) total = offset;
      render();
    } catch (ex) {
      if (!alive()) return;
      if (items.length) { loadError = ex.message; render(); }
      else view.innerHTML = errorHTML(ex.message);
    } finally { loading = false; }
  }
  function render() {
    view.innerHTML = `<div class="page-head"><h1>观看历史</h1>
        <span class="sub">${total ? `共 ${total} 条` : ''}</span></div>` +
      (items.length
        ? `<div class="grid">${items.map((it) => cardHTML(it)).join('')}</div>` +
          (loadError
            ? `<div style="text-align:center;margin:18px 0"><p class="set-note err">加载失败：${esc(loadError)}</p>
               <button class="btn" id="history-retry">重试</button></div>`
            : offset < total
              ? `<div style="text-align:center;margin:18px 0"><button class="btn" id="history-more">加载更多（${offset}/${total}）</button></div>`
              : '')
        : emptyHTML('还没有观看历史', '看过的内容会出现在这里。'));
    const btn = $('#history-more', view);
    if (btn) btn.addEventListener('click', () => { btn.disabled = true; loadMore(); });
    const retry = $('#history-retry', view);
    if (retry) retry.addEventListener('click', () => { retry.disabled = true; loadMore(); });
  }
  await loadMore();
}

/* ---------------- admin: libraries (B1) ---------------- */
async function pageAdminLibraries(alive) {
  document.title = '媒体库管理 · Tesea';
  view.innerHTML = `<div class="page-head"><h1>媒体库管理</h1></div>${loadingHTML()}`;
  let libs, scanRuns = [], scanError = '';
  try {
    [libs, scanRuns] = await Promise.all([
      apiGet('/api/libraries'),
      apiGet('/api/scan-runs?limit=10')
        .then((d) => (Array.isArray(d) ? d : (d && d.items) || []))
        .catch((ex) => { scanError = ex.message; return []; }),
    ]);
  } catch (ex) {
    if (alive()) view.innerHTML = errorHTML(ex.message);
    return;
  }
  if (!alive()) return;
  libs = (Array.isArray(libs) ? libs : (libs && libs.items) || [])
    .slice().sort((a, b) => (Number(a.sort_order) || 0) - (Number(b.sort_order) || 0));
  state.libraries = libs;
  renderSidebarLibraries();
  const typeOptions = (cur) => Object.entries(LIB_TYPE_LABEL).map(([v, t]) =>
    `<option value="${v}" ${cur === v ? 'selected' : ''}>${t}</option>`).join('');
  const rootsOf = (lib) => (Array.isArray(lib.roots) ? lib.roots : [])
    .map((r) => (typeof r === 'object' && r !== null ? r : { path: String(r) }));
  view.innerHTML = `
    <div class="page-head"><h1>媒体库管理</h1><span class="sub">共 ${libs.length} 个库</span></div>
    <section class="set-card admin-create">
      <h2>新建媒体库</h2>
      <form id="lib-create-form" class="form-3col">
        <label class="field set-field"><span>名称</span>
          <input class="txt" id="lc-name" type="text" required maxlength="64" placeholder="如 电影"></label>
        <label class="field set-field"><span>类型</span>
          <select class="txt" id="lc-type">${typeOptions('movies')}</select></label>
        <label class="field set-field"><span>根路径</span>
          <input class="txt" id="lc-root" type="text" required placeholder="/vol1/1000/media/电影"></label>
        <div class="set-actions"><button class="btn btn-primary btn-sm" type="submit">建库并扫描</button></div>
      </form>
    </section>
    <div class="admin-lib-list">${libs.length ? libs.map((lib, i) => `
      <section class="set-card admin-lib" data-lib="${esc(lib.id)}">
        <div class="admin-lib-head">
          <div class="admin-lib-title">
            <input class="txt admin-lib-name" type="text" value="${esc(lib.name)}"
              aria-label="媒体库名称" maxlength="64">
            <span class="rule-meta"><span>${esc(lib.item_count != null ? lib.item_count : 0)} 项</span></span>
          </div>
          <button type="button" class="icon-btn" data-lib-up="${esc(lib.id)}" ${i === 0 ? 'disabled' : ''} aria-label="上移">↑</button>
          <button type="button" class="icon-btn" data-lib-down="${esc(lib.id)}" ${i === libs.length - 1 ? 'disabled' : ''} aria-label="下移">↓</button>
        </div>
        <div class="form-2col">
          <label class="field set-field"><span>类型</span>
            <select class="txt admin-lib-type">${typeOptions(lib.type)}</select></label>
          <div class="toggle-row"><span>首页隐藏</span>
            ${switchHTML(!!lib.home_hidden, `data-lib-hidden="${esc(lib.id)}"`, '首页隐藏')}</div>
        </div>
        <div class="root-list">
          ${rootsOf(lib).length ? rootsOf(lib).map((r) => `
            <div class="root-row"><span class="root-path">${esc(r.path || '')}</span>
              ${r.id != null ? `<button type="button" class="btn btn-sm btn-danger-ghost"
                data-root-delete="${esc(lib.id)}:${esc(r.id)}">移除</button>` : ''}
            </div>`).join('')
            : '<p class="set-note">暂无根路径</p>'}
          <form class="root-add" data-root-form="${esc(lib.id)}">
            <input class="txt" type="text" placeholder="添加根路径，如 /vol1/1000/media/剧集" aria-label="根路径">
            <button class="btn btn-sm" type="submit">添加</button>
          </form>
        </div>
        <div class="set-actions">
          <button type="button" class="btn btn-primary btn-sm" data-lib-save="${esc(lib.id)}">保存</button>
          <button type="button" class="btn btn-sm" data-lib-scan="${esc(lib.id)}">扫描</button>
          <button type="button" class="btn btn-sm btn-danger-ghost" data-lib-delete="${esc(lib.id)}">删除媒体库</button>
        </div>
      </section>`).join('')
      : emptyHTML('暂无媒体库', '用上面的表单新建第一个媒体库。')}
    </div>
    <section class="set-card" style="margin-top:18px">
      <h2>最近扫描</h2>
      ${scanError ? `<p class="set-note err">扫描记录加载失败：${esc(scanError)}</p>`
        : scanRuns.length ? `<div class="log-list">${scanRuns.map((r) => `
          <div class="log-row">
            <span class="log-name">${esc(r.library_name || r.name || '扫描')}</span>
            <span class="log-status ${/fail|error/i.test(String(r.status || '')) ? 'err' : ''}">${esc(r.status || '')}</span>
            <span class="log-time">${esc(fmtTime(r.started_at || r.created_at))}</span>
            ${r.error ? `<span class="log-error">${esc(r.error)}</span>` : ''}
          </div>`).join('')}</div>`
        : '<p class="set-note">暂无扫描记录。</p>'}
    </section>`;
  const refresh = () => { if (alive()) pageAdminLibraries(alive); };
  const byId = new Map(libs.map((l) => [String(l.id), l]));
  $('#lib-create-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const name = $('#lc-name').value.trim();
    const root = $('#lc-root').value.trim();
    if (!name || !root) { toast('请填写名称与根路径', true); return; }
    const btn = $('button[type="submit"]', e.target);
    btn.disabled = true;
    try {
      await apiPost('/api/libraries', { name, type: $('#lc-type').value, root });
      toast('媒体库已创建，扫描已启动');
      await loadSidebarLibraries();
      refresh();
    } catch (ex) { toast(`建库失败：${ex.message}`, true); btn.disabled = false; }
  });
  $$('[data-lib-save]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const card = btn.closest('[data-lib]');
    const lib = byId.get(String(btn.dataset.libSave));
    const name = $('.admin-lib-name', card).value.trim();
    if (!name) { toast('名称不能为空', true); return; }
    btn.disabled = true;
    try {
      await apiPut(`/api/libraries/${encodeURIComponent(lib.id)}`, {
        name,
        type: $('.admin-lib-type', card).value,
        home_hidden: !!lib.home_hidden,
        sort_order: Number(lib.sort_order) || 0,
      });
      toast('已保存');
      await loadSidebarLibraries();
      refresh();
    } catch (ex) { toast(`保存失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-lib-hidden]', view).forEach((input) => input.addEventListener('change', async () => {
    const lib = byId.get(String(input.dataset.libHidden));
    try {
      await apiPut(`/api/libraries/${encodeURIComponent(lib.id)}`, {
        name: lib.name, type: lib.type,
        home_hidden: input.checked,
        sort_order: Number(lib.sort_order) || 0,
      });
      lib.home_hidden = input.checked;
      toast(input.checked ? '已从首页隐藏' : '已在首页显示');
    } catch (ex) {
      input.checked = !input.checked;
      toast(`保存失败：${ex.message}`, true);
    }
  }));
  const swapLib = async (id, dir) => {
    const lib = byId.get(String(id));
    const idx = libs.indexOf(lib);
    const other = libs[idx + dir];
    if (!lib || !other) return;
    try {
      const a = Number(lib.sort_order) || 0, b = Number(other.sort_order) || 0;
      await apiPut(`/api/libraries/${encodeURIComponent(lib.id)}`, {
        name: lib.name, type: lib.type, home_hidden: !!lib.home_hidden,
        sort_order: a === b ? idx + dir : b,
      });
      await apiPut(`/api/libraries/${encodeURIComponent(other.id)}`, {
        name: other.name, type: other.type, home_hidden: !!other.home_hidden,
        sort_order: a === b ? idx : a,
      });
      await loadSidebarLibraries();
      refresh();
    } catch (ex) { toast(`排序失败：${ex.message}`, true); }
  };
  $$('[data-lib-up]', view).forEach((b) =>
    b.addEventListener('click', () => swapLib(b.dataset.libUp, -1)));
  $$('[data-lib-down]', view).forEach((b) =>
    b.addEventListener('click', () => swapLib(b.dataset.libDown, 1)));
  $$('[data-lib-scan]', view).forEach((btn) => btn.addEventListener('click', async () => {
    btn.disabled = true;
    try {
      await apiPost(`/api/libraries/${encodeURIComponent(btn.dataset.libScan)}/scan`,
        { async: true });
      toast('扫描已启动');
    } catch (ex) { toast(`扫描失败：${ex.message}`, true); }
    finally { btn.disabled = false; }
  }));
  $$('[data-lib-delete]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const lib = byId.get(String(btn.dataset.libDelete));
    if (!await confirmAction('删除媒体库',
      `删除「${lib.name}」？只删库与条目记录，不删磁盘文件。`, '删除')) return;
    try {
      await apiDelete(`/api/libraries/${encodeURIComponent(lib.id)}`);
      toast('媒体库已删除');
      await loadSidebarLibraries();
      refresh();
    } catch (ex) { toast(`删除失败：${ex.message}`, true); }
  }));
  $$('[data-root-form]', view).forEach((form) => form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const input = $('input', form);
    const path = input.value.trim();
    if (!path) { toast('请填写根路径', true); return; }
    try {
      await apiPost(`/api/libraries/${encodeURIComponent(form.dataset.rootForm)}/roots`,
        { path });
      toast('根路径已添加');
      refresh();
    } catch (ex) { toast(`添加失败：${ex.message}`, true); }
  }));
  $$('[data-root-delete]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const [libId, rootId] = btn.dataset.rootDelete.split(':');
    if (!await confirmAction('移除根路径', '移除后该路径下的条目会在下次扫描时清理。', '移除')) return;
    try {
      await apiDelete(`/api/libraries/${encodeURIComponent(libId)}/roots/${encodeURIComponent(rootId)}`);
      toast('根路径已移除');
      refresh();
    } catch (ex) { toast(`移除失败：${ex.message}`, true); }
  }));
}

/* ---------------- admin: settings ----------------
   B1/B2 (2026-12-26):设置只在 8220 设置中心编辑一处，
   8320 通用设置不再重复渲染主题/代理/TMDB 域名/API 令牌
   等键，只留跳 8220 的快捷入口 + 日志。 */
async function pageAdminSettings(alive) {
  document.title = '设置中心 · Tesea';
  view.innerHTML = `<div class="page-head"><h1>设置中心</h1></div>${loadingHTML()}`;
  let logs = [], logsError = '';
  try {
    logs = await apiGet('/api/logs?limit=100')
      .then((d) => (Array.isArray(d) ? d : (d && d.items) || []))
      .catch((ex) => { logsError = ex.message; return []; });
  } catch (ex) {
    if (alive()) view.innerHTML = errorHTML(ex.message);
    return;
  }
  if (!alive()) return;
  view.innerHTML = `
    <div class="page-head"><h1>设置中心</h1></div>
    <section class="set-card" style="margin-bottom:18px">
      <h2>设置中心（管理端 8220）${infoNote('外观、代理、TMDB 域名、API 令牌等全部设置已收进管理端设置中心统一编辑，本页不再重复一份。')}</h2>
      <div class="set-actions">
        <button class="btn btn-primary btn-sm" type="button" id="goto-settings">打开管理端设置中心（常规设置组）</button>
      </div>
    </section>
    <section class="set-card">
      <h2>日志</h2>
      <div class="set-actions" style="margin-bottom:12px">
        <button class="btn btn-danger btn-sm" type="button" id="clear-logs">清空日志</button>
      </div>
      ${logsError ? `<p class="set-note err">日志加载失败：${esc(logsError)}</p>`
        : logs.length ? `<div class="log-list">${logs.map((l) => `
          <div class="log-row">
            <span class="log-name">${esc(l.name || l.kind || '日志')}</span>
            ${l.kind && l.name ? `<span class="log-kind">${esc(l.kind)}</span>` : ''}
            <span class="log-status ${/fail|error/i.test(String(l.status || '')) || l.error ? 'err' : ''}">${esc(l.status || '')}</span>
            <span class="log-time">${esc(fmtTime(l.started_at || l.created_at))}</span>
            ${l.error ? `<span class="log-error">${esc(l.error)}</span>` : ''}
          </div>`).join('')}</div>`
        : '<p class="set-note">暂无日志。</p>'}
    </section>`;
  $('#goto-settings').addEventListener('click', () => {
    location.assign(endBase(8220) + 'settings?group=general');
  });
  $('#clear-logs').addEventListener('click', async () => {
    try {
      const pre = await apiPost('/api/logs/clear?dry_run=1');
      const n = (pre && pre.total) || 0;
      if (!n) { toast('没有可清空的日志'); return; }
      if (!await confirmAction('清空日志', `将删除 ${n} 条日志（今日签到记录保留）。`, '清空')) return;
      const r = await apiPost('/api/logs/clear');
      toast(`已清空 ${(r && r.total) || 0} 条日志`);
      pageAdminSettings(alive);
    } catch (ex) { toast(`清空失败：${ex.message}`, true); }
  });
}

/* ---------------- admin: users & api keys (B6) ---------------- */
async function pageAdminUsers(alive) {
  document.title = '用户与密钥 · Tesea';
  view.innerHTML = `<div class="page-head"><h1>用户与密钥</h1></div>${loadingHTML()}`;
  let users, keys, keysError = '';
  try {
    [users, keys] = await Promise.all([
      apiGet('/api/users'),
      apiGet('/api/api-keys').catch((ex) => { keysError = ex.message; return []; }),
    ]);
  } catch (ex) {
    if (alive()) view.innerHTML = errorHTML(ex.message);
    return;
  }
  if (!alive()) return;
  users = Array.isArray(users) ? users : (users && users.items) || [];
  keys = Array.isArray(keys) ? keys : (keys && keys.items) || [];
  const myId = state.me && (state.me.id != null ? state.me.id : state.me.user_id);
  const enabledField = (u) => ('enabled' in u ? 'enabled'
    : 'disabled' in u ? 'disabled'
    : 'is_active' in u ? 'is_active' : '');
  const isEnabled = (u) => {
    const f = enabledField(u);
    if (!f) return true;
    return f === 'disabled' ? !u.disabled : !!u[f];
  };
  view.innerHTML = `
    <div class="page-head"><h1>用户与密钥</h1></div>
    <section class="set-card" style="margin-bottom:18px">
      <h2>用户</h2>
      ${users.length ? `<div class="admin-rows">${users.map((u) => {
        const self = myId != null && String(u.id) === String(myId);
        const field = enabledField(u);
        return `<div class="admin-row">
          <div class="admin-row-main">
            <span class="admin-row-name">${esc(u.username)}${self ? '（我）' : ''}</span>
            <span class="rule-meta"><span>${u.is_admin ? '管理员' : '普通用户'}</span>
              ${field && !isEnabled(u) ? '<span class="rule-off-tag">已停用</span>' : ''}
              ${u.created_at ? `<span>创建 ${esc(fmtTime(u.created_at))}</span>` : ''}</span>
          </div>
          <div class="rule-actions">
            <button type="button" class="btn btn-sm" data-user-admin="${esc(u.id)}"
              ${self ? 'disabled' : ''}>${u.is_admin ? '取消管理员' : '设为管理员'}</button>
            ${field ? `<button type="button" class="btn btn-sm" data-user-enabled="${esc(u.id)}"
              ${self ? 'disabled' : ''}>${isEnabled(u) ? '停用' : '启用'}</button>` : ''}
            <button type="button" class="btn btn-sm" data-user-password="${esc(u.id)}">重置密码</button>
            <button type="button" class="btn btn-sm btn-danger-ghost" data-user-delete="${esc(u.id)}"
              ${self ? 'disabled' : ''}>删除</button>
          </div>
        </div>`;
      }).join('')}</div>` : '<p class="set-note">暂无用户。</p>'}
      <form id="user-create-form" class="form-3col" style="margin-top:16px">
        <label class="field set-field"><span>新用户名</span>
          <input class="txt" id="uc-name" type="text" required maxlength="64" autocomplete="off"></label>
        <label class="field set-field"><span>密码（至少 8 位）</span>
          <input class="txt" id="uc-password" type="password" required minlength="8" autocomplete="new-password"></label>
        <div class="toggle-row"><span>设为管理员</span>
          ${switchHTML(false, 'id="uc-admin"', '设为管理员')}</div>
        <div class="set-actions"><button class="btn btn-primary btn-sm" type="submit">新建用户</button></div>
      </form>
    </section>
    <section class="set-card">
      <h2>API 密钥${infoNote('给第三方 Emby 客户端用。只读密钥只能查看/播放；过期自动失效。')}</h2>
      <p class="set-note" style="margin:0 0 14px">明文只在创建时显示一次，请立即复制保存。</p>
      ${keysError ? `<p class="set-note err">密钥加载失败：${esc(keysError)}</p>`
        : keys.length ? `<div class="admin-rows">${keys.map((k) => {
          const expired = k.expires_at && Date.parse(k.expires_at) < Date.now();
          return `<div class="admin-row">
            <div class="admin-row-main">
              <span class="admin-row-name">${esc(k.app_name || 'API 密钥')}</span>
              <span class="rule-meta">
                <span>${k.scope === 'read' ? '只读权限' : '全部权限'}</span>
                <span>${k.expires_at ? `${expired ? '已过期' : '至'} ${esc(fmtTime(k.expires_at))}` : '永不过期'}</span>
                ${k.created_at ? `<span>创建 ${esc(fmtTime(k.created_at))}</span>` : ''}
                <span>最近使用 ${esc(k.last_used_at ? fmtTime(k.last_used_at) : '从未使用')}</span>
              </span>
            </div>
            <div class="rule-actions">
              <button type="button" class="btn btn-sm btn-danger-ghost" data-key-delete="${esc(k.id)}">删除</button>
            </div>
          </div>`;
        }).join('')}</div>` : '<p class="set-note">暂无 API 密钥。</p>'}
      <div id="key-token-box" hidden></div>
      <form id="key-create-form" class="form-3col" style="margin-top:16px">
        <label class="field set-field"><span>应用名称</span>
          <input class="txt" id="kc-app" type="text" required maxlength="64"
            placeholder="如 Infuse / SenPlayer" autocomplete="off"></label>
        <label class="field set-field"><span>权限</span>
          <select class="txt" id="kc-scope">
            <option value="read" selected>只读（只能查看/播放）</option>
            <option value="full">全部（可修改）</option>
          </select></label>
        <label class="field set-field"><span>有效期</span>
          <select class="txt" id="kc-days">
            <option value="30">30 天</option>
            <option value="90">90 天</option>
            <option value="365" selected>365 天</option>
            <option value="0">永不过期</option>
          </select></label>
        <div class="set-actions"><button class="btn btn-primary btn-sm" type="submit">新建 API 密钥</button></div>
      </form>
    </section>`;
  const refresh = () => { if (alive()) pageAdminUsers(alive); };
  const byUser = new Map(users.map((u) => [String(u.id), u]));
  $$('[data-user-admin]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const u = byUser.get(String(btn.dataset.userAdmin));
    btn.disabled = true;
    try {
      await apiPut(`/api/users/${encodeURIComponent(u.id)}`, { is_admin: !u.is_admin });
      toast(u.is_admin ? '已取消管理员' : '已设为管理员');
      refresh();
    } catch (ex) { toast(`操作失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-user-enabled]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const u = byUser.get(String(btn.dataset.userEnabled));
    const field = enabledField(u);
    const next = !isEnabled(u);
    btn.disabled = true;
    try {
      const body = {};
      body[field] = field === 'disabled' ? !next : next;
      await apiPut(`/api/users/${encodeURIComponent(u.id)}`, body);
      toast(next ? '用户已启用' : '用户已停用');
      refresh();
    } catch (ex) { toast(`操作失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-user-password]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const u = byUser.get(String(btn.dataset.userPassword));
    const pw = await promptAction('重置密码', `为「${u.username}」设置新密码（至少 8 位）`, 'password');
    if (pw == null) return;
    if (pw.length < 8) { toast('密码至少 8 位', true); return; }
    try {
      await apiPut(`/api/users/${encodeURIComponent(u.id)}`, { password: pw });
      toast('密码已重置，该用户其他会话已退出');
    } catch (ex) { toast(`重置失败：${ex.message}`, true); }
  }));
  $$('[data-user-delete]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const u = byUser.get(String(btn.dataset.userDelete));
    if (!await confirmAction('删除用户', `删除用户「${u.username}」？其会话与 API 密钥一并失效。`, '删除')) return;
    try {
      await apiDelete(`/api/users/${encodeURIComponent(u.id)}`);
      toast('用户已删除');
      refresh();
    } catch (ex) { toast(`删除失败：${ex.message}`, true); }
  }));
  $('#user-create-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const username = $('#uc-name').value.trim();
    const password = $('#uc-password').value;
    if (!username) { toast('请填写用户名', true); return; }
    if (password.length < 8) { toast('密码至少 8 位', true); return; }
    const btn = $('button[type="submit"]', e.target);
    btn.disabled = true;
    try {
      await apiPost('/api/users', {
        username, password, is_admin: $('#uc-admin').checked,
      });
      toast('用户已创建');
      refresh();
    } catch (ex) { toast(`创建失败：${ex.message}`, true); btn.disabled = false; }
  });
  $$('[data-key-delete]', view).forEach((btn) => btn.addEventListener('click', async () => {
    if (!await confirmAction('删除 API 密钥', '删除后使用它的客户端立即失效。', '删除')) return;
    try {
      await apiDelete(`/api/api-keys/${encodeURIComponent(btn.dataset.keyDelete)}`);
      toast('API 密钥已删除');
      refresh();
    } catch (ex) { toast(`删除失败：${ex.message}`, true); }
  }));
  $('#key-create-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const app = $('#kc-app').value.trim();
    if (!app) { toast('请填写应用名称', true); return; }
    const scope = $('#kc-scope').value;
    const days = Number($('#kc-days').value);
    if (!await confirmAction('危险开关确认',
      `新建${scope === 'read' ? '只读' : '全部权限'} API 密钥「${app}」（${days ? days + ' 天' : '永不过期'}）？持有密钥的客户端可${scope === 'read' ? '查看/播放' : '查看、播放并修改'}，明文只显示一次。`,
      '确认新建')) return;
    const btn = $('button[type="submit"]', e.target);
    btn.disabled = true;
    try {
      const r = await apiPost('/api/api-keys', {
        app_name: app,
        scope, expires_days: days,
      });
      toast('API 密钥已创建');
      if (r && r.token) {
        const box = $('#key-token-box');
        box.hidden = false;
        box.innerHTML = `<p class="set-note">新密钥只显示一次，请立即复制保存：</p>
          <div class="token-row">
            <input class="txt" type="text" readonly value="${esc(r.token)}" aria-label="新 API 密钥">
            <button type="button" class="btn btn-sm" id="key-copy">复制</button>
            <button type="button" class="btn btn-sm" id="key-token-close">关闭</button>
          </div>`;
        $('#key-copy', box).addEventListener('click', async () => {
          try {
            await navigator.clipboard.writeText(r.token);
            toast('已复制');
          } catch (ex) {
            $('input', box).select();
            toast('复制失败，请手动复制', true);
          }
        });
        $('#key-token-close', box).addEventListener('click', () => refresh());
        btn.disabled = false;
      } else refresh();
    } catch (ex) { toast(`创建失败：${ex.message}`, true); btn.disabled = false; }
  });
}

/* ---------------- boot ---------------- */
(async function boot() {
  try {
    const st = await apiGet('/api/auth/status');
    if (st && st.setup_required) showAuth(true);
    else if (st && st.authenticated) await enterApp();
    else showAuth(false);
  } catch (ex) {
    showAuth(false);
    const err = $('#auth-error');
    err.textContent = '无法连接服务器，请稍后刷新重试';
    err.hidden = false;
  }
})();
