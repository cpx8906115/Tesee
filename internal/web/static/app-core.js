'use strict';
/* Tesea Web UI — layout/nav/topbar parity with Tesee (mymedia base.html):
   sidebar 5 groups （概览/追更/归档/播放/工具） + 设置 standalone,
   topbar search/theme/今日播放/待处理/网盘状态 (no points UI),
   mobile drawer, compact cards, local time MM-DD HH:MM:SS. */
const $=s=>document.querySelector(s), el=(t,c,h)=>{const e=document.createElement(t);if(c)e.className=c;if(h!=null)e.innerHTML=h;return e};
const esc=s=>String(s??'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const page=document.body.dataset.page||'', version=document.body.dataset.version||'';
const qs=new URLSearchParams(location.search);
function toast(m){const root=$('#toast-root');if(!root)return;
 const t=el('div','toast',`<span>${esc(m)}</span>`);root.append(t);
 setTimeout(()=>{t.classList.add('is-leaving');setTimeout(()=>t.remove(),220)},2600)}
async function api(path,opt={}){const r=await fetch(path,{headers:{'Content-Type':'application/json'},...opt});
 if(r.status===401&&page!=='login'&&page!=='setup'){location.href='/login';throw new Error('未登录')}
 const txt=await r.text();let data=null;try{data=JSON.parse(txt)}catch(e){}
 if(!r.ok)throw new Error((data&&data.error)||('HTTP '+r.status));return data}
const fmtTime=s=>{if(!s)return'—';const d=new Date(s);if(isNaN(d))return String(s);
 const p=n=>String(n).padStart(2,'0');return `${p(d.getMonth()+1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`};
const fmtSize=b=>{b=+b||0;if(!b)return'—';const u=['B','KB','MB','GB','TB'];let i=0;while(b>=1024&&i<4){b/=1024;i++}return b.toFixed(b>=100?0:1)+' '+u[i]};
const fmtDur=sec=>{sec=+sec||0;const d=Math.floor(sec/86400),h=Math.floor(sec%86400/3600),m=Math.floor(sec%3600/60);
 return d?`${d}天${h}小时`:h?`${h}小时${m}分`:`${m}分`};
const badgeMode=()=>localStorage.getItem('badge')||'total';
const emptyState=(title,small)=>`<div class="empty-state${small?' empty-state-sm':''}"><p class="empty-state-title">${esc(title)}</p></div>`;

/* ---------- icons (same line icons as Tesee sidebar) ---------- */
const svg=p=>`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${p}</svg>`;
const ICON={
 grid:svg('<rect x="3" y="3" width="8" height="8" rx="1.5"/><rect x="13" y="3" width="8" height="8" rx="1.5"/><rect x="3" y="13" width="8" height="8" rx="1.5"/><rect x="13" y="13" width="8" height="8" rx="1.5"/>'),
 film:svg('<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M7 4v16M17 4v16M3 9h4M3 15h4M17 9h4M17 15h4"/>'),
 bell:svg('<path d="M18 16H6c1.5-1.8 2-3.5 2-6a4 4 0 0 1 8 0c0 2.5.5 4.2 2 6z"/><path d="M10 20a2 2 0 0 0 4 0"/>'),
 download:svg('<path d="M12 3v12M6 10l6 6 6-6M4 21h16"/>'),
 calendar:svg('<rect x="3" y="5" width="18" height="16" rx="2"/><path d="M3 10h18M8 3v4M16 3v4M9 16l2 2 4-4"/>'),
 swap:svg('<path d="M4 8h13M14 4l4 4-4 4M20 16H7M10 12l-4 4 4 4"/>'),
 box:svg('<path d="M3 8l9-5 9 5v8l-9 5-9-5z"/><path d="M3 8l9 5 9-5M12 13v8"/>'),
 history:svg('<path d="M3 12a9 9 0 1 0 3-6.7"/><path d="M3 4v5h5M12 8v4l3 2"/>'),
 play:svg('<circle cx="12" cy="12" r="9"/><path d="M10 8.5l6 3.5-6 3.5z"/>'),
 server:svg('<path d="M4 20V10M10 20V4M16 20v-8M22 20H2"/>'),
 sparkles:svg('<path d="M12 3l1.8 5.2L19 10l-5.2 1.8L12 17l-1.8-5.2L5 10l5.2-1.8z"/><path d="M19 16l.9 2.1L22 19l-2.1.9L19 22l-.9-2.1L16 19l2.1-.9z"/>'),
 file:svg('<path d="M6 3h9l4 4v14H6z"/><path d="M15 3v4h4M9 12h6M9 16h6"/>'),
 sliders:svg('<path d="M5 7h9M18 7h1M5 12h3M12 12h7M5 17h11M20 17h-1"/><circle cx="16" cy="7" r="2"/><circle cx="10" cy="12" r="2"/><circle cx="18" cy="17" r="2"/>'),
 cpu:svg('<rect x="4" y="4" width="16" height="16" rx="2"/><rect x="9" y="9" width="6" height="6"/><path d="M9 1v3M15 1v3M9 20v3M15 20v3M1 9h3M1 15h3M20 9h3M20 15h3"/>'),
 db:svg('<ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v14c0 1.7 3.6 3 8 3s8-1.3 8-3V5"/><path d="M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3"/>'),
 bolt:svg('<path d="M13 2L4 14h6l-1 8 9-12h-6z"/>'),
 compass:svg('<circle cx="12" cy="12" r="9"/><path d="M15.5 8.5l-2 5-5 2 2-5z"/>'),
 subtitles:svg('<rect x="3" y="5" width="18" height="14" rx="2"/><path d="M7 12h4M13 12h4M7 16h7"/>'),
 recognize:svg('<path d="M4 8V5a1 1 0 0 1 1-1h3M16 4h3a1 1 0 0 1 1 1v3M20 16v3a1 1 0 0 1-1 1h-3M8 20H5a1 1 0 0 1-1-1v-3"/><circle cx="12" cy="12" r="3"/>'),
 layers:svg('<path d="M12 3l9 5-9 5-9-5z"/><path d="M3 13l9 5 9-5"/>'),
};

/* Sidebar: exact Tesee structure/order (base.html): 5 groups
   （概览/追更/归档/播放/工具） + 设置 standalone. 备份 lives in 设置. */
const NAV=[
 ['overview','概览',[
   ['','仪表盘','/',ICON.grid],
   ['discover','发现','/discover',ICON.compass],
   ['teseo','媒体库','teseo:',ICON.film]]],
 ['tesee','追更',[
   ['subs','订阅','/subs',ICON.bell],
   ['pt','PT','/pt',ICON.download],
   ['checkin','签到','/checkin',ICON.calendar],
   ['records','记录','/records',ICON.swap]]],
 ['archive','归档',[
   ['tasks','归档任务','/tasks',ICON.box],
   ['records-archive','历史','/records?kind=archive',ICON.history],
   ['downloads','下载','/downloads',ICON.download],
   ['subtitles','字幕补全','/subtitles',ICON.subtitles],
   ['recognize','识别测试','/recognize',ICON.recognize]]],
 ['playback','播放',[
   ['records-play','播放记录','/records?kind=play',ICON.play],
   ['cache','直链缓存','/cache',ICON.layers],
   ['libraries','媒体库管理','/libraries',ICON.server]]],
 ['tools','工具',[
   ['rapid','115 秒传','/rapid',ICON.bolt],
   ['ai','助手','/ai',ICON.sparkles],
   ['logs','全局日志','/logs',ICON.file]]],
];
const CRUMB={'':'概览',discover:'概览',media:'概览',item:'概览',libraries:'播放',
 subs:'追更',pt:'追更',checkin:'追更',records:'追更',tasks:'归档',downloads:'归档',
 subtitles:'归档',recognize:'归档',cache:'播放',play:'播放',rapid:'工具',ai:'工具',
 backup:'工具',logs:'工具',settings:''};
function navActive(p){
 if(p==='records-archive')return page==='records'&&qs.get('kind')==='archive';
 if(p==='records-play')return page==='records'&&qs.get('kind')==='play';
 if(p==='records')return page==='records'&&!['archive','play'].includes(qs.get('kind'));
 if(p==='media')return page==='media'||page==='item';
 return p===page;
}
const SEARCH_PAGES=[['仪表盘','/'],['发现','/discover'],['媒体库','/media'],
 ['订阅','/subs'],['PT','/pt'],['签到','/checkin'],['记录','/records'],
 ['归档任务','/tasks'],['历史','/records?kind=archive'],['下载','/downloads'],
 ['字幕补全','/subtitles'],['识别测试','/recognize'],
 ['播放记录','/records?kind=play'],['直链缓存','/cache'],
 ['媒体库管理','/libraries'],['115 秒传','/rapid'],['助手','/ai'],
 ['备份','/backup'],['全局日志','/logs'],['设置','/settings']];

let statusPromise=null;
const loadStatus=()=>statusPromise||(statusPromise=api('/api/system-status').catch(()=>null));
/* Settings list is fetched by shell (drive dots) and again by
   settings/checkin/subs pages; share one in-flight/result promise
   per page load. Invalidated after a settings save. */
let settingsPromise=null;
const loadSettings=()=>settingsPromise||(settingsPromise=api('/api/settings').catch(()=>[]));
const invalidateSettings=()=>{settingsPromise=null};

/* 媒体库 = Teseo (2026-12-15「直接把媒体库换成
   teseo」): every media-library entry — sidebar, dashboard,
   search, /media bookmarks — jumps to Teseo same-page with a
   one-time SSO token (60s, single-use; in-app webviews swallow
   window.open('_blank')). teseo_url setting overrides the
   same-host :8320 default; any failure falls back to the plain
   link. Tesea keeps no poster wall of its own: collections /
   recommendations / resume live in Teseo, so a local wall
   could only show empty placeholders. */
const teseoBase=()=>`${location.protocol}//${location.hostname}:8320`;
async function gotoTeseo(target){
 let base=(target||'').replace(/\/+$/,'');
 if(!base){
  base=teseoBase();
  try{const entries=await Promise.race([loadSettings(),
    new Promise((_,rej)=>setTimeout(()=>rej(new Error('timeout')),1500))]);
   const tu=(entries||[]).find(e=>e.key==='teseo_url');
   if(tu&&tu.value)base=String(tu.value).replace(/\/+$/,'')}catch(_){}}
 let url=base+'/';
 try{const r=await Promise.race([
   api('/api/auth/sso-token',{method:'POST'}),
   new Promise((_,rej)=>setTimeout(()=>rej(new Error('timeout')),3000))]);
  if(r&&r.token)url=`${base}/sso?token=${encodeURIComponent(r.token)}`}catch(_){}
 location.assign(url);
}

async function shell(title,opts={}){
 const me=await api('/api/auth/me').catch(()=>null);
 if(!me){location.href='/login';return null}
 const app=$('#app');app.innerHTML='';
 const layout=el('div','layout');
 /* sidebar */
 const side=el('aside','sidebar');side.id='sidebar';side.setAttribute('aria-label','主导航');
 side.innerHTML=`<div class="sidebar-head">
   <a class="brand" href="/" aria-label="Tesea 仪表盘"><img src="/static/icons/icon-192.png" alt="" width="32" height="32"><span class="brand-word">Te<span class="grad">sea</span></span></a>
   <button class="icon-btn collapse-btn" id="sidebar-collapse" type="button" aria-pressed="false" title="折叠/展开侧边栏" aria-label="折叠或展开侧边栏">
     <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M15 6l-6 6 6 6"/></svg>
   </button></div>
  <div class="drawer-status" aria-label="状态概览">
   <div class="drawer-status-row"><span>今日播放</span><strong><span data-bind="today-play">0</span> · 命中率 —</strong></div>
   <div class="drawer-status-row"><span>待处理</span><strong data-bind="pending">0</strong></div>
  </div>`;
 const nav=el('nav','nav');
 for(const[key,group,items]of NAV){
  const block=el('div','nav-group-block');block.dataset.navGroup=key;
  if(localStorage.getItem('tesea-nav-'+key)==='0')block.classList.add('is-collapsed');
  const toggle=el('button','nav-group nav-group-toggle',
   `<span class="nav-group-label">${group}</span><span class="dot dot-ok" data-group-dot="${key}" aria-hidden="true"></span><span class="nav-chevron" aria-hidden="true"></span>`);
  toggle.type='button';toggle.setAttribute('aria-expanded',String(!block.classList.contains('is-collapsed')));
  toggle.onclick=()=>{const c=block.classList.toggle('is-collapsed');
   toggle.setAttribute('aria-expanded',String(!c));
   localStorage.setItem('tesea-nav-'+key,c?'0':'1')};
  const list=el('div','nav-group-items');
  for(const[p,label,href,icon]of items){
   const a=el('a',navActive(p)?'active':'',
    `<span class="nav-icon">${icon}</span><span class="nav-label">${label}</span>`);
   if(href==='teseo:'){
    a.href=teseoBase()+'/';
    a.dataset.teseoLink=''; /* teseo_url setting may override href */
    a.title='打开媒体库（Teseo，免登录）';
    a.onclick=e=>{
     if(e.button!==0||e.metaKey||e.ctrlKey||e.shiftKey||e.altKey)return;
     e.preventDefault();
     if(a.dataset.busy)return;a.dataset.busy='1';
     const label=a.querySelector('.nav-label');
     if(label)label.textContent='打开中…';
     gotoTeseo(a.href)};
   }else{a.href=href;a.title=label}
   list.append(a)}
  block.append(toggle,list);nav.append(block)}
 const settings=el('a','nav-standalone'+(page==='settings'?' active':''),
  `<span class="nav-icon">${ICON.sliders}</span><span class="nav-label">设置</span><span class="dot dot-muted" data-drive-dot aria-hidden="true"></span>`);
 settings.href='/settings';settings.title='设置';nav.append(settings);
 side.append(nav);
 const foot=el('div','sidebar-foot',
  `<span class="muted sidebar-user">${esc(me.username)}</span>`);
 const out=el('button','btn btn-ghost btn-sm','退出');
 out.onclick=async()=>{await api('/api/auth/logout',{method:'POST'});location.href='/login'};
 foot.append(out);side.append(foot);
 const overlay=el('div','drawer-overlay');overlay.id='drawer-overlay';
 /* content: topbar + main + footer */
 const content=el('div','content');
 const top=el('header','topbar');
 const group=CRUMB[page]??'';
 top.innerHTML=`
  <button class="icon-btn menu-btn" id="drawer-toggle" type="button" aria-expanded="false" aria-controls="sidebar" aria-label="打开导航菜单">
   <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M4 6h16M4 12h16M4 18h16"/></svg>
  </button>
  <div class="topbar-title"><nav class="breadcrumb" aria-label="面包屑">${group?`<span class="crumb-group">${group}</span>`:''}</nav></div>
  <div class="global-search" id="global-search">
   <button class="icon-btn search-toggle-btn" id="search-toggle" type="button" aria-expanded="false" aria-controls="global-search-box" aria-label="打开搜索">
    <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><circle cx="11" cy="11" r="7"/><path d="M21 21l-4.3-4.3"/></svg>
   </button>
   <div class="global-search-box" id="global-search-box">
    <span class="global-search-icon" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="11" cy="11" r="7"/><path d="M21 21l-4.3-4.3"/></svg></span>
    <input class="global-search-input" id="global-search-input" type="search" placeholder="搜索订阅、归档、任务、设置、播放…" autocomplete="off" role="combobox" aria-expanded="false" aria-controls="global-search-results" aria-label="全局搜索">
    <kbd class="search-kbd" aria-hidden="true">/</kbd>
   </div>
   <div class="global-search-results" id="global-search-results" role="listbox" aria-label="搜索结果" hidden></div>
  </div>
  <button class="icon-btn theme-toggle" id="theme-toggle" type="button" aria-label="切换深色 / 浅色主题" title="切换深色 / 浅色主题">
   <svg class="icon-sun" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" aria-hidden="true"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/></svg>
   <svg class="icon-moon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 12.8A9 9 0 1 1 11.2 3 7 7 0 0 0 21 12.8z"/></svg>
  </button>
  <div class="topbar-badges">
   <a class="tb-badge tb-play" href="/records?kind=play" title="今日播放"><span class="tb-label">今日播放</span><span class="tb-value" data-bind="today-play">0</span><span class="tb-label">命中率</span><span class="tb-value">—</span></a>
   <a class="tb-badge tb-pending" id="tb-pending" href="/" title="待处理计数（归档失败/待转存/待解锁）"><span class="tb-label">待处理</span><span class="tb-value" data-bind="pending">0</span></a>
   <div class="tb-drives" role="group" aria-label="网盘登录状态">
    <a class="tb-drive" href="/settings" title="115 网盘"><span class="dot dot-muted" data-drive="p115_cookie"></span><span>115</span></a>
    <a class="tb-drive" href="/settings" title="光鸭云盘"><span class="dot dot-muted" data-drive="guangya_session"></span><span>光鸭</span></a>
    <a class="tb-drive" href="/settings" title="123 云盘"><span class="dot dot-muted" data-drive="p123_token"></span><span>123</span></a>
   </div>
  </div>`;
 const main=el('main','main');
 if(opts.head!==false){
  const head=el('div','page-head',`<h1 class="page-title">${esc(title)}</h1>`);
  if(opts.headAction)head.append(opts.headAction);
  main.append(head)}
 const body=el('div');main.append(body);
 const footer=el('footer','site-footer',
  `<span>Tesea v${esc(version)}</span><span aria-hidden="true">·</span>
   <button class="footer-link" id="shortcuts-open" type="button">快捷键 <kbd>?</kbd></button>`);
 content.append(top,main,footer);
 layout.append(side,overlay,content);app.append(layout);
 /* shortcuts overlay */
 const shortcuts=el('div','shortcuts-overlay',`
  <div class="shortcuts-card" role="dialog" aria-modal="true" aria-labelledby="shortcuts-title">
   <div class="shortcuts-head"><h2 id="shortcuts-title">键盘快捷键</h2>
    <button class="icon-btn" id="shortcuts-close" type="button" aria-label="关闭快捷键说明">
     <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M6 6l12 12M18 6L6 18"/></svg>
    </button></div>
   <dl class="shortcuts-list">
    <div class="shortcuts-row"><dt><kbd>g</kbd><kbd>d</kbd></dt><dd>仪表盘</dd></div>
    <div class="shortcuts-row"><dt><kbd>g</kbd><kbd>s</kbd></dt><dd>设置</dd></div>
    <div class="shortcuts-row"><dt><kbd>g</kbd><kbd>p</kbd></dt><dd>播放记录</dd></div>
    <div class="shortcuts-row"><dt><kbd>/</kbd></dt><dd>聚焦全局搜索</dd></div>
    <div class="shortcuts-row"><dt><kbd>?</kbd></dt><dd>打开 / 关闭本说明</dd></div>
    <div class="shortcuts-row"><dt><kbd>↑</kbd><kbd>↓</kbd></dt><dd>选择搜索结果</dd></div>
    <div class="shortcuts-row"><dt><kbd>Enter</kbd></dt><dd>打开选中的搜索结果</dd></div>
    <div class="shortcuts-row"><dt><kbd>Esc</kbd></dt><dd>关闭搜索结果 / 本说明 / 抽屉</dd></div>
   </dl></div>`);
 shortcuts.hidden=true;app.append(shortcuts);
 /* drawer / collapse / theme */
 const menuBtn=top.querySelector('#drawer-toggle');
 const setDrawer=open=>{document.body.classList.toggle('drawer-open',open);
  menuBtn.setAttribute('aria-expanded',String(open))};
 menuBtn.onclick=()=>setDrawer(!document.body.classList.contains('drawer-open'));
 overlay.onclick=()=>setDrawer(false);
 side.querySelectorAll('a').forEach(a=>a.addEventListener('click',()=>setDrawer(false)));
 side.querySelector('#sidebar-collapse').onclick=()=>{
  const c=document.documentElement.classList.toggle('sidebar-collapsed');
  localStorage.setItem('tesea-sidebar-collapsed',c?'1':'0')};
 top.querySelector('#theme-toggle').onclick=()=>{
  const next=document.documentElement.dataset.theme==='light'?'dark':'light';
  document.documentElement.dataset.theme=next;
  localStorage.setItem('tesea-theme',next);
  const meta=document.querySelector('meta[name="theme-color"]');
  if(meta)meta.setAttribute('content',next==='light'?'#f4f6fb':'#0a101e')};
 footer.querySelector('#shortcuts-open').onclick=()=>shortcuts.hidden=false;
 shortcuts.querySelector('#shortcuts-close').onclick=()=>shortcuts.hidden=true;
 shortcuts.addEventListener('click',e=>{if(e.target===shortcuts)shortcuts.hidden=true});
 /* topbar search: pages + media items */
 const searchBox=top.querySelector('#global-search');
 const input=top.querySelector('#global-search-input');
 const results=top.querySelector('#global-search-results');
 const searchToggle=top.querySelector('#search-toggle');
 searchToggle.onclick=()=>{const open=searchBox.classList.toggle('is-open');
  searchToggle.setAttribute('aria-expanded',String(open));if(open)input.focus()};
 let activeIdx=-1,deb=null;
 const closeResults=()=>{results.hidden=true;input.setAttribute('aria-expanded','false');activeIdx=-1};
 const renderResults=(pagesFound,items)=>{
  results.innerHTML='';activeIdx=-1;
  if(!pagesFound.length&&!items.length){
   results.innerHTML='<div class="search-empty">无结果</div>'}
  if(pagesFound.length){results.append(el('div','search-group-label','页面'));
   pagesFound.forEach(([label,href])=>{
    const a=el('a','search-item',`<span class="search-item-title">${esc(label)}</span>`);
    a.href=href;a.setAttribute('role','option');results.append(a)})}
  if(items.length){results.append(el('div','search-group-label','媒体'));
   items.forEach(it=>{
    const a=el('a','search-item',
     `<span class="search-item-title">${esc(it.name)}</span><span class="search-item-subtitle">${it.year||''}${it.episode_count?' · '+it.episode_count+' 集':''}</span>`);
    a.href='/item?id='+it.id;a.setAttribute('role','option');results.append(a)})}
  results.hidden=false;input.setAttribute('aria-expanded','true')};
 input.addEventListener('input',()=>{clearTimeout(deb);
  const q=input.value.trim();if(!q){closeResults();return}
  deb=setTimeout(async()=>{
   const pagesFound=SEARCH_PAGES.filter(([l])=>l.includes(q));
   let items=[];
   try{const d=await api('/api/media/items?limit=8&search='+encodeURIComponent(q));
    items=d.items||[]}catch(e){}
   if(input.value.trim()===q)renderResults(pagesFound,items)},220)});
 input.addEventListener('keydown',e=>{
  const opts=[...results.querySelectorAll('.search-item')];
  if(e.key==='ArrowDown'||e.key==='ArrowUp'){e.preventDefault();if(!opts.length)return;
   activeIdx=(activeIdx+(e.key==='ArrowDown'?1:-1)+opts.length)%opts.length;
   opts.forEach((o,i)=>o.classList.toggle('is-active',i===activeIdx));
   opts[activeIdx].scrollIntoView({block:'nearest'})}
  else if(e.key==='Enter'&&activeIdx>=0&&opts[activeIdx]){location.href=opts[activeIdx].href}
  else if(e.key==='Escape'){closeResults();input.blur()}});
 document.addEventListener('click',e=>{if(!searchBox.contains(e.target))closeResults()});
 /* keyboard shortcuts */
 let gPending=false;
 document.addEventListener('keydown',e=>{
  const tag=(e.target.tagName||'').toLowerCase();
  if(e.key==='Escape'){setDrawer(false);shortcuts.hidden=true;closeResults();return}
  if(tag==='input'||tag==='textarea'||tag==='select'||e.metaKey||e.ctrlKey||e.altKey)return;
  if(e.key==='/'){e.preventDefault();
   if(window.innerWidth<=860){searchBox.classList.add('is-open')}input.focus()}
  else if(e.key==='?'){shortcuts.hidden=!shortcuts.hidden}
  else if(e.key==='g'){gPending=true;setTimeout(()=>gPending=false,800)}
  else if(gPending){gPending=false;
   if(e.key==='d')location.href='/';
   else if(e.key==='s')location.href='/settings';
   else if(e.key==='p')location.href='/records?kind=play'}});
 /* badges + dots from real status */
 loadStatus().then(s=>{if(!s)return;
  document.querySelectorAll('[data-bind="today-play"]').forEach(n=>n.textContent=s.today_play??0);
  document.querySelectorAll('[data-bind="pending"]').forEach(n=>n.textContent=s.pending_total??0);
  const pending=top.querySelector('#tb-pending');
  if(pending)pending.classList.toggle('is-alert',(s.pending_total||0)>0);
  const warnGroups=(s.pending_total||0)>0?['overview','tesee','archive']:[];
  document.querySelectorAll('[data-group-dot]').forEach(d=>{
   d.className='dot '+(warnGroups.includes(d.dataset.groupDot)?'dot-warn':'dot-ok')})});
 loadSettings().then(entries=>{
  const byKey={};(entries||[]).forEach(e=>byKey[e.key]=e);
  let anyMissing=false;
  document.querySelectorAll('[data-drive]').forEach(d=>{
   const set=byKey[d.dataset.drive]&&byKey[d.dataset.drive].has_value;
   if(!set)anyMissing=true;
   d.className='dot '+(set?'dot-ok':'dot-warn');
   d.parentElement.title+='：'+(set?'已设置':'未设置')});
  const sd=document.querySelector('[data-drive-dot]');
  if(sd)sd.className='dot '+(anyMissing?'dot-warn':'dot-ok');
  const tu=byKey.teseo_url&&byKey.teseo_url.value;
  if(tu)document.querySelectorAll('[data-teseo-link]').forEach(a=>a.href=tu);
 }).catch(()=>{});
 return body;
}
function tabs(body,defs,onPick,initial){const bar=el('div','tabs');
 let cur=initial&&defs.some(d=>d[0]===initial)?initial:defs[0][0];
 for(const[v,label]of defs){const b=el('button','btn btn-sm'+(v===cur?' is-active':''),label);
  b.onclick=()=>{cur=v;[...bar.children].forEach(x=>x.classList.toggle('is-active',x===b));onPick(v)};bar.append(b)}
 body.append(bar);return cur}
function subnav(body,defs,current){const bar=el('div','btn-row subnav');
 for(const[v,label,href]of defs){const a=el('a','btn btn-sm'+(v===current?' btn-primary':''),label);
  a.href=href;if(v===current)a.setAttribute('aria-current','page');bar.append(a)}
 body.append(bar);return bar}
const SUBS_TABS=[['subs','订阅','/subs'],['rules','规则','/subs?tab=rules'],
 ['scan','缺集扫描','/subs?tab=scan'],['radar','雷达','/subs?tab=radar'],
 ['settings','追更设置','/subs?tab=settings']];
const PT_TABS=[['search','搜索','/pt'],['subs','订阅','/pt?tab=subs'],
 ['settings','站点设置','/pt?tab=settings']];
const RECORDS_TABS=[['transfer','转存','/records?kind=transfer'],
 ['unlock','解锁记录','/records?kind=unlock']];
const RAPID_TABS=[['tasks','秒传任务','/rapid'],['codes','秒传码','/rapid?tab=codes'],
 ['clean','清理任务','/rapid?tab=clean'],['account','115 账号','/rapid?tab=account']];
function sectionCard(title){const c=el('div','card');c.innerHTML=`<h2>${esc(title)}</h2>`;return c}
function recCard(title,meta,ops,path){const c=el('div','rec');
 c.innerHTML=`<div class="t">${esc(title)}</div><div class="m">${meta}</div>`+
  (path?`<div class="path" title="${esc(path)}">${esc(path)}</div>`:'');
 if(ops&&ops.length){const o=el('div','ops');ops.forEach(b=>o.append(b));c.append(o)}return c}
const opBtn=(label,fn,cls)=>{const b=el('button','btn btn-sm'+(cls?' '+cls:''),label);b.onclick=fn;return b};
const STATUS_LABEL={ok:'正常',done:'完成',success:'完成',failed:'失败',error:'失败',
 pending:'待处理',following:'追更中',paused:'已暂停',completed:'已完成',
 unlocked:'已解锁',rejected:'已拒绝',running:'运行中',skipped:'跳过',
 archived:'已归档',transferred:'已转存',start:'开始',stopped:'停止',progress:'播放中',
 unavailable:'不可用',never:'未扫描'};
const statusTag=s=>{const ok=['ok','done','success','unlocked','following','completed','archived','transferred','start'].includes(s);
 const bad=['failed','error','rejected','unavailable'].includes(s);
 return `<span class="tag ${ok?'ok':bad?'bad':'warn'}">${esc(STATUS_LABEL[s]||s||'—')}</span>`};

/* poster card (Tesee .media-card) with episode-count badge toggle */
function posterCard(it){
 const a=el('a','media-card-link');a.href='/item?id='+it.id;a.setAttribute('aria-label',it.name||'');
 const n=it.type==='series'?(badgeMode()==='unplayed'?it.unplayed_count:it.episode_count):0;
 const pct=it.runtime_ticks&&it.position_ticks?
  Math.min(100,Math.round(it.position_ticks/it.runtime_ticks*100)):0;
 a.innerHTML=`<span class="media-poster-wrap">
   <span class="media-poster-fallback" aria-hidden="true">${esc((it.name||'?').slice(0,1))}</span>
   ${it.poster_url?`<img class="media-poster" loading="lazy" decoding="async" src="${esc(it.poster_url)}" alt="${esc(it.name||'')} 海报" onerror="this.classList.add('is-broken')">`:''}
   ${it.played?'<span class="badge badge-ok media-played-badge">已播</span>':''}
   ${n?`<span class="media-count-badge">${n}</span>`:''}
   ${pct?`<span class="media-progress" aria-hidden="true"><span class="media-progress-fill" style="width:${pct}%"></span></span>`:''}
  </span>
  <span class="media-card-body">
   <span class="media-card-title">${esc(it.name)}</span>
   <span class="media-card-meta">${it.year||''}${it.community_rating?' · <span class="media-rating">★ '+Number(it.community_rating).toFixed(1)+'</span>':''}</span>
  </span>`;
 const card=el('article','media-card');card.append(a);return card;
}
const badgeBtn=onToggle=>{
 const b=el('button','btn btn-sm','角标：'+(badgeMode()==='unplayed'?'未看集数':'总集数'));
 b.onclick=()=>{localStorage.setItem('badge',badgeMode()==='unplayed'?'total':'unplayed');
  b.textContent='角标：'+(badgeMode()==='unplayed'?'未看集数':'总集数');onToggle()};
 return b};

/* ---------- auth ---------- */
async function authPage(setup){
 const st=await api('/api/auth/status').catch(()=>({}));
 if(setup&&!st.setup_required){location.href='/login';return}
 if(!setup&&st.setup_required){location.href='/setup';return}
 if(st.authenticated&&!setup){location.href='/';return}
 const app=$('#app');
 app.innerHTML=`<div class="auth-body"><div class="auth-card">
  <div class="auth-badge"><img src="/static/icons/icon-192.png" alt=""><span class="auth-word">Te<span class="grad">sea</span></span></div>
  <form class="form" id="auth-form">
   <label>用户名<input type="text" id="u" autocomplete="username"></label>
   <label>密码<input type="password" id="p" autocomplete="${setup?'new-password':'current-password'}"></label>
   ${setup?'':'<label class="auth-check"><input type="checkbox" id="r" checked>记住我</label>'}
   <button class="btn btn-primary btn-block" type="submit" id="go">${setup?'创建管理员':'登录'}</button>
  </form>
  <p class="auth-version">Tesea v${esc(version)}</p></div></div>`;
 const saved=localStorage.getItem('username');if(saved)$('#u').value=saved;
 $('#auth-form').addEventListener('submit',async e=>{e.preventDefault();
  try{
   await api(setup?'/api/auth/setup':'/api/auth/login',{method:'POST',
    body:JSON.stringify({username:$('#u').value.trim(),password:$('#p').value,
     remember:setup?true:$('#r').checked})});
   localStorage.setItem('username',$('#u').value.trim());location.href='/';
  }catch(err){toast(err.message)}});
}

