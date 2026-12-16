'use strict';
/* Tesea SPA — vanilla JS, hash routing, cookie auth. */
const $ = (s, r) => (r || document).querySelector(s);
const $$ = (s, r) => Array.from((r || document).querySelectorAll(s));
const view = $('#view');
const TICKS = 1e7;

const state = {
  me: null, libraries: [], setupRequired: false, scanEnabled: true,
  routeSeq: 0, heroTimer: null, observer: null,
  items: new Map(), // id -> last seen item (favorite sync)
};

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
};
const icon = (n) => ICONS[n] || '';

/* ---------------- helpers ---------------- */
function esc(v) {
  return String(v == null ? '' : v)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}
const TYPE_LABEL = { movie: '电影', series: '剧集', season: '季', episode: '单集', video: '视频', folder: '文件夹' };
const typeLabel = (t) => TYPE_LABEL[t] || t || '';
const isPlayable = (it) => it && (it.type === 'movie' || it.type === 'episode' || it.type === 'video');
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
  if (it.type === 'season') return Number(it.child_count) || 0;
  return 0;
}
function epBadgeHTML(it, cls) {
  const n = epCount(it);
  if (!n) return '';
  // 未看/总 when the user has watched some: the player badge
  // shows unplayed, so the web card must not silently show
  // only the total.
  // unplayed_count is omitempty: absent with a positive total
  // means 0 unplayed (all watched), not unknown — the badge
  // previously fell back to the total and read as unwatched.
  const unplayed = it.unplayed_count == null ? 0 : Number(it.unplayed_count);
  if ((it.type === 'series' || it.type === 'season') &&
      Number.isFinite(unplayed) && unplayed < n) {
    return `<span class="badge badge-ep ${cls || 'badge-tl'}" title="未看 ${unplayed} / 已入库 ${n} 集">${unplayed}/${n}集</span>`;
  }
  return `<span class="badge badge-ep ${cls || 'badge-tl'}" title="已入库 ${n} 集">${n}集</span>`;
}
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
/* Thumb with letter placeholder behind; broken image removes itself. */
function thumbHTML(url, name, cls) {
  const letter = esc((String(name || 'T').trim()[0] || 'T'));
  const img = url ? `<img src="${esc(url)}" alt="" loading="lazy" onerror="this.remove()">` : '';
  return `<div class="thumb ${cls || ''}"><span class="ph">${letter}</span>${img}</div>`;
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
function loadingHTML() { return '<div class="state"><div class="spinner"></div><p>加载中…</p></div>'; }
function emptyHTML(title, sub) {
  return `<div class="state"><div class="state-icon">${icon('film')}</div><h2>${esc(title)}</h2><p>${esc(sub || '')}</p></div>`;
}
function errorHTML(msg) {
  return `<div class="state"><div class="state-icon">${icon('refresh')}</div><h2>加载失败</h2><p>${esc(msg || '请检查网络后重试')}</p>
    <button class="btn btn-primary" data-action="retry">重试</button></div>`;
}

/* ---------------- API ---------------- */
async function api(path, opts) {
  const o = Object.assign({ credentials: 'same-origin', headers: {} }, opts || {});
  if (o.body != null && typeof o.body !== 'string') {
    o.headers['Content-Type'] = 'application/json';
    o.body = JSON.stringify(o.body);
  }
  const res = await fetch(path, o);
  if (res.status === 401 && !path.startsWith('/api/auth/')) {
    showAuth(false);
    throw new Error('登录已过期，请重新登录');
  }
  let data = null;
  const text = await res.text();
  if (text) { try { data = JSON.parse(text); } catch (e) { data = null; } }
  if (!res.ok) {
    const err = new Error((data && (data.error || data.message)) || `请求失败（${res.status}）`);
    err.status = res.status;
    throw err;
  }
  return data;
}
const apiGet = (p) => api(p);
const apiPost = (p, body) => api(p, { method: 'POST', body: body == null ? {} : body });
const apiPut = (p, body) => api(p, { method: 'PUT', body: body == null ? {} : body });
const apiDelete = (p) => api(p, { method: 'DELETE' });
/* Local MM-DD HH:MM:SS (never raw ISO). */
function fmtTime(v) {
  if (!v) return '';
  const d = new Date(v);
  if (Number.isNaN(d.getTime())) return '';
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}
/* Confirm / prompt modal. Resolves null on cancel, '' (or the input
   value when opts.input is set) on confirm. */
function openModal(opts) {
  const o = opts || {};
  const wrap = $('#modal-wrap');
  $('#modal-title').textContent = o.title || '确认';
  $('#modal-body').textContent = o.body || '';
  const inputWrap = $('#modal-input-wrap'), input = $('#modal-input');
  inputWrap.hidden = !o.input;
  if (o.input) {
    $('#modal-input-label').textContent = o.input.label || '';
    input.type = o.input.type || 'text';
    input.placeholder = o.input.placeholder || '';
    input.value = '';
    input.autocomplete = o.input.type === 'password' ? 'new-password' : 'off';
  }
  const okBtn = $('#modal-ok'), cancelBtn = $('#modal-cancel');
  okBtn.textContent = o.confirmText || '确认';
  okBtn.className = 'btn ' + (o.danger ? 'btn-danger' : 'btn-primary');
  wrap.hidden = false;
  setTimeout(() => (o.input ? input : okBtn).focus(), 30);
  return new Promise((resolve) => {
    const done = (v) => {
      wrap.hidden = true;
      okBtn.onclick = cancelBtn.onclick = wrap.onclick = null;
      document.removeEventListener('keydown', onKey, true);
      resolve(v);
    };
    const confirm = () => {
      if (o.input && !input.value.trim()) { input.focus(); return; }
      done(o.input ? input.value : '');
    };
    const onKey = (e) => {
      if (e.key === 'Escape') { e.preventDefault(); done(null); }
      else if (e.key === 'Enter' && o.input && document.activeElement === input) {
        e.preventDefault(); confirm();
      }
    };
    okBtn.onclick = confirm;
    cancelBtn.onclick = () => done(null);
    wrap.onclick = (e) => { if (e.target === wrap) done(null); };
    document.addEventListener('keydown', onKey, true);
  });
}
const confirmModal = (title, body, confirmText, danger) =>
  openModal({ title, body, confirmText, danger }).then((v) => v != null);

/* ---------------- auth ---------------- */
function showAuth(setup) {
  state.setupRequired = !!setup;
  $('#app').hidden = true;
  $('#auth-view').hidden = false;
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
  $('#auth-view').hidden = true;
  $('#app').hidden = false;
  $('#side-username').textContent = me.username || '';
  $('#side-avatar').textContent = (String(me.username || 'T').trim()[0] || 'T');
  await loadSidebarLibraries();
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
    else await apiPost('/api/auth/login', { username, password, remember: $('#auth-remember').checked });
    $('#auth-password').value = ''; $('#auth-confirm').value = '';
    await enterApp();
  } catch (ex) { fail(ex.message || '操作失败，请重试'); }
  finally { btn.disabled = false; }
});
/* Tesea 管理 jump: same host, port 8220, one-time SSO token so no
   second login; plain link fallback (middle-click / SSO off). */
(() => {
  const a = $('#tesea-link');
  if (!a) return;
  const base = `${location.protocol}//${location.hostname}:8220`;
  a.href = base + '/';
  /* Same-page navigation: in-app webviews (Feiniu app) silently
     swallow window.open('_blank'), which made the entry look dead
     (same fix as Tesea's media-library entry). */
  a.addEventListener('click', async (e) => {
    if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    if (a.dataset.busy) return; a.dataset.busy = '1';
    const label = a.querySelector('span:last-child');
    if (label) label.textContent = '打开中…';
    let url = base + '/';
    try {
      const r = await Promise.race([
        apiPost('/api/auth/sso-token', {}),
        new Promise((_, rej) => setTimeout(() => rej(new Error('timeout')), 3000))]);
      if (r && r.token) url = `${base}/sso?token=${encodeURIComponent(r.token)}`;
    } catch (_) { /* SSO not configured/slow: plain link */ }
    location.assign(url);
  });
})();
$('#logout-btn').addEventListener('click', async () => {
  try { await apiPost('/api/auth/logout', {}); } catch (e) { /* cookie may already be gone */ }
  state.me = null; state.libraries = []; state.items.clear();
  closeSidebar(); showAuth(false);
});

/* ---------------- sidebar ---------------- */
async function loadSidebarLibraries() {
  try {
    const libs = await apiGet('/api/libraries');
    state.libraries = Array.isArray(libs) ? libs : [];
  } catch (e) { state.libraries = []; }
  renderSidebarLibraries();
}
function renderSidebarLibraries() {
  const box = $('#side-libs');
  if (!state.libraries.length) {
    box.innerHTML = '<div class="side-link" style="cursor:default"><span>暂无媒体库</span></div>';
    return;
  }
  box.innerHTML = state.libraries.map((lib) => `
    <a class="side-link" data-nav="library-${esc(lib.id)}" href="#/library/${esc(lib.id)}">
      ${lib.type === 'tvshows' || lib.type === 'series' || lib.type === 'tv' ? icon('tv') : icon('film')}
      <span>${esc(lib.name)}</span>
      <span class="side-count">${esc(lib.item_count != null ? lib.item_count : 0)}</span>
    </a>`).join('');
  markActiveNav();
}
function markActiveNav() {
  const r = parseRoute();
  const key = r.name === 'library' ? `library-${r.id}`
    : r.name === 'collection' ? 'collections'
    : r.name === 'item' || r.name === 'search' || r.name === 'person' ? '' : r.name;
  $$('[data-nav]').forEach((a) => a.classList.toggle('active', a.dataset.nav === key));
}
function setSidebar(open) {
  $('#sidebar').classList.toggle('open', open);
  $('#scrim').hidden = !open;
  $('#menu-btn').setAttribute('aria-expanded', open ? 'true' : 'false');
  document.body.style.overflow = open ? 'hidden' : '';
}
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

/* Sync mode (scan off): hide every scan entry; media arrives via
   Tesea sync, so a scan button only ever errors. */
function applyScanVisibility() {
  const btn = $('#scan-all');
  if (btn) btn.hidden = !state.scanEnabled;
}
/* scan: async so the request does not block for the whole scan.
   quiet suppresses the per-library toast (scan-all merges them). */
async function scanLibrary(lib, btn, quiet) {
  if (btn) { btn.disabled = true; btn.dataset.label = btn.innerHTML; btn.innerHTML = `${icon('refresh')}扫描中…`; }
  try {
    await apiPost(`/api/libraries/${encodeURIComponent(lib.id)}/scan`, { async: true });
    if (!quiet) toast(`已开始扫描「${lib.name}」`);
    setTimeout(loadSidebarLibraries, 6000);
    return true;
  } catch (ex) {
    if (!quiet) toast(`扫描「${lib.name}」失败：${ex.message}`, true);
    scanLibrary.lastError = ex.message;
    return false;
  }
  finally { if (btn) { btn.disabled = false; btn.innerHTML = btn.dataset.label; } }
}
/* One merged toast for the whole batch; a disabled-scan error
   stops the loop instead of failing every library in turn. */
async function scanAllLibraries() {
  if (!state.scanEnabled) { toast('本机扫描已关闭（同步模式，媒体由 Tesea 扫描后同步）', true); return 0; }
  if (!state.libraries.length) { toast('暂无媒体库可扫描', true); return 0; }
  let ok = 0; const failed = [];
  for (const lib of state.libraries) {
    if (await scanLibrary(lib, null, true)) ok++;
    else {
      failed.push(lib.name);
      if (/本机扫描已关闭/.test(scanLibrary.lastError || '')) {
        state.scanEnabled = false; applyScanVisibility();
        toast('本机扫描已关闭（同步模式，媒体由 Tesea 扫描后同步）', true);
        return ok;
      }
    }
  }
  if (ok) toast(`已开始扫描 ${ok} 个媒体库`);
  if (failed.length) toast(`扫描失败：${failed.join('、')}`, true);
  return ok;
}
$('#scan-all').addEventListener('click', async (e) => {
  const btn = e.currentTarget;
  btn.disabled = true;
  await scanAllLibraries();
  btn.disabled = false;
});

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
async function runSearchDrop(q) {
  const seq = ++searchSeq;
  searchDrop.hidden = false;
  searchDrop.innerHTML = '<div class="search-empty">搜索中…</div>';
  try {
    const data = await apiGet(`/api/search?q=${encodeURIComponent(q)}`);
    if (seq !== searchSeq) return;
    searchResults = remember((data && data.items) || []).slice(0, 8);
    searchSel = -1;
    if (!searchResults.length) {
      searchDrop.innerHTML = `<div class="search-empty">没有找到「${esc(q)}」</div>`;
      return;
    }
    searchDrop.innerHTML = searchResults.map((it, i) => `
      <div class="search-row" data-id="${esc(it.id)}">
        ${thumbHTML(it.poster_url, it.name)}
        <div class="search-row-main">
          <div class="search-row-name">${esc(it.name)}</div>
          <div class="search-row-meta">${esc([it.year || '', typeLabel(it.type), epLabel(it)].filter(Boolean).join(' · '))}</div>
        </div>${ratingHTML(it)}
      </div>`).join('') +
      `<button class="search-all" type="button">查看全部结果</button>`;
    $$('.search-row', searchDrop).forEach((row) => row.addEventListener('click', () => {
      closeSearch(); location.hash = `#/item/${row.dataset.id}`;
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
      closeSearch(); location.hash = `#/item/${searchResults[searchSel].id}`;
    } else goSearchPage(q);
  } else if (e.key === 'Escape') { closeSearch(); searchInput.blur(); }
  else if ((e.key === 'ArrowDown' || e.key === 'ArrowUp') && !searchDrop.hidden && searchResults.length) {
    e.preventDefault();
    searchSel = e.key === 'ArrowDown'
      ? Math.min(searchResults.length - 1, searchSel + 1)
      : Math.max(-1, searchSel - 1);
    $$('.search-row', searchDrop).forEach((r, i) => r.classList.toggle('sel', i === searchSel));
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
  const meta = [it.year || '', typeLabel(it.type)].filter(Boolean).join(' · ');
  return `<article class="card ${o.cls || ''}" data-item="${esc(it.id)}" tabindex="0" role="link" aria-label="${esc(it.name)}">
    <div class="thumb"><span class="ph">${esc((String(it.name || 'T').trim()[0] || 'T'))}</span>
      ${o.wide && it.backdrop_url ? `<img src="${esc(it.backdrop_url)}" alt="" loading="lazy" onerror="this.remove()">`
        : it.poster_url ? `<img src="${esc(it.poster_url)}" alt="" loading="lazy" onerror="this.remove()">` : ''}
      ${epLabel(it) ? `<span class="badge badge-tl">${esc(epLabel(it))}</span>` : epBadgeHTML(it)}
      ${it.played ? `<span class="badge badge-tr badge-check">${icon('check')}已看</span>`
        : it.favorite ? `<span class="badge badge-tr">${icon('heart')}</span>` : ''}
      <span class="play-hover"><span>${icon('play')}</span></span>
      <div class="card-overlay">
        <div class="card-name">${esc(it.series_name && it.type === 'episode' ? it.series_name : it.name)}</div>
        <div class="card-meta">${ratingHTML(it)}<span>${esc(o.sub != null ? o.sub
          : it.series_name && it.type === 'episode'
            ? [epLabel(it), it.name].filter(Boolean).join(' · ') : meta)}</span></div>
      </div>
      ${pct ? `<span class="progress"><i style="width:${pct}%"></i></span>` : ''}
    </div>
  </article>`;
}
function sectionHTML(title, inner, moreHref) {
  if (!inner) return '';
  return `<section class="section"><div class="section-head"><h2>${esc(title)}</h2><span class="section-line"></span>
    ${moreHref ? `<a class="more" href="${esc(moreHref)}">查看全部 →</a>` : ''}</div>${inner}</section>`;
}
view.addEventListener('click', (e) => {
  if (e.target.closest('[data-action="retry"]')) { route(); return; }
  const card = e.target.closest('[data-item]');
  if (card && !e.target.closest('button,a')) location.hash = `#/item/${card.dataset.item}`;
});
view.addEventListener('keydown', (e) => {
  const card = e.target.closest && e.target.closest('[data-item]');
  if (card && (e.key === 'Enter' || e.key === ' ')) {
    e.preventDefault(); location.hash = `#/item/${card.dataset.item}`;
  }
});

/* ---------------- router ---------------- */
function parseRoute() {
  const raw = location.hash.replace(/^#/, '') || '/';
  const [path, qs] = raw.split('?');
  const parts = path.split('/').filter(Boolean);
  const query = new URLSearchParams(qs || '');
  if (!parts.length) return { name: 'home', query };
  if (parts[0] === 'library' && parts[1]) return { name: 'library', id: parts[1], query };
  if (parts[0] === 'item' && parts[1]) return { name: 'item', id: parts[1], query };
  if (parts[0] === 'collection' && parts[1]) return { name: 'collection', id: parts[1], query };
  if (parts[0] === 'person' && parts[1]) return { name: 'person', id: parts[1], query };
  if (['favorites', 'collections', 'search', 'settings'].includes(parts[0])) {
    return { name: parts[0], query };
  }
  return { name: 'home', query };
}
function stopRouteEffects() {
  if (state.heroTimer) { clearTimeout(state.heroTimer); state.heroTimer = null; }
  if (state.observer) { state.observer.disconnect(); state.observer = null; }
}
async function route() {
  if ($('#app').hidden) return;
  const seq = ++state.routeSeq;
  stopRouteEffects(); closeSidebar(); closeSearch();
  document.title = 'Tesea';
  document.body.dataset.route = parseRoute().name;
  markActiveNav();
  window.scrollTo(0, 0);
  const r = parseRoute();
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
    else if (r.name === 'settings') await pageSettings(alive);
  } catch (ex) {
    if (alive() && !$('#app').hidden) view.innerHTML = errorHTML(ex.message);
  }
}
window.addEventListener('hashchange', route);

/* ---------------- home ---------------- */
async function pageHome(alive) {
  view.innerHTML = loadingHTML();
  const [data, colsData] = await Promise.all([
    apiGet('/api/home'),
    apiGet('/api/collections').catch(() => null),
  ]);
  if (!alive()) return;
  const cols = (Array.isArray(colsData) ? colsData : (colsData && colsData.collections) || []).slice(0, 14);
  const libs = data.libraries || [], hero = remember(data.hero || []),
    resume = remember(data.resume || []), recent = remember(data.recent || []),
    favorites = remember(data.favorites || []);
  if (libs.length) { state.libraries = libs; renderSidebarLibraries(); }
  if (typeof data.scan_enabled === 'boolean') { state.scanEnabled = data.scan_enabled; applyScanVisibility(); }
  if (!libs.length && !recent.length && !hero.length) {
    view.innerHTML = emptyHTML('媒体库还是空的', '在设置中确认媒体库目录后，扫描媒体库即可开始。') +
      '<div style="text-align:center"><a class="btn btn-primary" href="#/settings">前往设置</a></div>';
    return;
  }
  let html = '';
  if (hero.length) {
    html += `<div class="hero" id="hero">${hero.map((it, i) => `
      <div class="hero-slide ${i === 0 ? 'on' : ''}">
        ${thumbHTML(it.backdrop_url || it.poster_url, it.name)}
        <div class="hero-shade"></div>
        ${hero.length > 1 ? `<div class="hero-count">${String(i + 1).padStart(2, '0')} / ${String(hero.length).padStart(2, '0')}</div>` : ''}
        <div class="hero-body">
          <div class="hero-kicker">精选推荐 · ${esc(typeLabel(it.type) || '推荐')}</div>
          <h1 class="hero-title">${esc(it.name)}</h1>
          <div class="hero-meta">${ratingHTML(it)}
            ${it.year ? `<span>${esc(it.year)}</span>` : ''}
            ${it.episode_count ? `<span>${esc(it.episode_count)} 集</span>` : ''}
            ${runtimeText(it.runtime_ticks) ? `<span>${esc(runtimeText(it.runtime_ticks))}</span>` : ''}
            ${(it.genres || []).slice(0, 3).map((g) => `<span class="chip">${esc(g)}</span>`).join('')}
          </div>
          ${it.overview ? `<p class="hero-overview">${esc(it.overview)}</p>` : ''}
          <div class="hero-actions">
            <button class="btn btn-primary" data-hero-play="${esc(it.id)}">${icon('play')}立即播放</button>
            <a class="btn btn-ghost" href="#/item/${esc(it.id)}">查看详情</a>
          </div>
        </div>
        ${it.poster_url ? `<div class="hero-poster-wrap">${thumbHTML(it.poster_url, it.name, 'hero-poster')}${epBadgeHTML(it)}</div>` : ''}
      </div>`).join('')}
      ${hero.length > 1 ? `<div class="hero-dots">${hero.map((_, i) =>
        `<button class="hero-dot ${i === 0 ? 'on' : ''}" data-dot="${i}" aria-label="第 ${i + 1} 张"></button>`).join('')}</div>` : ''}
    </div>`;
  }
  let shelves = '';
  if (resume.length) {
    shelves += sectionHTML('继续观看',
      `<div class="row-scroll wide">${resume.map((it) => cardHTML(it, { wide: true, cls: 'resume-card' })).join('')}</div>`);
  }
  if (libs.length) {
    shelves += sectionHTML('我的媒体库', `<div class="lib-grid" id="lib-row">${libs.map((lib, li) => {
      const covers = (lib.covers && lib.covers.length ? lib.covers : (lib.cover_url ? [lib.cover_url] : [])).slice(0, 4);
      const cls = covers.length <= 1 ? 'single' : covers.length === 2 ? 'pair' : '';
      const tiles = covers.length
        ? covers.map((u) => thumbHTML(u, lib.name)).join('')
        : thumbHTML('', lib.name);
      return `<article class="lib-card" data-lib="${esc(lib.id)}" tabindex="0" role="link" aria-label="${esc(lib.name)}">
        <div class="lib-covers ${cls}">${tiles}</div><div class="lib-shade"></div>
        <span class="lib-index">${String(li + 1).padStart(2, '0')}</span>
        <div class="lib-body"><div style="flex:1;min-width:0">
          <div class="lib-name">${esc(lib.name)}</div>
          <div class="lib-type">${esc(lib.type || '媒体库')}</div></div>
          <span class="count-badge">${esc(lib.item_count != null ? lib.item_count : 0)}</span>
        </div></article>`;
    }).join('')}</div>`);
  }
  if (recent.length) {
    shelves += sectionHTML('最近添加',
      `<div class="row-scroll">${recent.map((it) => cardHTML(it)).join('')}</div>`);
  }
  if (cols.length) {
    shelves += sectionHTML('系列合集',
      `<div class="row-scroll">${cols.map((c) => collectionCardHTML(c)).join('')}</div>`, '#/collections');
  }
  if (favorites.length) {
    shelves += sectionHTML('我的收藏',
      `<div class="row-scroll">${favorites.map((it) => cardHTML(it)).join('')}</div>`, '#/favorites');
  }
  html += shelves ? `<div class="home-body">${shelves}</div>` : '';
  view.innerHTML = html;
  bindCollectionCards(view);
  setupLibRow();
  $$('[data-lib]', view).forEach((el) => {
    const go = () => { location.hash = `#/library/${el.dataset.lib}`; };
    el.addEventListener('click', go);
    el.addEventListener('keydown', (e) => { if (e.key === 'Enter') go(); });
  });
  $$('[data-hero-play]', view).forEach((btn) => btn.addEventListener('click', () => {
    const it = state.items.get(String(btn.dataset.heroPlay));
    if (it) playItem(it);
  }));
  setupHero(hero.length);
}
// Library cards swipe left to reveal more (native overflow scroll +
// snap). A swipe must not also open the library under the finger,
// and desktop wheel over the row scrolls it sideways.
function setupLibRow() {
  const row = $('#lib-row');
  if (!row) return;
  let startX = 0, startScroll = 0, swiped = false;
  row.addEventListener('touchstart', (e) => {
    startX = e.touches[0].clientX;
    startScroll = row.scrollLeft;
    swiped = false;
  }, { passive: true });
  row.addEventListener('touchmove', (e) => {
    if (Math.abs(e.touches[0].clientX - startX) > 10 ||
        Math.abs(row.scrollLeft - startScroll) > 4) swiped = true;
  }, { passive: true });
  row.addEventListener('click', (e) => {
    if (swiped) { e.preventDefault(); e.stopPropagation(); swiped = false; }
  }, true);
  row.addEventListener('wheel', (e) => {
    if (Math.abs(e.deltaY) <= Math.abs(e.deltaX)) return;
    const max = row.scrollWidth - row.clientWidth;
    if ((e.deltaY > 0 && row.scrollLeft < max) || (e.deltaY < 0 && row.scrollLeft > 0)) {
      e.preventDefault();
      row.scrollLeft += e.deltaY;
    }
  }, { passive: false });
}
function setupHero(count) {
  if (count <= 1) return;
  const heroEl = $('#hero');
  if (!heroEl) return;
  let cur = 0, hover = false, touching = false;
  const show = (i) => {
    cur = (i + count) % count;
    $$('.hero-slide', heroEl).forEach((s, j) => s.classList.toggle('on', j === cur));
    $$('.hero-dot', heroEl).forEach((d, j) => d.classList.toggle('on', j === cur));
  };
  // Auto-advance every 6s; any interaction (dot tap, swipe, hover
  // end, tab visible again) restarts the full 6s instead of firing
  // on the old schedule. Paused while hovering, touching, the tab
  // is hidden, or the player is open.
  const schedule = () => {
    if (state.heroTimer) clearTimeout(state.heroTimer);
    state.heroTimer = setTimeout(tick, 6000);
  };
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
async function pageLibrary(id, alive) {
  const lib = state.libraries.find((l) => String(l.id) === String(id));
  view.innerHTML = `
    <div class="page-head"><h1>${esc(lib ? lib.name : '媒体库')}</h1>
      <span class="sub" id="lib-total"></span><span class="spacer"></span>
      <label class="sort-wrap">排序
        <select id="lib-sort">${SORTS.map(([v, t]) =>
          `<option value="${v}">${t}</option>`).join('')}</select>
      </label>
    </div>
    <div id="lib-grid" class="grid"></div>
    <div class="sentinel" id="lib-sentinel"></div>
    <div class="load-more" id="lib-more"></div>`;
  const grid = $('#lib-grid'), more = $('#lib-more'), totalEl = $('#lib-total');
  const LIMIT = 60;
  let sort = 'added_desc', offset = 0, total = Infinity, loading = false, done = false, cursor = '';
  async function loadPage(reset) {
    if (loading || (done && !reset)) return;
    loading = true;
    if (reset) { offset = 0; cursor = ''; total = Infinity; done = false; grid.innerHTML = ''; }
    more.textContent = '加载中…';
    try {
      const data = await apiGet(`/api/media/items?library_id=${encodeURIComponent(id)}` +
        `&sort=${encodeURIComponent(sort)}&limit=${LIMIT}` +
        (cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''));
      if (!alive()) return;
      const items = remember((data && data.items) || []);
      total = data && data.total != null ? data.total : items.length;
      totalEl.textContent = `共 ${total} 项`;
      if (!items.length && offset === 0) {
        grid.outerHTML = emptyHTML('这个媒体库还是空的', '扫描媒体库后，影片会出现在这里。');
        more.textContent = ''; done = true; return;
      }
      grid.insertAdjacentHTML('beforeend', items.map((it) => cardHTML(it)).join(''));
      offset += items.length;
      cursor = (data && data.next_cursor) || '';
      done = offset >= total || items.length === 0 || !cursor;
      more.textContent = done ? (total > LIMIT ? `已显示全部 ${total} 项` : '') : '';
    } catch (ex) {
      if (alive()) { more.innerHTML = ''; view.insertAdjacentHTML('beforeend', errorHTML(ex.message)); }
      done = true;
    } finally { loading = false; }
  }
  $('#lib-sort').addEventListener('change', (e) => { sort = e.target.value; loadPage(true); });
  await loadPage(true);
  if (!alive()) return;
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
  const data = await apiGet(`/api/media/items?parent_id=${encodeURIComponent(id)}&limit=500`);
  return remember((data && data.items) || []);
}
async function pageDetail(id, alive) {
  view.innerHTML = loadingHTML();
  const it = await apiGet(`/api/media/items/${encodeURIComponent(id)}`);
  if (!alive()) return;
  remember([it]);
  document.title = `${it.name} · Tesea`;
  const meta = [ratingHTML(it),
    it.year ? `<span>${esc(it.year)}</span>` : '',
    `<span>${esc(typeLabel(it.type))}</span>`,
    runtimeText(it.runtime_ticks) ? `<span>${esc(runtimeText(it.runtime_ticks))}</span>` : '',
    epLabel(it) ? `<span>${esc(epLabel(it))}</span>` : '',
    (it.genres || []).map((g) => `<span class="chip">${esc(g)}</span>`).join(''),
  ].filter(Boolean).join('');
  view.innerHTML = `
    <a class="back-link" href="#/">${icon('back')}返回首页</a>
    <div class="detail-hero">
      ${thumbHTML(it.backdrop_url || it.poster_url, it.name, 'backdrop')}
      <div class="detail-shade"></div>
      <div class="detail-main">
        <div class="detail-poster-wrap">${thumbHTML(it.poster_url || it.backdrop_url, it.name, 'detail-poster')}${epBadgeHTML(it)}</div>
        <div class="detail-info">
          <div class="hero-kicker">${esc(typeLabel(it.type) || '详情')}${it.year ? ` · ${esc(it.year)}` : ''}</div>
          <h1>${esc(it.series_name && it.type === 'episode' ? it.series_name : it.name)}</h1>
          ${it.series_name && it.type === 'episode' ? `<div class="detail-meta"><span>${esc(it.name)}</span></div>` : ''}
          <div class="detail-meta">${meta}</div>
          ${it.overview ? `<p class="detail-overview">${esc(it.overview)}</p>` : ''}
          <div class="detail-actions">
            ${(it.type === 'series' && !it.episode_count) || (it.type === 'season' && !it.child_count)
              ? '<button class="btn btn-ghost" disabled>待入库</button>'
              : `<button class="btn btn-primary" id="detail-play">${icon('play')}${it.position_ticks ? '继续播放' : '立即播放'}</button>`}
            <button class="btn btn-ghost btn-fav ${it.favorite ? 'on' : ''}" id="detail-fav">
              ${icon('heart')}<span>${it.favorite ? '已收藏' : '收藏'}</span></button>
          </div>
        </div>
      </div>
    </div>
    <div class="detail-body">
      <div id="detail-children"></div>
      <div id="detail-people"></div>
      <div id="detail-similar"></div>
    </div>`;
  const playBtn = $('#detail-play'); if (playBtn) playBtn.addEventListener('click', () => playItem(it));
  $('#detail-fav').addEventListener('click', (e) => toggleFavorite(it, e.currentTarget));
  renderPeople(it);
  renderSimilar(it, alive);
  if (it.type === 'series' || it.type === 'season') {
    await renderChildren(it, alive);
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
  box.innerHTML = sectionHTML('演职员', `<div class="people-row">${people.map((p) => `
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
    items = remember((Array.isArray(data) ? data : (data && data.items) || []))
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
  const person = (data && data.person) || data || {};
  const items = remember((data && data.items) || person.items || [])
    .slice().sort((a, b) => (Number(b.year) || 0) - (Number(a.year) || 0));
  document.title = `${person.name || '人物'} · Tesea`;
  view.innerHTML = `
    <a class="back-link" href="#/">${icon('back')}返回首页</a>
    <div class="person-hero">
      ${thumbHTML(person.poster_url, person.name, 'person-poster')}
      <div class="person-info">
        <h1>${esc(person.name || '人物')}</h1>
        ${items.length ? `<div class="detail-meta"><span>参演作品 ${items.length} 部</span></div>` : ''}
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
  if (!children.length) { box.innerHTML = emptyHTML('暂无剧集', '扫描完成后，季与集会出现在这里。'); return; }
  const seasons = children.filter((c) => c.type === 'season')
    .sort((a, b) => (a.season_no || 0) - (b.season_no || 0));
  const episodes = children.filter((c) => c.type !== 'season')
    .sort((a, b) => (a.episode_no || 0) - (b.episode_no || 0));
  if (!seasons.length) { box.innerHTML = episodeListHTML(episodes); bindEpisodes(box); return; }
  const cache = new Map();
  box.innerHTML = `
    <div class="section-head"><h2>剧集</h2><span class="section-line"></span></div>
    <div class="season-tabs">${seasons.map((s, i) => `
      <button class="season-tab ${i === 0 ? 'on' : ''}" data-season="${esc(s.id)}">
        ${esc(s.season_no != null && s.season_no !== 0 ? `第 ${s.season_no} 季` : (s.name || '特别篇'))}${s.child_count ? ` · ${esc(s.child_count)}集` : ''}
      </button>`).join('')}</div>
    <div id="season-episodes">${loadingHTML()}</div>`;
  const epBox = $('#season-episodes');
  async function showSeason(seasonId) {
    if (!cache.has(seasonId)) {
      epBox.innerHTML = loadingHTML();
      let eps = [];
      try {
        eps = (await fetchChildren(seasonId))
          .sort((a, b) => (a.episode_no || 0) - (b.episode_no || 0));
      } catch (ex) { epBox.innerHTML = errorHTML(ex.message); return; }
      cache.set(seasonId, eps);
    }
    if (!alive()) return;
    const eps = cache.get(seasonId);
    epBox.innerHTML = eps.length ? episodeListHTML(eps) : emptyHTML('本季暂无剧集', '');
    bindEpisodes(epBox);
  }
  $$('.season-tab', box).forEach((tab) => tab.addEventListener('click', () => {
    $$('.season-tab', box).forEach((t) => t.classList.toggle('on', t === tab));
    showSeason(tab.dataset.season);
  }));
  await showSeason(String(seasons[0].id));
}
function episodeListHTML(eps) {
  return `<div class="ep-list">${eps.map((ep) => {
    const pct = progressPct(ep);
    return `<article class="ep-row" data-ep="${esc(ep.id)}" tabindex="0" role="button"
        aria-label="播放 ${esc(ep.name)}">
      <div class="thumb ep-thumb"><span class="ph">${esc((String(ep.name || 'T').trim()[0] || 'T'))}</span>
        ${ep.backdrop_url || ep.poster_url
          ? `<img src="${esc(ep.backdrop_url || ep.poster_url)}" alt="" loading="lazy" onerror="this.remove()">` : ''}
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
async function toggleFavorite(it, btn) {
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
  const data = await apiGet('/api/home');
  if (!alive()) return;
  const items = remember((data && data.favorites) || []);
  view.innerHTML = `<div class="page-head"><h1>我的收藏</h1>
      <span class="sub">${items.length ? `共 ${items.length} 项` : ''}</span></div>` +
    (items.length
      ? `<div class="grid">${items.map((it) => cardHTML(it)).join('')}</div>`
      : emptyHTML('还没有收藏', '在影片详情页点「收藏」，就会出现在这里。'));
}
/* Collection origin, tolerant of whichever field the backend sends. */
function collectionSource(c) {
  if (!c) return '';
  const raw = c.source || c.origin || c.kind || '';
  if (c.auto_generated || c.is_auto || c.auto || /auto|generated|tmdb/i.test(String(raw))) return '自动生成';
  if (/manual|user|custom/i.test(String(raw))) return '手动创建';
  return '';
}
function collectionCardHTML(c) {
  return `<article class="card col-card" data-col="${esc(c.id)}" tabindex="0" role="link" aria-label="${esc(c.name)}">
    <div class="thumb"><span class="ph">${esc((String(c.name || 'T').trim()[0] || 'T'))}</span>
      ${c.cover_url ? `<img src="${esc(c.cover_url)}" alt="" loading="lazy" onerror="this.remove()">` : ''}
      ${collectionSource(c) ? `<span class="badge badge-tl">${esc(collectionSource(c))}</span>` : ''}
      <span class="badge badge-tr">${esc(c.item_count != null ? c.item_count : 0)} 部</span>
      <div class="card-overlay">
        <div class="card-name">${esc(c.name)}</div>
        <div class="card-meta"><span>${esc(collectionSource(c) || '合集')}</span></div>
      </div>
    </div>
  </article>`;
}
function bindCollectionCards(root) {
  $$('[data-col]', root).forEach((el) => {
    const go = () => { location.hash = `#/collection/${el.dataset.col}`; };
    el.addEventListener('click', go);
    el.addEventListener('keydown', (e) => { if (e.key === 'Enter') go(); });
  });
}
async function pageCollections(alive) {
  view.innerHTML = `<div class="page-head"><h1>系列合集</h1></div>${loadingHTML()}`;
  const data = await apiGet('/api/collections');
  if (!alive()) return;
  const cols = Array.isArray(data) ? data : (data.collections || []);
  view.innerHTML = `<div class="page-head"><h1>系列合集</h1>
      <span class="sub">${cols.length ? `共 ${cols.length} 个合集` : ''}</span></div>` +
    (cols.length ? `<div class="grid">${cols.map((c) => collectionCardHTML(c)).join('')}</div>`
      : emptyHTML('暂无合集', '系列合集生成后会出现在这里。'));
  bindCollectionCards(view);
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
    <a class="back-link" href="#/collections">${icon('back')}系列合集</a>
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
      : emptyHTML('合集是空的', ''));
}
async function pageSearch(q, alive) {
  if (!q) { view.innerHTML = emptyHTML('搜索', '在顶部输入影片、剧集、拼音首字母或演员名。'); return; }
  view.innerHTML = `<div class="page-head"><h1>「${esc(q)}」</h1></div>${loadingHTML()}`;
  const data = await apiGet(`/api/search?q=${encodeURIComponent(q)}`);
  if (!alive()) return;
  const items = remember((data && data.items) || []);
  view.innerHTML = `<div class="page-head"><h1>「${esc(q)}」</h1>
      <span class="sub">${items.length ? `共 ${data.total != null ? data.total : items.length} 个结果` : ''}</span></div>` +
    (items.length
      ? `<div class="grid">${items.map((it) => cardHTML(it)).join('')}</div>`
      : emptyHTML('没有找到结果', `没有与「${q}」匹配的影片或剧集，试试拼音首字母。`));
}

/* ---------------- settings ---------------- */
const LIB_TYPES = [
  ['movies', '电影'], ['tvshows', '剧集'], ['mixed', '混合'], ['homevideos', '家庭视频'],
];
const libTypeLabel = (t) => (LIB_TYPES.find(([v]) => v === t) || [])[1] || t || '媒体库';
const libTypeOptions = (cur) => LIB_TYPES.map(([v, label]) =>
  `<option value="${v}"${v === cur ? ' selected' : ''}>${label}</option>`).join('') +
  (cur && !LIB_TYPES.some(([v]) => v === cur)
    ? `<option value="${esc(cur)}" selected>${esc(cur)}</option>` : '');

/* Only known settings are shown, always under Chinese labels —
   raw keys never reach the UI. */
const SETTING_FIELDS = [
  { key: 'server_name', label: '服务器名称', type: 'text', placeholder: 'Tesea',
    hint: '显示在 Emby 兼容客户端（SenPlayer/Infuse）中' },
  { key: 'tmdb_api_key', label: 'TMDB API Key', type: 'password', secret: true,
    placeholder: '输入 API Key', hint: '留空表示不修改已保存的密钥' },
  { key: 'tmdb_language', label: '刮削语言', type: 'select',
    options: [['zh-CN', '简体中文'], ['zh-TW', '繁体中文'], ['en-US', 'English'],
      ['ja-JP', '日本語'], ['ko-KR', '한국어']] },
  { key: 'tmdb_base_url', label: 'TMDB 接口地址', type: 'text',
    placeholder: 'https://api.themoviedb.org/3', hint: '一般无需修改；使用反代时填反代地址' },
  { key: 'tmdb_rate_ms', label: 'TMDB 请求间隔（毫秒）', type: 'number', min: 0, placeholder: '250' },
  { key: 'media_scan_enabled', label: '本机扫描', type: 'select',
    options: [['1', '开启'], ['0', '关闭（同步模式）']],
    hint: '关闭后不在本机扫描，媒体靠 Tesea 同步；独立部署请保持开启' },
  { key: 'media_auto_scan_hours', label: '自动扫描间隔（小时）', type: 'number', min: 0,
    placeholder: '24', hint: '填 0 关闭自动扫描；重启后生效' },
  { key: 'collection_auto_backfill', label: '合集自动生成（后台）', type: 'select',
    options: [['1', '开启（后台限速推进）'], ['0', '关闭']],
    hint: '后台分批检查电影的系列归属并生成合集；只调用 TMDB，不访问云盘' },
];

async function pageSettings(alive) {
  view.innerHTML = `<div class="page-head"><h1>设置</h1></div>${loadingHTML()}`;
  const [me, libs] = await Promise.all([
    apiGet('/api/auth/me').catch(() => state.me),
    apiGet('/api/libraries'),
  ]);
  if (!alive()) return;
  state.me = me || state.me;
  state.libraries = Array.isArray(libs) ? libs : [];
  renderSidebarLibraries();
  const isAdmin = !!(state.me && state.me.is_admin);

  const accountCard = `
    <section class="set-card">
      <h2>账号</h2>
      <dl style="margin:0">
        <div class="kv"><dt>用户名</dt><dd>${esc(state.me ? state.me.username : '')}</dd></div>
        <div class="kv"><dt>角色</dt><dd>${isAdmin ? '管理员' : '用户'}</dd></div>
      </dl>
      <form id="pwd-form">
        <label class="field set-field"><span>当前密码</span>
          <input class="txt" id="pwd-cur" type="password" required autocomplete="current-password"></label>
        <label class="field set-field"><span>新密码（至少 8 位）</span>
          <input class="txt" id="pwd-new" type="password" required minlength="8" autocomplete="new-password"></label>
        <label class="field set-field"><span>确认新密码</span>
          <input class="txt" id="pwd-confirm" type="password" required minlength="8" autocomplete="new-password"></label>
        <div class="set-actions">
          <button class="btn btn-primary btn-sm" type="submit" id="pwd-save">修改密码</button>
          <button class="btn btn-sm" type="button" id="set-logout">退出登录</button>
          <span class="set-note" id="pwd-status" role="status"></span>
        </div>
      </form>
    </section>`;

  /* Ordinary users see the account section only. */
  if (!isAdmin) {
    view.innerHTML = `<div class="page-head"><h1>设置</h1></div>
      <div class="set-grid">${accountCard}</div>`;
    bindAccount();
    return;
  }

  const [settingsRes, usersRes, runsRes, keysRes] = await Promise.all([
    apiGet('/api/settings').then((v) => ({ v }), (e) => ({ e })),
    apiGet('/api/users').then((v) => ({ v }), (e) => ({ e })),
    apiGet('/api/scan-runs?limit=20').then((v) => ({ v }), (e) => ({ e })),
    apiGet('/api/api-keys').then((v) => ({ v }), (e) => ({ e })),
  ]);
  if (!alive()) return;
  if (!settingsRes.e) {
    const entries = Array.isArray(settingsRes.v) ? settingsRes.v : ((settingsRes.v && settingsRes.v.settings) || []);
    const se = entries.find((e) => e && e.key === 'media_scan_enabled');
    if (se) { state.scanEnabled = String(se.value) !== '0'; applyScanVisibility(); }
  }

  view.innerHTML = `
    <div class="page-head"><h1>设置</h1></div>
    <div class="set-grid">
      ${accountCard}
      ${settingsCardHTML(settingsRes)}
      <section class="set-card wide">
        <h2>媒体库管理</h2>
        <div id="set-libs">${state.libraries.length
          ? state.libraries.map(libManageHTML).join('')
          : '<p class="set-note">暂无媒体库，在下方新建第一个媒体库。</p>'}</div>
        ${state.scanEnabled ? `<form id="lib-new" class="inline-form lib-new">
          <input class="txt grow" id="lib-new-name" type="text" maxlength="64"
                 placeholder="新媒体库名称" aria-label="新媒体库名称" required>
          <select class="txt" id="lib-new-type" aria-label="媒体库类型">${libTypeOptions('movies')}</select>
          <input class="txt grow2" id="lib-new-root" type="text"
                 placeholder="根目录路径（可选，如 /media/电影）" aria-label="根目录路径">
          <button class="btn btn-primary btn-sm" type="submit">新建媒体库</button>
        </form>` : ''}
        ${state.libraries.length && state.scanEnabled ? `<div class="set-actions">
          <button class="btn btn-sm" id="set-scan-all">${icon('refresh')}扫描全部媒体库</button>
        </div>` : ''}
        ${state.scanEnabled ? '' : '<p class="set-note">同步模式：本机扫描已关闭，媒体库由 Tesea 同步（只读，增删改请在 Tesea 操作）。</p>'}
      </section>
      ${usersRes.e && usersRes.e.status === 403 ? '' : usersCardHTML(usersRes)}
      ${apiKeysCardHTML(keysRes)}
      <section class="set-card">
        <h2>系列合集</h2>
        <p class="set-note">按系列自动生成合集。后台会限速分批推进，也可手动立即检查 200 部。</p>
        <div class="set-actions">
          <button class="btn btn-primary btn-sm" id="col-autogen">${icon('refresh')}自动生成合集</button>
          <a class="btn btn-sm" href="#/collections">查看合集</a>
        </div>
        <p class="set-note" id="col-autogen-result" role="status"></p>
      </section>
      ${state.scanEnabled ? `<section class="set-card wide">
        <h2>扫描记录
          <button class="btn btn-sm set-head-btn" id="runs-refresh" type="button">${icon('refresh')}刷新</button>
        </h2>
        <div id="scan-runs">${scanRunsHTML(runsRes)}</div>
      </section>` : ''}
    </div>`;

  bindAccount();
  bindSettingsForm(settingsRes);
  bindLibraryManage(alive);
  if (!(usersRes.e && usersRes.e.status === 403)) bindUsers(usersRes);
  bindAPIKeys(keysRes);
  bindAutoGenerate();
  const refreshBtn = $('#runs-refresh');
  if (refreshBtn) refreshBtn.addEventListener('click', () => refreshScanRuns(alive));
}

function bindAccount() {
  const out = $('#set-logout');
  if (out) out.addEventListener('click', () => $('#logout-btn').click());
  const form = $('#pwd-form');
  if (!form) return;
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const btn = $('#pwd-save'), status = $('#pwd-status');
    const cur = $('#pwd-cur').value, next = $('#pwd-new').value, confirm = $('#pwd-confirm').value;
    if (next !== confirm) { status.textContent = '两次新密码不一致'; return; }
    btn.disabled = true; status.textContent = '保存中…';
    try {
      await apiPost('/api/auth/credentials',
        { current_password: cur, new_password: next, confirm_password: confirm });
      form.reset();
      status.textContent = '密码已修改，其他设备需重新登录';
      toast('密码已修改');
    } catch (ex) {
      status.textContent = `修改失败：${ex.message}`;
      toast(`修改失败：${ex.message}`, true);
    } finally { btn.disabled = false; }
  });
}

function settingsCardHTML(res) {
  if (res.e) {
    if (res.e.status === 403) return '';
    return `<section class="set-card"><h2>系统设置</h2>
      <p class="set-note err">加载失败：${esc(res.e.message)}</p></section>`;
  }
  const entries = Array.isArray(res.v) ? res.v : ((res.v && res.v.settings) || []);
  const byKey = new Map(entries.filter((e) => e && e.key).map((e) => [e.key, e]));
  const fields = SETTING_FIELDS.map((f) => {
    const entry = byKey.get(f.key);
    const secret = f.secret || !!(entry && entry.secret);
    const value = entry && !secret ? String(entry.value == null ? '' : entry.value) : '';
    const configured = secret && entry && String(entry.value || '').trim() !== '';
    let control;
    if (f.type === 'select') {
      const cur = value || (f.options[0] && f.options[0][0]) || '';
      const opts = f.options.slice();
      if (cur && !opts.some(([v]) => v === cur)) opts.push([cur, cur]);
      control = `<select class="txt" data-setting="${f.key}" data-initial="${esc(cur)}">
        ${opts.map(([v, label]) =>
          `<option value="${esc(v)}"${v === cur ? ' selected' : ''}>${esc(label)}</option>`).join('')}
      </select>`;
    } else {
      control = `<input class="txt" data-setting="${f.key}" data-secret="${secret ? '1' : ''}"
        data-initial="${esc(value)}" type="${f.type}"
        ${f.min != null ? `min="${f.min}" step="1" inputmode="numeric"` : ''}
        value="${esc(value)}" autocomplete="${secret ? 'new-password' : 'off'}"
        placeholder="${esc(configured ? '已设置，留空不修改' : (f.placeholder || ''))}">`;
    }
    return `<label class="field set-field"><span>${esc(f.label)}</span>${control}
      ${f.hint ? `<small class="field-hint">${esc(f.hint)}</small>` : ''}</label>`;
  }).join('');
  return `<section class="set-card">
    <h2>系统设置</h2>
    <form id="settings-form">${fields}
      <div class="set-actions">
        <button class="btn btn-primary btn-sm" type="submit" id="settings-save">保存设置</button>
        <span class="set-note" id="settings-status" role="status"></span>
      </div>
    </form>
  </section>`;
}

function bindSettingsForm(res) {
  const form = $('#settings-form');
  if (!form || res.e) return;
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const btn = $('#settings-save'), status = $('#settings-status');
    const changed = $$('[data-setting]', form).filter((el) => {
      const v = el.value.trim();
      return el.dataset.secret ? v !== '' : v !== (el.dataset.initial || '');
    });
    if (!changed.length) { status.textContent = '没有需要保存的修改'; return; }
    btn.disabled = true;
    status.textContent = '保存中…';
    try {
      for (const el of changed) {
        const secret = el.dataset.secret === '1';
        await apiPut(`/api/settings/${encodeURIComponent(el.dataset.setting)}`,
          { value: el.value.trim(), secret });
        el.dataset.initial = secret ? '' : el.value.trim();
        if (secret) { el.value = ''; el.placeholder = '已设置，留空不修改'; }
      }
      status.textContent = `已保存 ${fmtTime(Date.now())}`;
      toast('设置已保存');
    } catch (ex) {
      status.textContent = `保存失败：${ex.message}`;
      toast(`保存失败：${ex.message}`, true);
    } finally { btn.disabled = false; }
  });
}

function libManageHTML(lib) {
  const roots = Array.isArray(lib.roots) ? lib.roots : [];
  if (!state.scanEnabled) {
    return `<div class="lib-manage" data-lib-row="${esc(lib.id)}">
      <div class="inline-form">
        <span class="user-name">${esc(lib.name)}</span>
        <span class="chip">${esc(libTypeLabel(lib.type))}</span>
        <span class="chip">${esc(lib.item_count != null ? lib.item_count : 0)} 项</span>
      </div>
      <div class="root-list">${roots.length ? roots.map((r) => `
        <div class="root-row"><span class="root-path">${esc(r.path)}</span></div>`).join('')
        : '<p class="set-note">未配置目录。</p>'}</div>
    </div>`;
  }
  return `<div class="lib-manage" data-lib-row="${esc(lib.id)}">
    <form class="inline-form" data-lib-edit="${esc(lib.id)}">
      <input class="txt grow" type="text" maxlength="64" required
             value="${esc(lib.name)}" aria-label="媒体库名称">
      <select class="txt" aria-label="媒体库类型">${libTypeOptions(lib.type)}</select>
      <span class="chip">${esc(lib.item_count != null ? lib.item_count : 0)} 项</span>
      <button class="btn btn-sm" type="submit">保存</button>
    </form>
    <div class="root-list">
      ${roots.length ? roots.map((r) => `
        <div class="root-row">
          <span class="root-path">${esc(r.path)}</span>
          ${r.last_scan_at ? `<span class="root-scan">上次扫描 ${esc(fmtTime(r.last_scan_at))}</span>` : ''}
          <button class="btn btn-sm btn-danger-ghost" type="button"
                  data-root-del="${esc(r.id)}" data-lib="${esc(lib.id)}"
                  data-path="${esc(r.path)}">移除目录</button>
        </div>`).join('')
        : '<p class="set-note">未配置目录，添加根目录后即可扫描。</p>'}
    </div>
    <form class="inline-form" data-root-add="${esc(lib.id)}">
      <input class="txt grow2" type="text" required placeholder="根目录路径，如 /media/电影"
             aria-label="根目录路径">
      <button class="btn btn-sm" type="submit">添加目录</button>
      <span class="spacer"></span>
      ${state.scanEnabled ? `<button class="btn btn-sm" type="button" data-scan="${esc(lib.id)}">${icon('refresh')}扫描</button>` : ''}
      <button class="btn btn-sm btn-danger-ghost" type="button"
              data-lib-del="${esc(lib.id)}" data-name="${esc(lib.name)}">删除媒体库</button>
    </form>
  </div>`;
}

function bindLibraryManage(alive) {
  const reload = async () => {
    await loadSidebarLibraries();
    if (!alive()) return;
    const y = window.scrollY;
    await route();
    window.scrollTo(0, y);
  };
  const newForm = $('#lib-new');
  if (newForm) newForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    const name = $('#lib-new-name').value.trim();
    if (!name) return;
    const btn = $('button[type="submit"]', newForm);
    btn.disabled = true;
    try {
      const body = { name, type: $('#lib-new-type').value };
      const root = $('#lib-new-root').value.trim();
      if (root) body.root = root;
      await apiPost('/api/libraries', body);
      toast(`媒体库「${name}」已创建`);
      await reload();
    } catch (ex) { toast(`创建失败：${ex.message}`, true); btn.disabled = false; }
  });
  $$('[data-lib-edit]', view).forEach((form) => form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const id = form.dataset.libEdit;
    const name = $('input', form).value.trim();
    const type = $('select', form).value;
    if (!name) return;
    const btn = $('button[type="submit"]', form);
    btn.disabled = true;
    try {
      await apiPut(`/api/libraries/${encodeURIComponent(id)}`, { name, type });
      toast('媒体库已更新');
      await reload();
    } catch (ex) { toast(`保存失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-root-add]', view).forEach((form) => form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const input = $('input', form);
    const path = input.value.trim();
    if (!path) return;
    const btn = $('button[type="submit"]', form);
    btn.disabled = true;
    try {
      await apiPost(`/api/libraries/${encodeURIComponent(form.dataset.rootAdd)}/roots`, { path });
      toast('目录已添加');
      await reload();
    } catch (ex) { toast(`添加失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-root-del]', view).forEach((btn) => btn.addEventListener('click', async () => {
    if (!await confirmModal('移除目录',
      `确定从媒体库中移除目录「${btn.dataset.path}」吗？已入库的影片记录可能被清理，磁盘文件不受影响。`,
      '移除', true)) return;
    btn.disabled = true;
    try {
      await apiDelete(`/api/libraries/${encodeURIComponent(btn.dataset.lib)}` +
        `/roots/${encodeURIComponent(btn.dataset.rootDel)}`);
      toast('目录已移除');
      await reload();
    } catch (ex) { toast(`移除失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-lib-del]', view).forEach((btn) => btn.addEventListener('click', async () => {
    if (!await confirmModal('删除媒体库',
      `确定删除媒体库「${btn.dataset.name}」吗？库内影片记录与播放进度将被删除，磁盘文件不受影响，此操作不可恢复。`,
      '删除', true)) return;
    btn.disabled = true;
    try {
      await apiDelete(`/api/libraries/${encodeURIComponent(btn.dataset.libDel)}`);
      toast('媒体库已删除');
      await reload();
    } catch (ex) { toast(`删除失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-scan]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const lib = state.libraries.find((l) => String(l.id) === btn.dataset.scan);
    if (lib && await scanLibrary(lib, btn)) scheduleScanRunsRefresh(alive);
  }));
  const all = $('#set-scan-all');
  if (all) all.addEventListener('click', async () => {
    all.disabled = true;
    const ok = await scanAllLibraries();
    all.disabled = false;
    if (ok) scheduleScanRunsRefresh(alive);
  });
}

const SCAN_STATUS = {
  running: ['扫描中', 'run'], pending: ['等待中', 'run'], queued: ['等待中', 'run'],
  completed: ['已完成', 'ok'], complete: ['已完成', 'ok'], success: ['已完成', 'ok'],
  succeeded: ['已完成', 'ok'], done: ['已完成', 'ok'], finished: ['已完成', 'ok'],
  failed: ['失败', 'err'], error: ['失败', 'err'], cancelled: ['已取消', 'err'],
  canceled: ['已取消', 'err'],
};
function scanRunsHTML(res) {
  if (res.e) return `<p class="set-note err">扫描记录加载失败：${esc(res.e.message)}</p>`;
  const runs = Array.isArray(res.v) ? res.v : ((res.v && (res.v.runs || res.v.items)) || []);
  if (!runs.length) return '<p class="set-note">暂无扫描记录。</p>';
  const libName = (id) => {
    const lib = state.libraries.find((l) => String(l.id) === String(id));
    return lib ? lib.name : '';
  };
  return `<div class="run-list">${runs.map((r) => {
    const [label, cls] = SCAN_STATUS[String(r.status || '').toLowerCase()] ||
      [r.status || '未知状态', ''];
    const counts = [
      r.seen != null ? `发现 ${r.seen}` : '',
      r.added ? `新增 ${r.added}` : '',
      r.updated ? `更新 ${r.updated}` : '',
      r.removed ? `移除 ${r.removed}` : '',
      r.missing ? `缺失 ${r.missing}` : '',
      r.scraped ? `刮削 ${r.scraped}` : '',
    ].filter(Boolean).join(' · ');
    return `<div class="run-row">
      <span class="run-status ${cls}">${esc(label)}</span>
      <span class="run-lib">${esc(libName(r.library_id) || '媒体库')}</span>
      <span class="run-time">${esc(fmtTime(r.started_at || r.created_at))}</span>
      ${counts ? `<span class="run-counts">${esc(counts)}</span>` : ''}
      ${r.error ? `<span class="run-error">${esc(r.error)}</span>` : ''}
    </div>`;
  }).join('')}</div>`;
}
async function refreshScanRuns(alive) {
  const box = $('#scan-runs');
  if (!box) return;
  try {
    const v = await apiGet('/api/scan-runs?limit=20');
    if (alive() && document.body.contains(box)) box.innerHTML = scanRunsHTML({ v });
  } catch (e) {
    if (alive() && document.body.contains(box)) box.innerHTML = scanRunsHTML({ e });
  }
}
function scheduleScanRunsRefresh(alive) {
  [3000, 10000, 30000].forEach((ms) => setTimeout(() => {
    if (alive() && $('#scan-runs')) refreshScanRuns(alive);
  }, ms));
}

function usersCardHTML(res) {
  if (res.e) {
    return `<section class="set-card"><h2>用户管理</h2>
      <p class="set-note err">加载失败：${esc(res.e.message)}</p></section>`;
  }
  const users = Array.isArray(res.v) ? res.v : ((res.v && res.v.users) || []);
  const rows = users.length ? users.map((u) => {
    const isSelf = state.me && String(u.id) === String(state.me.id);
    return `<div class="user-row">
      <span class="avatar">${esc((String(u.username || 'T').trim()[0] || 'T'))}</span>
      <span class="user-main">
        <span class="user-name">${esc(u.username)}</span>
        <span class="chip">${u.is_admin ? '管理员' : '用户'}</span>
        ${isSelf ? '<span class="chip">当前账号</span>' : ''}
      </span>
      <span class="user-actions">
        <button class="btn btn-sm" type="button" data-user-role="${esc(u.id)}"
          data-name="${esc(u.username)}" data-admin="${u.is_admin ? '1' : ''}"
          ${isSelf ? 'disabled title="不能修改自己的角色"' : ''}>
          ${u.is_admin ? '设为普通用户' : '设为管理员'}</button>
        <button class="btn btn-sm" type="button" data-user-pwd="${esc(u.id)}"
          data-name="${esc(u.username)}" data-admin="${u.is_admin ? '1' : ''}">重置密码</button>
        <button class="btn btn-sm btn-danger-ghost" type="button" data-user-del="${esc(u.id)}"
          data-name="${esc(u.username)}"
          ${isSelf ? 'disabled title="不能删除当前账号"' : ''}>删除</button>
      </span>
    </div>`;
  }).join('') : '<p class="set-note">暂无用户。</p>';
  return `<section class="set-card wide">
    <h2>用户管理</h2>
    <div class="user-list">${rows}</div>
    <form id="user-new" class="inline-form lib-new">
      <input class="txt grow" id="user-new-name" type="text" maxlength="64" required
             placeholder="新用户名" aria-label="新用户名" autocomplete="off">
      <input class="txt grow" id="user-new-pwd" type="password" required
             placeholder="初始密码" aria-label="初始密码" autocomplete="new-password">
      <label class="check inline-check">
        <input id="user-new-admin" type="checkbox"><span>管理员</span>
      </label>
      <button class="btn btn-primary btn-sm" type="submit">新建用户</button>
    </form>
  </section>`;
}

function bindUsers(res) {
  if (res.e) return;
  const reload = async () => {
    const y = window.scrollY;
    await route();
    window.scrollTo(0, y);
  };
  const form = $('#user-new');
  if (form) form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const username = $('#user-new-name').value.trim();
    const password = $('#user-new-pwd').value;
    if (!username || !password) return;
    const btn = $('button[type="submit"]', form);
    btn.disabled = true;
    try {
      await apiPost('/api/users',
        { username, password, is_admin: $('#user-new-admin').checked });
      toast(`用户「${username}」已创建`);
      reload();
    } catch (ex) { toast(`创建失败：${ex.message}`, true); btn.disabled = false; }
  });
  $$('[data-user-role]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const toAdmin = !btn.dataset.admin;
    if (!await confirmModal('修改角色',
      `确定将「${btn.dataset.name}」${toAdmin ? '设为管理员' : '设为普通用户'}吗？`,
      '确认')) return;
    btn.disabled = true;
    try {
      await apiPut(`/api/users/${encodeURIComponent(btn.dataset.userRole)}`,
        { username: btn.dataset.name, is_admin: toAdmin });
      toast('角色已更新');
      reload();
    } catch (ex) { toast(`修改失败：${ex.message}`, true); btn.disabled = false; }
  }));
  $$('[data-user-pwd]', view).forEach((btn) => btn.addEventListener('click', async () => {
    const password = await openModal({
      title: '重置密码',
      body: `为「${btn.dataset.name}」设置新密码，旧密码将立即失效。`,
      confirmText: '重置',
      input: { label: '新密码', type: 'password', placeholder: '输入新密码' },
    });
    if (password == null) return;
    btn.disabled = true;
    try {
      await apiPut(`/api/users/${encodeURIComponent(btn.dataset.userPwd)}`,
        { username: btn.dataset.name, password, is_admin: !!btn.dataset.admin });
      toast('密码已重置');
    } catch (ex) { toast(`重置失败：${ex.message}`, true); }
    finally { btn.disabled = false; }
  }));
  $$('[data-user-del]', view).forEach((btn) => btn.addEventListener('click', async () => {
    if (!await confirmModal('删除用户',
      `确定删除用户「${btn.dataset.name}」吗？其收藏与播放进度将被删除，此操作不可恢复。`,
      '删除', true)) return;
    btn.disabled = true;
    try {
      await apiDelete(`/api/users/${encodeURIComponent(btn.dataset.userDel)}`);
      toast('用户已删除');
      reload();
    } catch (ex) { toast(`删除失败：${ex.message}`, true); btn.disabled = false; }
  }));
}

function apiKeysCardHTML(res) {
  if (res.e) {
    return `<section class="set-card"><h2>API 密钥</h2>
      <p class="set-note err">加载失败：${esc(res.e.message)}</p></section>`;
  }
  const keys = Array.isArray(res.v) ? res.v : [];
  const rows = keys.length ? keys.map((k) => `<div class="user-row">
      <span class="user-main">
        <span class="user-name">${esc(k.app_name)}</span>
        <span class="set-note">创建 ${esc(fmtTime(k.created_at))}${k.last_used_at ? ` · 最近使用 ${esc(fmtTime(k.last_used_at))}` : ' · 未使用'}</span>
      </span>
      <span class="user-actions">
        <button class="btn btn-sm btn-danger-ghost" type="button"
          data-key-del="${esc(k.id)}" data-name="${esc(k.app_name)}">吊销</button>
      </span>
    </div>`).join('') : '<p class="set-note">暂无 API 密钥。</p>';
  return `<section class="set-card wide">
    <h2>API 密钥</h2>
    <p class="set-note">供第三方应用以 Emby 兼容 API 接入（媒体端口 8340，请求头 X-Emby-Token 或参数 api_key）。密钥只在创建时显示一次，请妥善保存。</p>
    <div class="user-list">${rows}</div>
    <form id="key-new" class="inline-form lib-new">
      <input class="txt grow" id="key-new-name" type="text" maxlength="64" required
             placeholder="应用名称，如 MoviePilot" aria-label="应用名称" autocomplete="off">
      <button class="btn btn-primary btn-sm" type="submit">新建密钥</button>
    </form>
    <p class="set-note" id="key-new-result" role="status"></p>
  </section>`;
}

function bindAPIKeys(res) {
  if (res.e) return;
  const form = $('#key-new');
  if (form) form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const appName = $('#key-new-name').value.trim();
    if (!appName) return;
    const btn = $('button[type="submit"]', form);
    btn.disabled = true;
    try {
      const k = await apiPost('/api/api-keys', { app_name: appName });
      const box = $('#key-new-result');
      if (box) box.innerHTML = `密钥（只显示一次）：<code style="word-break:break-all">${esc(k.token || '')}</code>`;
      toast('API 密钥已创建');
    } catch (ex) { toast(`创建失败：${ex.message}`, true); }
    finally { btn.disabled = false; }
  });
  $$('[data-key-del]', view).forEach((btn) => btn.addEventListener('click', async () => {
    if (!await confirmModal('吊销 API 密钥',
      `确定吊销「${btn.dataset.name}」的密钥吗？使用它的应用将立即无法接入。`,
      '吊销', true)) return;
    btn.disabled = true;
    try {
      await apiDelete(`/api/api-keys/${encodeURIComponent(btn.dataset.keyDel)}`);
      toast('密钥已吊销');
      const y = window.scrollY; await route(); window.scrollTo(0, y);
    } catch (ex) { toast(`吊销失败：${ex.message}`, true); btn.disabled = false; }
  }));
}

function bindAutoGenerate() {
  const btn = $('#col-autogen');
  if (!btn) return;
  btn.addEventListener('click', async () => {
    const result = $('#col-autogen-result');
    const label = btn.innerHTML;
    btn.disabled = true;
    btn.innerHTML = `${icon('refresh')}生成中…`;
    result.textContent = '';
    try {
      const d = await apiPost('/api/collections/auto-generate', { limit: 200 }) || {};
      const parts = [
        d.checked != null ? `检查 ${d.checked} 部` : '',
        d.created != null ? `新建 ${d.created} 个` : '',
        d.updated != null ? `更新 ${d.updated} 个` : '',
        d.collections != null ? `合集共 ${d.collections} 个` : '',
        d.members != null ? `成员 ${d.members} 部` : '',
        d.remaining != null ? `剩余 ${d.remaining} 部待处理` : '',
      ].filter(Boolean);
      result.textContent = parts.length ? parts.join(' · ') : '已完成';
      if (Number(d.remaining) > 0) result.textContent += '，可再次点击继续生成';
      toast('合集自动生成完成');
    } catch (ex) {
      result.textContent = `生成失败：${ex.message}`;
      toast(`生成失败：${ex.message}`, true);
    } finally { btn.disabled = false; btn.innerHTML = label; }
  });
}

/* ---------------- player ---------------- */
const playerEl = $('#player'), video = $('#player-video');
let playing = null, progressTimer = null, idleTimer = null, seekDone = false;
async function resolvePlayable(it) {
  if (isPlayable(it)) return it;
  if (it.type !== 'series' && it.type !== 'season') return null;
  const children = await fetchChildren(it.id);
  const direct = children.filter(isPlayable)
    .sort((a, b) => (a.episode_no || 0) - (b.episode_no || 0));
  if (direct.length) return pickEpisode(direct);
  const seasons = children.filter((c) => c.type === 'season')
    .sort((a, b) => (a.season_no || 0) - (b.season_no || 0));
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
  playing = it; seekDone = false;
  $('#player-error').hidden = true;
  $('#player-title').textContent = it.series_name && it.type === 'episode' ? it.series_name : it.name;
  $('#player-sub').textContent = it.type === 'episode'
    ? [epLabel(it), it.name].filter(Boolean).join(' · ')
    : [it.year || '', typeLabel(it.type)].filter(Boolean).join(' · ');
  playerEl.hidden = false;
  document.body.style.overflow = 'hidden';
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
  if (!playing || !video) return;
  const secs = Number.isFinite(video.currentTime) ? video.currentTime : 0;
  if (event === 'progress' && secs <= 0) return;
  const body = JSON.stringify({
    position_ticks: Math.round(secs * TICKS), event,
  });
  if (playing) playing.position_ticks = Math.round(secs * TICKS);
  fetch(`/api/media/items/${encodeURIComponent(playing.id)}/progress`, {
    method: 'POST', credentials: 'same-origin', keepalive: !!keepalive,
    headers: { 'Content-Type': 'application/json' }, body,
  }).catch(() => {});
}
function closePlayer() {
  if (playerEl.hidden) return;
  reportProgress('stop', true);
  clearInterval(progressTimer); progressTimer = null;
  video.pause(); video.removeAttribute('src'); video.load();
  playing = null;
  playerEl.hidden = true;
  document.body.style.overflow = '';
  if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
}
function pokeIdle() {
  playerEl.classList.remove('idle');
  clearTimeout(idleTimer);
  idleTimer = setTimeout(() => { if (!video.paused) playerEl.classList.add('idle'); }, 3200);
}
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
  reportProgress('stop', true);
  toast('播放结束');
  closePlayer();
});
video.addEventListener('error', () => {
  if (!playerEl.hidden && video.src) $('#player-error').hidden = false;
}, true);
playerEl.addEventListener('mousemove', pokeIdle);
playerEl.addEventListener('touchstart', pokeIdle, { passive: true });
$('#player-close').addEventListener('click', closePlayer);
$('#player-error-close').addEventListener('click', closePlayer);
document.addEventListener('fullscreenchange', () => {
  /* Leaving fullscreen keeps the overlay player open; Esc again closes it. */
  pokeIdle();
});
window.addEventListener('beforeunload', () => {
  if (!playerEl.hidden) reportProgress('stop', true);
});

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
