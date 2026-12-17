'use strict';
/* Tesea Web UI — 0.7.27 redesign: desktop top command bar +
   horizontal grouped topnav (no left sidebar), mobile brand
   bar + bottom tab bar + drawer for the full nav tree.
   Nav groups/order/copy unchanged （概览/追更/归档/播放/工具 +
   设置 standalone); compact cards, local time MM-DD HH:MM:SS. */
const $=s=>document.querySelector(s), el=(t,c,h)=>{const e=document.createElement(t);if(c)e.className=c;if(h!=null)e.innerHTML=h;return e};
const esc=s=>String(s??'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const page=document.body.dataset.page||'', version=document.body.dataset.version||'', assetV=document.body.dataset.assetV||'';
const iconURL=n=>'/static/icons/'+n+(assetV?'?v='+assetV:'');
const qs=new URLSearchParams(location.search);
/* toast: error variant, same-message dedupe (repeat clicks /
   poll failures used to stack identical toasts), cap 4. */
function toast(m,kind){const root=$('#toast-root');if(!root)return;
 const msg=String(m??'');
 const dup=[...root.children].find(t=>t.dataset.msg===msg&&!t.classList.contains('is-leaving'));
 if(dup){const n=(+dup.dataset.count||1)+1;dup.dataset.count=n;
  dup.querySelector('span').textContent=msg+(n>1?' ×'+n:'');return}
 while(root.children.length>=4)root.firstChild.remove();
 const t=el('div','toast'+(kind==='error'?' toast-error':''),`<span>${esc(msg)}</span>`);
 t.dataset.msg=msg;t.dataset.count=1;root.append(t);
 setTimeout(()=>{t.classList.add('is-leaving');setTimeout(()=>t.remove(),220)},
  kind==='error'?4200:2600)}
const toastError=m=>toast(m,'error');
async function api(path,opt={}){
 const{timeout=30000,signal:outerSignal,...rest}=opt;
 const ctl=new AbortController();let timedOut=false;
 const timer=timeout>0?setTimeout(()=>{timedOut=true;ctl.abort()},timeout):null;
 if(outerSignal){if(outerSignal.aborted)ctl.abort();
  else outerSignal.addEventListener('abort',()=>ctl.abort(),{once:true})}
 let r;try{r=await fetch(path,{headers:{'Content-Type':'application/json'},...rest,signal:ctl.signal})}
 catch(e){if(timedOut)throw new Error('请求超时，请重试');throw e}
 finally{if(timer)clearTimeout(timer)}
 if(r.status===401&&page!=='login'&&page!=='setup'){location.href='/login';throw new Error('未登录')}
 const txt=await r.text();let data=null;try{data=JSON.parse(txt)}catch(e){}
 if(!r.ok){const err=new Error((data&&data.error)||('HTTP '+r.status));
  err.status=r.status;err.data=data;throw err}
 return data}
/* three-state helpers: loading / error(+retry) / empty are
   distinct; a failed fetch must never render as empty/default. */
const loadingState=(t='加载中…')=>emptyState(t,true);
function errorState(msg,retry){
 const wrap=el('div','empty-state empty-state-sm');
 wrap.append(el('p','empty-state-title','加载失败：'+String(msg||'未知错误')));
 if(retry){const b=el('button','btn btn-sm','重试');b.type='button';
  b.onclick=()=>{b.disabled=true;Promise.resolve().then(retry).catch(e=>toastError(e.message))};
  wrap.append(b)}
 return wrap}
const makeSeq=()=>{let n=0;return{next:()=>++n,current:v=>v===n,invalidate:()=>++n}};
/* busy(): plain-button async handler wrapper — disables while
   running (double-click guard), surfaces errors as toast,
   restores unless handler marked btn.dataset.done. */
function onBusy(btn,fn){btn.onclick=async e=>{
 if(btn.disabled||btn.dataset.busy)return;
 btn.dataset.busy='1';btn.disabled=true;btn.setAttribute('aria-busy','true');
 try{await fn(e)}catch(err){toastError(err.message)}
 finally{delete btn.dataset.busy;btn.removeAttribute('aria-busy');
  if(!btn.dataset.done)btn.disabled=false}};
 return btn}
const fmtTime=s=>{if(!s)return'—';const d=new Date(s);if(isNaN(d))return'—';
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
   ['media','媒体库','media:',ICON.film]]],
 ['tesee','追更',[
   ['subs','发现订阅','/subs?tab=discover',ICON.compass],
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
const CRUMB={'':'概览',discover:'追更',media:'概览',item:'概览',libraries:'播放',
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
const SEARCH_PAGES=[['仪表盘','/'],['发现订阅','/subs?tab=discover'],['媒体库','/media'],
 ['我的订阅','/subs'],['PT','/pt'],['签到','/checkin'],['记录','/records'],
 ['归档任务','/tasks'],['历史','/records?kind=archive'],['下载','/downloads'],
 ['字幕补全','/subtitles'],['识别测试','/recognize'],
 ['播放记录','/records?kind=play'],['直链缓存','/cache'],
 ['媒体库管理','/libraries'],['115 秒传','/rapid'],['助手','/ai'],
 ['备份','/backup'],['全局日志','/logs'],['设置','/settings']];

/* /media entries jump straight to Tesea (2026-12-15 A组):
   dashboard/search/play links used to land on the /media
   intermediate card first. Delegated so every current and
   future a[href="/media"] is covered; modified clicks keep
   native behaviour (open /media in a new tab still works). */
document.addEventListener('click',e=>{
 const a=e.target.closest&&e.target.closest('a[href="/media"]');
 if(!a||e.button!==0||e.metaKey||e.ctrlKey||e.shiftKey||e.altKey)return;
 e.preventDefault();gotoMedia()});
let statusPromise=null;
const loadStatus=()=>statusPromise||(statusPromise=api('/api/system-status')
 .catch(()=>{statusPromise=null;return null}));
/* Settings list is fetched by shell (drive dots) and again by
   settings/checkin/subs pages; share one in-flight/result promise
   per page load. Invalidated after a settings save. */
let settingsPromise=null;
/* Settings load failure must NOT resolve to []: pages would
   render default switch states (e.g. PT shown on) that the
   operator could save over the real values. Reject instead;
   callers render an error state. Cache clears so retry works. */
const loadSettings=()=>settingsPromise||(settingsPromise=api('/api/settings')
 .catch(e=>{settingsPromise=null;throw e}));
const invalidateSettings=()=>{settingsPromise=null};

/* 媒体库入口：同主机 8320 同页直跳。会话 cookie 按主机作用域
   （不分端口），8220 登录态在 8320 直接有效，无需令牌交换；
   同页跳转是因为飞牛 App 内置浏览器会吞 window.open('_blank')。
   media_url 设置可覆盖同主机 :8320 默认地址。 */
const mediaBase=()=>`${location.protocol}//${location.hostname}:8320`;
async function gotoMedia(target){
 let base=(target||'').replace(/\/+$/,'');
 if(!base){
  base=mediaBase();
  try{const entries=await Promise.race([loadSettings(),
    new Promise((_,rej)=>setTimeout(()=>rej(new Error('timeout')),1500))]);
   const tu=(entries||[]).find(e=>e.key==='media_url');
   if(tu&&tu.value)base=String(tu.value).replace(/\/+$/,'')}catch(_){}}
 location.assign(base+'/');
}

/* Nav link builder shared by the desktop topnav, the mobile
   drawer and (for 媒体库） the bottom tab bar. 媒体库 jumps to
   Tesea same-page via gotoMedia (see above). */
function navLink(p,label,href,icon){
 const a=el('a',navActive(p)?'active':'',
  `<span class="nav-icon">${icon}</span><span class="nav-label">${label}</span>`);
 if(href==='media:'){
  a.href=mediaBase()+'/';
  a.dataset.mediaLink=''; /* media_url setting may override href */
  a.title='打开媒体库';
  a.onclick=e=>{
   if(e.button!==0||e.metaKey||e.ctrlKey||e.shiftKey||e.altKey)return;
   e.preventDefault();
   if(a.dataset.busy)return;a.dataset.busy='1';
   const lab=a.querySelector('.nav-label');
   if(lab)lab.textContent='打开中…';
   gotoMedia(a.href);
   setTimeout(()=>{delete a.dataset.busy;
    const l2=a.querySelector('.nav-label');if(l2)l2.textContent=label},3000)};
 }else{a.href=href;a.title=label}
 return a;
}
/* One NAV tree, two presentations (0.7.27 redesign): desktop
   renders it as a horizontal topnav (group clusters separated
   by dividers, labels on wide screens); mobile keeps it as the
   collapsible drawer behind the tab bar's 更多. */
function buildNav(mode){
 const nav=el('nav','nav');
 for(const[key,group,items]of NAV){
  const block=el('div','nav-group-block');block.dataset.navGroup=key;
  if(mode==='drawer'&&localStorage.getItem('tesea-nav-'+key)==='0')
   block.classList.add('is-collapsed');
  const head=mode==='drawer'?el('button','nav-group nav-group-toggle'):el('span','nav-group');
  head.innerHTML=`<span class="nav-group-label">${group}</span><span class="dot dot-ok" data-group-dot="${key}" aria-hidden="true"></span>`+
   (mode==='drawer'?'<span class="nav-chevron" aria-hidden="true"></span>':'');
  if(mode==='drawer'){
   head.type='button';
   head.setAttribute('aria-expanded',String(!block.classList.contains('is-collapsed')));
   head.onclick=()=>{const c=block.classList.toggle('is-collapsed');
    head.setAttribute('aria-expanded',String(!c));
    localStorage.setItem('tesea-nav-'+key,c?'0':'1')}};
  const list=el('div','nav-group-items');
  for(const[p,label,href,icon]of items)list.append(navLink(p,label,href,icon));
  block.append(head,list);nav.append(block)}
 const settings=el('a','nav-standalone'+(page==='settings'?' active':''),
  `<span class="nav-icon">${ICON.sliders}</span><span class="nav-label">设置</span><span class="dot dot-muted" data-drive-dot aria-hidden="true"></span>`);
 settings.href='/settings';settings.title='设置';nav.append(settings);
 return nav;
}

async function shell(title,opts={}){
 const me=await api('/api/auth/me').catch(()=>null);
 if(!me){location.href='/login';return null}
 const app=$('#app');app.innerHTML='';
 if(!me.is_admin&&!['media','item','play'].includes(page)){
  /* Non-admin: management pages/APIs are admin-only; showing
     the full nav only produced 403 pages. Point at the media
     web UI instead (same-page jump, Feiniu browser safe). */
  const card=el('div','card');
  card.innerHTML='<h2>媒体库</h2>';
  card.append(el('p','muted','当前账号（'+esc(me.username||'')+'）为普通用户，管理功能仅管理员可用。请在媒体库中浏览和播放。'));
  const row=el('div','btn-row');
  const go=el('button','btn btn-primary','打开媒体库');
  go.onclick=()=>gotoMedia();
  const out=el('button','btn','退出登录');
  out.onclick=async()=>{await api('/api/auth/logout',{method:'POST'}).catch(()=>{});location.href='/login'};
  row.append(go,out);card.append(row);app.append(card);
  return null}
 const layout=el('div','layout');
 const group=CRUMB[page]??'';
 /* header: brand bar + horizontal topnav (desktop). On mobile
    the topnav hides and navigation moves to the bottom tab
    bar + drawer. */
 const top=el('header','topbar');
 top.innerHTML=`
  <div class="topbar-row">
  <button class="icon-btn menu-btn" id="drawer-toggle" type="button" aria-expanded="false" aria-controls="sidebar" aria-label="打开导航菜单">
   <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M4 6h16M4 12h16M4 18h16"/></svg>
  </button>
  <a class="brand" href="/" aria-label="Tesea 仪表盘"><img src="${iconURL('icon-192.png')}" alt="" width="34" height="34"><span class="brand-word">Te<span class="grad">sea</span></span></a>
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
  <div class="topbar-badges">
   <a class="tb-badge tb-play" href="/records?kind=play" title="今日播放"><span class="tb-label">今日播放</span><span class="tb-value" data-bind="today-play">0</span></a>
   <a class="tb-badge tb-pending" id="tb-pending" href="/" title="待处理计数（归档失败/待转存/待解锁）"><span class="tb-label">待处理</span><span class="tb-value" data-bind="pending">0</span></a>
   <div class="tb-drives" role="group" aria-label="网盘登录状态">
    <a class="tb-drive" href="/settings" title="115 网盘"><span class="dot dot-muted" data-drive="p115_cookie"></span><span>115</span></a>
    <a class="tb-drive" href="/settings" title="光鸭云盘"><span class="dot dot-muted" data-drive="guangya_session"></span><span>光鸭</span></a>
    <a class="tb-drive" href="/settings" title="123 云盘"><span class="dot dot-muted" data-drive="p123_token"></span><span>123</span></a>
   </div>
  </div>
  <button class="icon-btn theme-toggle" id="theme-toggle" type="button" aria-label="切换深色 / 浅色主题" title="切换深色 / 浅色主题">
   <svg class="icon-sun" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" aria-hidden="true"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/></svg>
   <svg class="icon-moon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 12.8A9 9 0 1 1 11.2 3 7 7 0 0 0 21 12.8z"/></svg>
  </button>
  <div class="topbar-user"><span class="muted sidebar-user">${esc(me.username)}</span><button class="btn btn-ghost btn-sm" id="logout-btn" type="button">退出</button></div>
  </div>`;
 const topnav=el('div','topnav');
 const topnavInner=el('div','topnav-inner');
 topnavInner.append(buildNav('top'));
 topnav.append(topnavInner);
 top.append(topnav);
 /* mobile drawer: full nav tree + status + account */
 const side=el('aside','sidebar');side.id='sidebar';side.setAttribute('aria-label','主导航');
 side.innerHTML=`<div class="sidebar-head">
   <a class="brand" href="/" aria-label="Tesea 仪表盘"><img src="${iconURL('icon-192.png')}" alt="" width="32" height="32"><span class="brand-word">Te<span class="grad">sea</span></span></a>
  </div>
  <div class="drawer-status" aria-label="状态概览">
   <div class="drawer-status-row"><span>今日播放</span><strong data-bind="today-play">0</strong></div>
   <div class="drawer-status-row"><span>待处理</span><strong data-bind="pending">0</strong></div>
  </div>`;
 side.append(buildNav('drawer'));
 const foot=el('div','sidebar-foot',
  `<span class="muted sidebar-user">${esc(me.username)}</span>`);
 const out=el('button','btn btn-ghost btn-sm','退出');
 foot.append(out);side.append(foot);
 const doLogout=async()=>{await api('/api/auth/logout',{method:'POST'});location.href='/login'};
 out.onclick=doLogout;
 top.querySelector('#logout-btn').onclick=doLogout;
 const overlay=el('div','drawer-overlay');overlay.id='drawer-overlay';
 /* content: main + footer (full width, no left rail) */
 const content=el('div','content');
 const main=el('main','main');
 if(opts.head!==false){
  const head=el('div','page-head',`<h1 class="page-title">${esc(title)}</h1>`);
  if(opts.headAction)head.append(opts.headAction);
  main.append(head)}
 const body=el('div');main.append(body);
 const footer=el('footer','site-footer',
  `<span>Tesea v${esc(version)}</span><span aria-hidden="true">·</span>
   <button class="footer-link" id="shortcuts-open" type="button">快捷键 <kbd>?</kbd></button>`);
 content.append(main,footer);
 /* mobile bottom tab bar: primary destinations + 更多 drawer */
 const tabbar=el('nav','tabbar');tabbar.setAttribute('aria-label','底部导航');
 const tabDefs=[['','仪表盘','/',ICON.grid],['subs','发现订阅','/subs?tab=discover',ICON.compass],
  ['media','媒体库','media:',ICON.film],['records','记录','/records',ICON.swap]];
 let tabActive=false;
 for(const[p,label,href,icon]of tabDefs){
  const a=navLink(p,label,href,icon);a.className='tab-item'+(navActive(p)?' active':'');
  if(navActive(p))tabActive=true;
  tabbar.append(a)}
 const more=el('button','tab-item'+(tabActive?'':' active'),
  `<span class="nav-icon">${svg('<circle cx="5" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="19" cy="12" r="1.6"/>')}</span><span class="nav-label">更多</span>`);
 more.type='button';more.setAttribute('aria-controls','sidebar');
 more.setAttribute('aria-label','打开全部导航');
 tabbar.append(more);
 layout.append(top,side,overlay,content,tabbar);app.append(layout);
 /* keep the active topnav entry visible when the row scrolls */
 const activeTop=topnav.querySelector('a.active');
 if(activeTop&&window.innerWidth>860)
  activeTop.scrollIntoView({inline:'center',block:'nearest'});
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
 /* drawer / theme */
 const menuBtn=top.querySelector('#drawer-toggle');
 const setDrawer=open=>{document.body.classList.toggle('drawer-open',open);
  menuBtn.setAttribute('aria-expanded',String(open))};
 menuBtn.onclick=()=>setDrawer(!document.body.classList.contains('drawer-open'));
 more.onclick=()=>setDrawer(!document.body.classList.contains('drawer-open'));
 overlay.onclick=()=>setDrawer(false);
 side.querySelectorAll('a').forEach(a=>a.addEventListener('click',()=>setDrawer(false)));
 top.querySelector('#theme-toggle').onclick=()=>{
  const next=document.documentElement.dataset.theme==='light'?'dark':'light';
  document.documentElement.dataset.theme=next;
  localStorage.setItem('tesea-theme',next);
  const meta=document.querySelector('meta[name="theme-color"]');
  if(meta)meta.setAttribute('content',next==='light'?'#faf6ef':'#100d0a')};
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
  document.querySelectorAll('[data-drive-dot]').forEach(sd=>{
   sd.className='dot '+(anyMissing?'dot-warn':'dot-ok')});
  const tu=byKey.media_url&&byKey.media_url.value;
  if(tu)document.querySelectorAll('[data-media-link]').forEach(a=>a.href=tu);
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
const SUBS_TABS=[['discover','发现','/subs?tab=discover'],['subs','我的订阅','/subs'],['rules','规则','/subs?tab=rules'],
 ['scan','缺集扫描','/subs?tab=scan'],['radar','雷达','/subs?tab=radar'],
 ['settings','追更设置','/subs?tab=settings']];
const PT_TABS=[['search','搜索','/pt'],['subs','订阅','/pt?tab=subs'],
 ['settings','站点设置','/pt?tab=settings']];
const RECORDS_TABS=[['transfer','转存','/records?kind=transfer'],
 ['unlock','解锁记录','/records?kind=unlock']];
const RAPID_TABS=[['tasks','秒传任务','/rapid'],['account','115 账号','/rapid?tab=account']];
function sectionCard(title){const c=el('div','card');c.innerHTML=`<h2>${esc(title)}</h2>`;return c}
function recCard(title,meta,ops,path){const c=el('div','rec');
 c.innerHTML=`<div class="t">${esc(title)}</div><div class="m">${meta}</div>`+
  (path?`<div class="path" title="${esc(path)}">${esc(path)}</div>`:'');
 if(ops&&ops.length){const o=el('div','ops');ops.forEach(b=>o.append(b));c.append(o)}return c}
/* opBtn: disable while the (async) handler runs — double
   clicks used to double-fire scan/transfer/unlock/check-in
   requests. Handlers that disable themselves still work;
   re-enable happens after settle either way. */
const opBtn=(label,fn,cls)=>{const b=el('button','btn btn-sm'+(cls?' '+cls:''),label);
 b.type='button';
 b.onclick=async e=>{if(b.disabled||b.dataset.busy)return;
  b.dataset.busy='1';b.disabled=true;b.setAttribute('aria-busy','true');
  try{await fn(e)}catch(err){toastError(err.message)}
  finally{delete b.dataset.busy;b.removeAttribute('aria-busy');
   /* dataset.done: one-shot action completed (e.g. 已订阅） —
      stay disabled instead of re-arming a duplicate submit. */
   if(!b.dataset.done)b.disabled=false}};
 return b};
const STATUS_LABEL={ok:'正常',done:'完成',success:'完成',failed:'失败',error:'失败',
 pending:'待处理',following:'追更中',paused:'已暂停',completed:'已完成',
 unlocked:'已解锁',rejected:'已拒绝',running:'运行中',skipped:'跳过',
 archived:'已归档',transferred:'已转存',start:'开始',stopped:'停止',progress:'播放中',
 unavailable:'不可用',never:'未扫描',needs_confirm:'待确认',idle:'空闲',
 waiting:'等待中',queued:'排队中',downloading:'下载中',seeding:'做种中',
 checking:'检查中',partial:'部分完成',missing:'缺失',open:'待处理',
 inflight:'进行中',dismissed:'已关闭',repaired:'已修复',cleaned:'已清理',
 not_found:'未找到',vetoed:'已否决',pushed:'已推送',added:'已添加',
 already:'已存在',direct:'302 直链',
 proxy:'代理转发',fallback:'直链失败回退',valid:'有效',expired:'已过期',
 disabled:'已禁用',enabled:'已启用',unknown:'未知',
 cancelled:'已取消',timeout:'超时',pause:'暂停',stop:'停止',dry_run:'试运行',
 skipped_conflict:'冲突跳过',throttled:'已节流',unmatched:'未匹配',
 planned:'已规划',gate_closed:'门控关闭',gate_paused:'门控暂停',
 not_configured:'未配置',unsupported:'不支持',invalid_link:'链接无效',
 parse_failed:'解析失败',unlock_failed:'解锁失败',
 transfer_failed:'转存失败',skipped_success:'今日已完成',
 skipped_wait:'等待重试',skipped_exhausted:'今日次数已满',
 needs_login:'需登录',accepted:'已接受',reused:'复用链接',
 charged_no_link:'已扣·无链接'};
/* Unknown statuses render 未知状态， never the raw English code
   (raw value stays in title for debugging). */
const statusTag=s=>{const ok=['ok','done','success','unlocked','following','completed','archived','transferred','start','valid','enabled','pushed','added'].includes(s);
 const bad=['failed','error','rejected','unavailable','expired','missing','timeout'].includes(s);
 return `<span class="tag ${ok?'ok':bad?'bad':'warn'}"${s&&!STATUS_LABEL[s]?` title="${esc(s)}"`:''}>${esc(STATUS_LABEL[s]||(s?'未知状态':'—'))}</span>`};
const LIB_TYPE_LABEL={movies:'电影',tvshows:'剧集',homevideos:'家庭视频',mixed:'混合',music:'音乐'};
const libTypeLabel=t=>LIB_TYPE_LABEL[t]||'其他';
const KIND_LABEL={transfer:'转存',unlock:'解锁',archive:'归档',play:'播放',
 job:'任务',scan:'扫描',checkin:'签到','pt-checkin':'PT 签到',qb:'qB 归档',
 moved_strm_missing:'归档文件缺失',orphan:'孤儿记录'};
const kindLabel=k=>KIND_LABEL[k]||'其他';
const SOURCE_LABEL={hdhaven:'HDHaven',re0:'影巢',jying:'聚影',radar:'雷达',
 p115:'115',guangya:'光鸭',p123:'123',pt:'PT',manual:'手动'};
const sourceLabel=s=>SOURCE_LABEL[s]||s||'';
const ITEM_TYPE_LABEL={movie:'电影',series:'剧集',season:'季',episode:'集',video:'视频'};
const itemTypeLabel=t=>ITEM_TYPE_LABEL[t]||'其他';

/* poster card (Tesee .media-card) with episode-count badge toggle */
function posterCard(it){
 const a=el('a','media-card-link');a.href='/item?id='+it.id;a.setAttribute('aria-label',it.name||'');
 const n=it.type==='series'?(badgeMode()==='unplayed'?it.unplayed_count:it.episode_count)
  :it.type==='season'?it.child_count:0;
 const pct=it.runtime_ticks&&it.position_ticks?
  Math.min(100,Math.round(it.position_ticks/it.runtime_ticks*100)):0;
 a.innerHTML=`<span class="media-poster-wrap">
   <span class="media-poster-fallback" aria-hidden="true">${esc((it.name||'?').slice(0,1))}</span>
   ${it.poster_url?`<img class="media-poster" loading="lazy" decoding="async" src="${esc(it.poster_url)}" alt="${esc(it.name||'')} 海报" onerror="this.classList.add('is-broken')">`:''}
   ${it.played?'<span class="badge badge-ok media-played-badge">已播</span>':''}
   ${n?`<span class="media-count-badge${badgeMode()==='unplayed'&&it.type==='series'?' media-count-badge-unplayed':''}" title="${badgeMode()==='unplayed'&&it.type==='series'?'未看':'已入库'} ${n} 集">${badgeMode()==='unplayed'&&it.type==='series'?'未看':''}${n}集</span>`:''}
   ${pct?`<span class="media-progress" aria-hidden="true"><span class="media-progress-fill" style="width:${pct}%"></span></span>`:''}
  </span>
  <span class="media-card-body">
   <span class="media-card-title">${esc(it.name)}</span>
   <span class="media-card-meta">${it.year||''}${it.community_rating?' · <span class="media-rating">★ '+Number(it.community_rating).toFixed(1)+'</span>':''}</span>
  </span>`;
 const card=el('article','media-card');card.append(a);return card;
}
const badgeBtn=onToggle=>{
 const b=el('button','btn btn-sm','角标：'+(badgeMode()==='unplayed'?'未看集数':'入库集数'));
 b.onclick=()=>{localStorage.setItem('badge',badgeMode()==='unplayed'?'total':'unplayed');
  b.textContent='角标：'+(badgeMode()==='unplayed'?'未看集数':'入库集数');onToggle()};
 return b};

/* ---------- auth ---------- */
async function authPage(setup){
 const st=await api('/api/auth/status').catch(()=>({}));
 if(setup&&!st.setup_required){location.href='/login';return}
 if(!setup&&st.setup_required){location.href='/setup';return}
 if(st.authenticated&&!setup){location.href='/';return}
 const app=$('#app');
 app.innerHTML=`<div class="auth-body"><div class="auth-card">
  <div class="auth-badge"><img src="${iconURL('icon-192.png')}" alt=""><span class="auth-word">Te<span class="grad">sea</span></span></div>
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
  }catch(err){toastError(err.message)}});
}


/* ---------- modal (single instance, queued) ----------
   Replaces native confirm/prompt: concurrent opens queue
   instead of stacking/overwriting; Esc/overlay cancels;
   focus returns to the opener; body scroll locks while open. */
let modalQueue=Promise.resolve();
function showModal({title,message,input=false,initial='',okLabel='确定',cancelLabel='取消',danger=false}){
 const run=()=>new Promise(resolve=>{
  const opener=document.activeElement;
  const overlay=el('div','modal-overlay');
  const card=el('div','modal-card');
  card.setAttribute('role','dialog');card.setAttribute('aria-modal','true');
  card.innerHTML=`<h2 class="modal-title">${esc(title||'确认')}</h2>`+
   (message?`<p class="modal-msg">${esc(message)}</p>`:'');
  let field=null;
  if(input){field=el('input','modal-input');field.type='text';field.value=initial||'';
   field.setAttribute('aria-label',title||'输入');card.append(field)}
  const row=el('div','btn-row modal-actions');
  const cancel=el('button','btn btn-sm',cancelLabel);cancel.type='button';
  const ok=el('button','btn btn-sm '+(danger?'btn-danger':'btn-primary'),okLabel);ok.type='button';
  row.append(cancel,ok);card.append(row);overlay.append(card);
  document.body.append(overlay);document.body.classList.add('modal-open');
  const done=v=>{overlay.remove();document.body.classList.remove('modal-open');
   document.removeEventListener('keydown',onKey,true);
   if(opener&&opener.focus)opener.focus();resolve(v)};
  const onKey=e=>{if(e.key==='Escape'){e.preventDefault();done(input?null:false)}
   else if(e.key==='Enter'&&input){e.preventDefault();done(field.value)}};
  document.addEventListener('keydown',onKey,true);
  overlay.addEventListener('click',e=>{if(e.target===overlay)done(input?null:false)});
  cancel.onclick=()=>done(input?null:false);
  ok.onclick=()=>done(input?field.value:true);
  (field||ok).focus();if(field)field.select();
 });
 const result=modalQueue.then(run,run);
 modalQueue=result.then(()=>{},()=>{});
 return result}
const confirmModal=(message,opts={})=>showModal({title:opts.title||'确认',message,
 okLabel:opts.okLabel||'确定',danger:!!opts.danger});
const promptModal=(title,initial='')=>showModal({title,input:true,initial});
