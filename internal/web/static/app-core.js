'use strict';
/* Tesea Web UI — 2026-12-18 redesign: desktop grouped left
   rail + slim topbar (search/status/user), mobile brand bar +
   bottom tab bar + drawer. One nav tree, two presentations.
   Nav groups follow Symedia （总览/订阅/链接/归档/系统）;
   compact cards, local time MM-DD HH:MM:SS. */
const $=s=>document.querySelector(s), el=(t,c,h)=>{const e=document.createElement(t);if(c)e.className=c;if(h!=null)e.innerHTML=h;return e};
const esc=s=>String(s??'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const page=document.body.dataset.page||'', version=document.body.dataset.version||'', assetV=document.body.dataset.assetV||'';
const iconURL=n=>'/static/icons/'+n+(version?'?v='+version:''); /* C3 图标版本三端统一 ?v=<Version> */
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
/* Backend/browser errors must never reach the UI as raw
   English ("Failed to fetch", "internal", "HTTP 500", or a
   Chinese message with an English key parenthetical). */
const friendlyErr=m=>{
 let msg=String(m??'').trim();
 if(!msg||msg==='internal'||msg==='Internal Server Error')return'服务器内部错误，请稍后重试';
 if(/failed to fetch|load failed|networkerror|network request failed/i.test(msg))
  return'网络连接失败，请检查网络后重试';
 msg=msg.replace(/（[a-z][a-z0-9_]*=[^）]*）/g,'');
 if(/^HTTP \d+$/.test(msg))return'请求失败（'+msg.slice(5)+'），请稍后重试';
 return msg};
async function api(path,opt={}){
 const{timeout=30000,signal:outerSignal,...rest}=opt;
 const ctl=new AbortController();let timedOut=false;
 const timer=timeout>0?setTimeout(()=>{timedOut=true;ctl.abort()},timeout):null;
 if(outerSignal){if(outerSignal.aborted)ctl.abort();
  else outerSignal.addEventListener('abort',()=>ctl.abort(),{once:true})}
 let r;try{r=await fetch(path,{headers:{'Content-Type':'application/json','X-Tesea-Request':'1'},...rest,headers:{'Content-Type':'application/json','X-Tesea-Request':'1',...(rest.headers||{})},signal:ctl.signal})}
 catch(e){
  /* Network failure is NOT "not logged in": tag it so shell()
     renders an error state instead of bouncing to /login
     (offline that looped forever on a white screen). */
  const err=new Error(timedOut?'请求超时，请重试':'网络连接失败，请检查网络后重试');
  err.network=true;err.timedOut=timedOut;throw err}
 finally{if(timer)clearTimeout(timer)}
 if(r.status===401&&page!=='login'&&page!=='setup'){
  /* B5 会话过期带 next 回程：登录后回到过期前页面（含
     query/hash），不再一律落仪表盘。 */
  const next=location.pathname+location.search+location.hash;
  location.href='/login?next='+encodeURIComponent(next);
  const err=new Error('未登录');err.status=401;throw err}
 const txt=await r.text();let data=null;try{data=JSON.parse(txt)}catch(e){}
 if(!r.ok){const err=new Error(friendlyErr((data&&data.error)||('HTTP '+r.status)));
  err.status=r.status;err.data=data;throw err}
 return data}
/* three-state helpers: loading / error(+retry) / empty are
   distinct; a failed fetch must never render as empty/default. */
const loadingState=(t='加载中…')=>
 `<div class="empty-state empty-state-sm is-loading" role="status"><p class="empty-state-title">${esc(t)}</p></div>`;
/* C2 骨架屏：海报墙加载占位（固定 2/3 宽高比，不跳版） */
const skeletonGrid=(n=9)=>`<div class="skeleton-grid" role="status" aria-label="加载中">${'<div class="skeleton-card"></div>'.repeat(n)}</div>`;
function errorState(msg,retry){
 const wrap=el('div','empty-state empty-state-sm is-error');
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
/* Shared display format across 8220/8320/8360: local MM-DD HH:MM:SS. */
const fmtTime=s=>{if(!s)return'—';const d=new Date(s);
 /* Go zero time (0001-01-01) means "never": show —, not 01-01. */
 if(isNaN(d)||d.getFullYear()<=1)return'—';
 const p=n=>String(n).padStart(2,'0');return `${p(d.getMonth()+1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`};
const fmtSize=b=>{b=+b||0;if(!b)return'—';const u=['B','KB','MB','GB','TB'];let i=0;while(b>=1024&&i<4){b/=1024;i++}return b.toFixed(b>=100?0:1)+' '+u[i]};
const fmtDur=sec=>{sec=+sec||0;const d=Math.floor(sec/86400),h=Math.floor(sec%86400/3600),m=Math.floor(sec%3600/60);
 return d?`${d}天${h}小时`:h?`${h}小时${m}分`:`${m}分`};
const badgeMode=()=>localStorage.getItem('badge')||'total';
const emptyState=(title,small,sub)=>`<div class="empty-state${small?' empty-state-sm':''}"><p class="empty-state-title">${esc(title)}</p>${sub?`<p class="empty-state-sub">${esc(sub)}</p>`:''}</div>`; /* C2 空态标题+下一步引导 */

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
 sparkles:svg('<path d="M12 3l1.8 5.2L19 10l-5.2 1.8L12 17l-1.8-5.2L5 10l5.2-1.8z"/><path d="M19 16l.9 2.1L22 19l-2.1.9L19 22l-.9-2.1L16 19l2.1-.9z"/>'),
 file:svg('<path d="M6 3h9l4 4v14H6z"/><path d="M15 3v4h4M9 12h6M9 16h6"/>'),
 sliders:svg('<path d="M5 7h9M18 7h1M5 12h3M12 12h7M5 17h11M20 17h-1"/><circle cx="16" cy="7" r="2"/><circle cx="10" cy="12" r="2"/><circle cx="18" cy="17" r="2"/>'),
 cpu:svg('<rect x="4" y="4" width="16" height="16" rx="2"/><rect x="9" y="9" width="6" height="6"/><path d="M9 1v3M15 1v3M9 20v3M15 20v3M1 9h3M1 15h3M20 9h3M20 15h3"/>'),
 db:svg('<ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v14c0 1.7 3.6 3 8 3s8-1.3 8-3V5"/><path d="M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3"/>'),
 compass:svg('<circle cx="12" cy="12" r="9"/><path d="M15.5 8.5l-2 5-5 2 2-5z"/>'),
 subtitles:svg('<rect x="3" y="5" width="18" height="14" rx="2"/><path d="M7 12h4M13 12h4M7 16h7"/>'),
 recognize:svg('<path d="M4 8V5a1 1 0 0 1 1-1h3M16 4h3a1 1 0 0 1 1 1v3M20 16v3a1 1 0 0 1-1 1h-3M8 20H5a1 1 0 0 1-1-1v-3"/><circle cx="12" cy="12" r="3"/>'),
 layers:svg('<path d="M12 3l9 5-9 5-9-5z"/><path d="M3 13l9 5 9-5"/>'),
 list:svg('<path d="M8 6h13M8 12h13M8 18h13"/><path d="M3.5 6h.01M3.5 12h.01M3.5 18h.01"/>'),
 cloud:svg('<path d="M7 18h10a4 4 0 0 0 .6-7.96A6 6 0 0 0 6.2 8.6 4.5 4.5 0 0 0 7 18z"/>'),
 plus:svg('<path d="M12 5v14M5 12h14"/>'),
 gear:svg('<circle cx="12" cy="12" r="3.2"/><path d="M12 2.8v3M12 18.2v3M2.8 12h3M18.2 12h3M5.5 5.5l2.1 2.1M16.4 16.4l2.1 2.1M18.5 5.5l-2.1 2.1M7.6 16.4l-2.1 2.1"/>'),
 chart:svg('<path d="M4 20V10M10 20V4M16 20v-8M22 20H2"/>'),
 folder:svg('<path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/>'),
 pause:svg('<circle cx="12" cy="12" r="9"/><path d="M10 8.5v7M14 8.5v7"/>'),
 search:svg('<circle cx="11" cy="11" r="7"/><path d="M16.5 16.5L21 21"/>'),
 hash:svg('<path d="M9 3L7 21M17 3l-2 18M4 8h17M3 16h17"/>'),
 x:svg('<circle cx="12" cy="12" r="9"/><path d="M9 9l6 6M15 9l-6 6"/>'),
};

/* Sidebar groups follow Symedia （总览/订阅/链接/归档/系统）.
   2026-12-26 配置导航优化 A1:「插件」杂物间拆分——AI助手进
   总览、PT 进订阅（pt_enabled=0 时隐藏入口，开启才显示）、
   签到/备份进系统；插件页只剩工具类。NAV 一棵树双呈现
   （桌面侧栏/移动抽屉共用 buildNav）。
   2026-12-26 A2/A6/C1:发现/电影/电视剧三入口合并为发现
   一项（电影/电视剧改发现页内类型 tab，深链 dtab=movie/tv
   保留）；权重洗版/永久缓存降二级（插件工具卡+全局搜索）；
   8220 归档配置与 8320 通用设置命名分工。 */
const NAV=[
 ['overview','总览',[
   ['','仪表盘','/',ICON.grid],
   ['media','媒体库','media:',ICON.film],
   ['music','音乐','music:',ICON.play],
   ['ai','AI助手','/ai',ICON.sparkles],
   ['plugins','插件','/plugins',ICON.box],
   ['logs','日志','/logs',ICON.file]]],
 ['subs','订阅',[
   ['subs-discover','发现','/subs?tab=discover',ICON.compass],
   ['search','搜索','/search',ICON.recognize],
   ['subs-calendar','订阅日历','/subs?tab=calendar',ICON.calendar],
   ['subs-mine','我的订阅','/subs',ICON.layers],
   ['pt','PT','/pt',ICON.compass]]],
 ['links','链接',[
   ['libraries-sync','链接同步','/libraries?mode=sync',ICON.list],
   ['pan-p115','115网盘','/settings?pan=p115',ICON.cloud],
   ['pan-guangya','光鸭云盘','/settings?pan=guangya',ICON.cloud],
   ['libraries-add','添加同步','/libraries?mode=add',ICON.plus]]],
 ['archive','归档',[
   ['tasks','归档刮削','/tasks',ICON.list],
   ['archive-settings','归档配置','/archive-settings',ICON.gear],
   ['records-archive','历史记录','/records?kind=archive',ICON.history],
   ['files','文件管理','/files',ICON.folder]]],
 ['system','系统',[
   ['checkin','签到','/checkin',ICON.calendar],
   ['backup','备份','/backup',ICON.db],
   ['settings','设置','/settings',ICON.gear]]],
];
const CRUMB={'':'总览',plugins:'总览',logs:'总览',discover:'订阅',search:'订阅',
 subs:'订阅',libraries:'链接',tasks:'归档','meta-weight':'总览','archive-settings':'归档',
 records:'归档',cache:'总览',files:'归档',settings:'系统',media:'总览',item:'总览',play:'总览',
 pt:'订阅',checkin:'系统',downloads:'总览',subtitles:'归档',recognize:'归档',rapid:'链接',
 ai:'总览',backup:'系统'};
function navActive(p){
 if(p==='plugins')return ['plugins','downloads','subtitles','recognize','rapid','meta-weight','cache'].includes(page)
  ||(page==='records'&&qs.get('kind')!=='archive');
 if(p==='subs-mine')return page==='subs'&&!['discover','calendar'].includes(qs.get('tab')||'subs');
 if(p==='records-archive')return page==='records'&&qs.get('kind')==='archive';
 if(p==='media')return page==='media'||page==='item';
 if(p==='libraries-sync')return page==='libraries'&&qs.get('mode')!=='add';
 if(p==='pan-p115')return page==='settings'&&qs.get('pan')==='p115';
 if(p==='pan-guangya')return page==='settings'&&qs.get('pan')==='guangya';
 if(p==='archive-settings')return page==='archive-settings';
 if(p==='settings')return page==='settings'&&!qs.get('pan');
 if(p==='libraries-add')return page==='libraries'&&qs.get('mode')==='add';
 if(p==='subs-calendar')return page==='subs'&&qs.get('tab')==='calendar';
 /* A2:发现一项含电影/电视剧页内 tab（dtab 深链），底栏与
    侧栏发现高亮不分 dtab；订阅只管订阅列表/日历等。 */
 if(p==='tab-discover'||p==='subs-discover')
  return page==='subs'&&qs.get('tab')==='discover';
 if(p==='tab-subs')return page==='subs'&&qs.get('tab')!=='discover';
 return p===page;
}
const SEARCH_PAGES=[['仪表盘','/'],['媒体库','/media'],['插件','/plugins'],['日志','/logs'],
 ['发现','/subs?tab=discover'],['搜索','/search'],
 ['订阅日历','/subs?tab=calendar'],['我的订阅','/subs'],
 ['链接同步','/libraries?mode=sync'],['添加同步','/libraries?mode=add'],['115网盘登录','/settings?pan=p115'],['光鸭云盘登录','/settings?pan=guangya'],
 ['归档刮削','/tasks'],['权重洗版','/meta-weight'],['归档配置','/archive-settings'],
 ['历史记录','/records?kind=archive'],['永久缓存','/cache'],['文件管理','/files'],['设置','/settings'],
 ['播放记录','/records?kind=play'],['PT','/pt'],['签到','/checkin'],
 ['记录','/records'],['115 秒传','/rapid'],['qB归档记录','/downloads'],['字幕补全','/subtitles'],
 ['识别测试','/recognize'],['AI助手','/ai'],['备份','/backup']];

/* /media entries jump straight to Tesea (2026-12-15 A组):
   dashboard/search/play links used to land on the /media
   intermediate card first. Delegated so every current and
   future a[href="/media"] is covered; modified clicks keep
   native behaviour (open /media in a new tab still works). */
document.addEventListener('click',e=>{
 const a=e.target.closest&&e.target.closest('a[href="/media"]');
 if(!a||e.button!==0||e.metaKey||e.ctrlKey||e.shiftKey||e.altKey)return;
 e.preventDefault();gotoMedia()});
let currentMe=null; /* set by shell(); pages gate admin-only ops on it */
/* PT 入口可见性（A1):shell() 读 pt_enabled 后置位；默认隐藏
   （fail-closed，未读到/读失败不亮 PT 入口）。 */
let ptEnabledState=false;
/* 服务端默认值注册表下发（B3):loadSettings 把每条 entry 的
   default_value 收进这里，parseBoolSetting 等只认这一份，
   前端不再写死默认值。 */
const settingDefaults={};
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
 .then(entries=>{(entries||[]).forEach(e=>{
   if(e&&e.key&&e.default_value!=null)settingDefaults[e.key]=e.default_value});
  return entries})
 .catch(e=>{settingsPromise=null;throw e}));
const invalidateSettings=()=>{settingsPromise=null};

/* B2 三端统一 endBase(port)（8220/8320/8360 同一规则）：
   直连本端规范端口时同 protocol+hostname 换目标端口；
   反代域名访问（无规范端口）时 hostname:端口是死链，改用
   服务端注入的 public_url（__teseaAdminURL，8220 地址）的
   protocol+hostname 换端口，8220 本身即该地址；未配置
   public_url 才回退 hostname 推导。同页 location.assign
   （飞牛内置浏览器吞新标签页）；会话 cookie 按主机作用域
   不分端口，登录态跨端直接有效。 */
function endBase(port){
 if(location.port==='8220')
  return `${location.protocol}//${location.hostname}:${port}/`;
 if(window.__teseaAdminURL){
  try{const u=new URL(window.__teseaAdminURL);
   if(port===8220)return u.origin+'/';
   return `${u.protocol}//${u.hostname}:${port}/`}catch(e){}}
 return `${location.protocol}//${location.hostname}:${port}/`}
const mediaBase=()=>endBase(8320).replace(/\/+$/,'');
async function resolvedMediaBase(){return mediaBase()}
async function gotoMedia(target){
 const base=(target||'').replace(/\/+$/,'')||await resolvedMediaBase();
 location.assign(base+'/');
}
/* B1 跨端深链一律 query，禁跨端口 hash：飞牛内置浏览器会把
   跨端口 location.assign 的 # 编码成 %23，服务端收到
   /%23/item/… 直接 404（2026-12-30 实测）。8320 启动时把
   ?route=/item/{id} 换成本端 hash 路由（同端口 hash 无碍）。 */
async function gotoMediaRoute(route){
 const base=await resolvedMediaBase();
 location.assign(base+'/?route='+encodeURIComponent(route));
}
async function gotoMediaItem(id){return gotoMediaRoute('/item/'+id)}

/* Nav link builder shared by the desktop topnav, the mobile
   drawer and (for 媒体库） the bottom tab bar. 媒体库 jumps to
   Tesea same-page via gotoMedia (see above). */
function navLink(p,label,href,icon){
 const a=el('a',navActive(p)?'active':'',
  `<span class="nav-icon">${icon}</span><span class="nav-label">${label}</span>`+
  (p==='settings'?'<span class="dot dot-muted" data-drive-dot aria-hidden="true"></span>':''));
 if(href==='music:'){
  a.href=endBase(8360);
  a.title='打开音乐';
  a.onclick=e=>{if(e.button!==0||e.metaKey||e.ctrlKey||e.shiftKey||e.altKey)return;
   e.preventDefault();location.assign(a.href)};
 }else if(href==='media:'){
  a.href=mediaBase()+'/';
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
/* One NAV tree, two presentations (2026-12-18 redesign):
   desktop left rail and the mobile drawer behind the tab
   bar's 更多 share this collapsible grouped tree. */
function buildNav(mode){
 const nav=el('nav','nav');
 /* Non-admin: only the media entry is usable; the rest of the
    tree (and its badges) is admin-only and used to render as
    dead links / permanent zeros. */
 const isAdmin=!currentMe||currentMe.is_admin;
 for(const[key,group,items]of NAV){
  const visible=isAdmin?items.filter(([p])=>p!=='pt'||ptEnabledState)
   :items.filter(([p])=>p==='media'||p==='music');
  if(!visible.length)continue;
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
  for(const[p,label,href,icon]of visible)list.append(navLink(p,label,href,icon));
  block.append(head,list);nav.append(block)}
 return nav;
}

/* B6 端切换胶囊三端统一可见：管理8220/媒体8320/音乐8360/
   容器8420，顶栏常驻（移动端整行四等分），同页
   location.assign，地址走 endBase，当前端高亮点击不跳。 */
const END_SWITCH=[['管理',8220],['媒体',8320],['音乐',8360],['容器',8420]];
function buildEndSwitch(currentPort){
 const nav=el('nav','end-switch');nav.setAttribute('aria-label','端切换');
 for(const[label,port]of END_SWITCH){
  const a=el('a','end-pill'+(port===currentPort?' is-active':''),
   `${label}<span class="end-port">${port}</span>`);
  a.href=endBase(port);
  a.title=label+' '+port;
  if(port===currentPort)a.setAttribute('aria-current','page');
  a.onclick=e=>{
   if(e.button!==0||e.metaKey||e.ctrlKey||e.shiftKey||e.altKey)return;
   e.preventDefault();
   if(port!==currentPort)location.assign(a.href)};
  nav.append(a)}
 return nav}
async function shell(title,opts={}){
 if(title)document.title=title+' · Tesea';
 /* 与 me 并行预读设置（管理员才有权限；非管理员 403 后清缓存
    不影响后续），供 PT 入口可见性与驱动点共用同一份。 */
 const settingsP=loadSettings().catch(()=>null);
 let me;
 try{me=await api('/api/auth/me')}
 catch(e){
  /* api() already redirected on a real 401. Anything else
     (offline / timeout / 5xx) is an error state with retry —
     sending it to /login looped offline on a white screen. */
  if(e.status===401)return null;
  const app=$('#app');app.innerHTML='';
  const card=el('div','card');
  card.innerHTML='<h2>无法连接服务器</h2>';
  card.append(el('p','muted',esc(e.message||'网络连接失败，请检查网络后重试')));
  const row=el('div','btn-row');
  const retry=el('button','btn btn-primary','重试');
  retry.onclick=()=>location.reload();
  row.append(retry);card.append(row);app.append(card);
  return null}
 currentMe=me;
 if(me.is_admin){
  const entries=await Promise.race([settingsP,
   new Promise(res=>setTimeout(()=>res(null),2000))]);
  const pt=(entries||[]).find(e=>e.key==='pt_enabled');
  const v=pt?(pt.has_value?pt.value:(pt.default_value??pt.value)):'';
  ptEnabledState=['1','true','yes','y','on','t']
   .includes(String(v??'').trim().toLowerCase())}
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
  <a class="brand" href="/" aria-label="Tesea 仪表盘"><img src="${iconURL('icon-192.png')}" alt="" width="34" height="34"><span class="brand-word">Te<span class="grad">sea</span></span></a>
  <div class="topbar-title"><nav class="breadcrumb" aria-label="面包屑">${group?`<span class="crumb-group">${group}</span>`:''}</nav></div>
  <div class="end-switch-slot"></div>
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
  <div class="topbar-badges"${me.is_admin?'':' hidden'}>
   <a class="tb-badge tb-play" href="/records?kind=play" title="今日播放"><span class="tb-label">今日播放</span><span class="tb-value" data-bind="today-play">0</span></a>
   <a class="tb-badge tb-pending" id="tb-pending" href="/logs?view=pending" title="待处理清单（登录过期/风控冷却/签到与归档失败/待转存/待解锁）"><span class="tb-label">待处理</span><span class="tb-value" data-bind="pending">0</span></a>
   <div class="tb-drives" role="group" aria-label="网盘登录状态">
    <a class="tb-drive" href="/settings?pan=p115" title="115 网盘登录"><span class="dot dot-muted" data-drive="p115_cookie"></span><span>115</span></a>
    <a class="tb-drive" href="/settings?pan=guangya" title="光鸭云盘登录"><span class="dot dot-muted" data-drive="guangya_session,guangya_access_token,guangya_refresh_token"></span><span>光鸭</span></a>
   </div>
  </div>
  <button class="icon-btn theme-toggle" id="theme-toggle" type="button" aria-label="切换深色 / 浅色主题" title="切换深色 / 浅色主题">
   <svg class="icon-sun" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" aria-hidden="true"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/></svg>
   <svg class="icon-moon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 12.8A9 9 0 1 1 11.2 3 7 7 0 0 0 21 12.8z"/></svg>
  </button>
  </div>`;
 top.querySelector('.end-switch-slot').append(buildEndSwitch(8220));
 /* desktop left rail / mobile drawer: same element, full
    nav tree + status + account */
 const side=el('aside','sidebar');side.id='sidebar';side.setAttribute('aria-label','主导航');
 side.innerHTML=`<div class="sidebar-head">
   <a class="brand" href="/" aria-label="Tesea 仪表盘"><img src="${iconURL('icon-192.png')}" alt="" width="32" height="32"><span class="brand-word">Te<span class="grad">sea</span></span></a>
  </div>
  <div class="drawer-status" aria-label="状态概览"${me.is_admin?'':' hidden'}>
   <div class="drawer-status-row"><span>今日播放</span><strong data-bind="today-play">0</strong></div>
  </div>`;
 side.append(buildNav('drawer'));
 const foot=el('div','sidebar-foot',
  `<span class="muted sidebar-user">${esc(me.username)}</span>`);
 const out=el('button','btn btn-ghost btn-sm','退出');
 foot.append(out);side.append(foot);
 const doLogout=async()=>{await api('/api/auth/logout',{method:'POST'});location.href='/login'};
 out.onclick=doLogout;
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
 const tabDefs=me.is_admin?[['','仪表盘','/',ICON.grid],['tab-discover','发现','/subs?tab=discover',ICON.compass],
  ['tab-subs','订阅','/subs',ICON.play],['logs','日志','/logs',ICON.file]]
  :[['media','媒体库','media:',ICON.film]];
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
 /* C5 任务条：管理员跨页可见的运行中任务（阶段+已运行分钟，
    不编造百分比）；15s 轮询 /api/scheduler，无运行任务时隐藏 */
 if(me.is_admin){
  const bar=el('div','task-bar');bar.hidden=true;
  bar.setAttribute('aria-label','运行中任务');document.body.append(bar);
  const fmtElapsed=sec=>{sec=Math.max(0,sec|0);
   if(sec<60)return '已'+sec+'秒';
   const m=Math.floor(sec/60);
   return m<60?'已'+m+'分钟':'已'+Math.floor(m/60)+'小时'+(m%60)+'分钟'};
  const poll=async()=>{
   try{
    const jobs=await api('/api/scheduler');
    const running=(jobs||[]).filter(j=>j.running);
    bar.innerHTML='';
    for(const j of running){
     const chip=el('span','task-chip');
     const wait=(j.wait_sec||0)>=5?
      (j.stage==='排队等待'?' · 已等'+fmtElapsed(j.wait_sec).replace(/^已/,''):
       ' · 排队等了'+fmtElapsed(j.wait_sec).replace(/^已/,'')):'';
     chip.innerHTML='<span class="task-dot"></span><span>'+
      esc(j.label||j.name)+'</span><span class="task-meta">'+
      esc(j.stage||'运行中')+' · '+fmtElapsed(j.elapsed_sec||0)+wait+'</span>';
     bar.append(chip)}
    bar.hidden=running.length===0;
   }catch(e){/* 轮询失败静默，下轮再试，不打扰 */}
  };
  poll();setInterval(poll,15000);
 }
 /* C1 底栏胶囊滑动：指示器从上一页位置滑到当前项（MPA 跨页
    靠 sessionStorage 记上次下标；同页无动画起点则直接落位） */
 (()=>{const items=[...tabbar.querySelectorAll('.tab-item')];
  const idx=Math.max(0,items.findIndex(x=>x.classList.contains('active')));
  const ind=el('span','tab-indicator');ind.setAttribute('aria-hidden','true');
  tabbar.prepend(ind);
  const place=i=>{const it=items[i];if(!it)return;
   ind.style.width=it.offsetWidth+'px';
   ind.style.transform=`translateX(${it.offsetLeft-6}px)`};
  let prev=idx;try{prev=parseInt(sessionStorage.getItem('tesea-tab-idx'),10);
   if(!Number.isFinite(prev)||prev<0||prev>=items.length)prev=idx;
   sessionStorage.setItem('tesea-tab-idx',String(idx))}catch(e){}
  requestAnimationFrame(()=>{place(prev);
   requestAnimationFrame(()=>place(idx))});
  addEventListener('resize',()=>place(idx),{passive:true})})();
 /* C7 回到顶部 */
 (()=>{const b=el('button','back-top','↑');b.type='button';
  b.setAttribute('aria-label','回到顶部');document.body.append(b);
  const onScroll=()=>b.classList.toggle('show',scrollY>600);
  addEventListener('scroll',onScroll,{passive:true});onScroll();
  b.onclick=()=>scrollTo({top:0,behavior:
   matchMedia('(prefers-reduced-motion: reduce)').matches?'auto':'smooth'})})();
 /* keep the active rail entry visible on short screens */
 const activeSide=side.querySelector('a.active');
 if(activeSide&&window.innerWidth>860)
  activeSide.scrollIntoView({block:'nearest'});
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
 const setDrawer=open=>{document.body.classList.toggle('drawer-open',open);
  more.setAttribute('aria-expanded',String(open))};
 more.setAttribute('aria-expanded','false');
 more.onclick=()=>setDrawer(!document.body.classList.contains('drawer-open'));
 overlay.onclick=()=>setDrawer(false);
 side.querySelectorAll('a').forEach(a=>a.addEventListener('click',()=>setDrawer(false)));
 top.querySelector('#theme-toggle').onclick=()=>{
  const next=document.documentElement.dataset.theme==='light'?'dark':'light';
  document.documentElement.dataset.theme=next;
  localStorage.setItem('tesea-theme',next);
  const meta=document.querySelector('meta[name="theme-color"]');
  if(meta)meta.setAttribute('content',next==='light'?'#f5f3ee':'#0a0c10')};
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
 let activeIdx=-1,deb=null,searchCtl=null;
 const closeResults=()=>{results.hidden=true;input.setAttribute('aria-expanded','false');activeIdx=-1};
 const renderResults=(pagesFound,items)=>{
  results.innerHTML='';activeIdx=-1;
  if(!pagesFound.length&&!items.length){
   results.innerHTML='<div class="search-empty">没有找到，换个关键词试试</div>'}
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
  const q=input.value.trim();
  if(searchCtl)searchCtl.abort();
  if(!q){closeResults();return}
  const pagesFound=SEARCH_PAGES.filter(([l])=>l.includes(q)&&
   (me.is_admin||l==='媒体库')&&(ptEnabledState||l!=='PT'));
  /* Page hits render instantly; media hits fill in when the
     quick search returns (old keystroke requests are aborted
     so they cannot queue behind each other on the server). */
  renderResults(pagesFound,[]);
  results.append(el('div','search-empty','搜索中…'));
  deb=setTimeout(async()=>{
   searchCtl=new AbortController();
   let items=[];
   try{const d=await api('/api/media/items?quick=1&limit=8&search='+encodeURIComponent(q),
     {signal:searchCtl.signal,timeout:10000});
    items=d.items||[]}catch(e){if(searchCtl.signal.aborted)return}
   if(input.value.trim()===q)renderResults(pagesFound,items)},120)});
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
 /* badges + dots from real status (admin-only APIs; a
    non-admin fetch just 403s and leaves permanent zeros) */
 if(me.is_admin)loadStatus().then(s=>{if(!s)return;
  document.querySelectorAll('[data-bind="today-play"]').forEach(n=>n.textContent=s.today_play??0);
  document.querySelectorAll('[data-bind="pending"]').forEach(n=>n.textContent=s.pending_total??0);
  const pending=top.querySelector('#tb-pending');
  if(pending)pending.classList.toggle('is-alert',(s.pending_total||0)>0);
  const warnGroups=[];
  if((s.pending_subs||0)>0)warnGroups.push('subs');
  if((s.pending_archive||0)>0)warnGroups.push('archive');
  if((s.pending_links||0)>0)warnGroups.push('links');
  document.querySelectorAll('[data-group-dot]').forEach(d=>{
   d.className='dot '+(warnGroups.includes(d.dataset.groupDot)?'dot-warn':'dot-ok')})});
 if(me.is_admin)loadSettings().then(entries=>{
  const byKey={};(entries||[]).forEach(e=>byKey[e.key]=e);
  let anyMissing=false;
  document.querySelectorAll('[data-drive]').forEach(d=>{
   /* data-drive may list several credential keys (Guangya keeps
      access/refresh tokens, not only the legacy session JSON);
      any one present counts as set. */
   const set=d.dataset.drive.split(',').some(k=>byKey[k]&&byKey[k].has_value);
   if(!set)anyMissing=true;
   d.className='dot '+(set?'dot-ok':'dot-warn');
   d.parentElement.title+='：'+(set?'已设置':'未设置')});
  document.querySelectorAll('[data-drive-dot]').forEach(sd=>{
   sd.className='dot '+(anyMissing?'dot-warn':'dot-ok')});
 }).catch(()=>{});
 return body;
}
function subnav(body,defs,current){const bar=el('div','btn-row subnav');
 for(const[v,label,href]of defs){const a=el('a','btn btn-sm'+(v===current?' btn-primary':''),label);
  a.href=href;if(v===current)a.setAttribute('aria-current','page');bar.append(a)}
 body.append(bar);return bar}
const SUBS_TABS=[['discover','发现','/subs?tab=discover'],['subs','我的订阅','/subs'],['calendar','订阅日历','/subs?tab=calendar'],['rules','规则','/subs?tab=rules'],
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
/* 纯图标按钮（2026-12-23 订阅卡美化）：只显示图标，
   含义靠 title + aria-label。 */
const iconBtn=(icon,title,fn,cls)=>{const b=opBtn(icon,fn,(cls?cls+' ':'')+'btn-icon');
 b.title=title;b.setAttribute('aria-label',title);return b};
/* TMDB 选片搜索结果卡（2026-12-23）：海报+年份/评分/简介，
   紧凑横卡，订阅按钮在信息列下方。订阅页与搜索页共用。
   按钮元素同步捕获——await 后 ev.currentTarget 已被 WebKit
   置 null（同日订阅按钮报错根因）。
   跟进（同日审计）：卡上标已入库/已订阅季；电视剧可改季号与
   集数范围（此前固定订 S1 整季，已入库整季重订还可能重复
   搜/解锁已拥有的集）；已订的季点订阅只提示不重复建。 */
function tmdbHitCard(r,onDone){
 const title=r.title||r.name||'';
 const isTV=r.media_type!=='movie';
 const subSeasons=Array.isArray(r.subscribed_seasons)?r.subscribed_seasons.slice():[];
 const subStatus={...(r.subscribed_season_status||{})};
 const statusLabel=st=>st==='paused'?'已暂停':st==='done'?'已完成':'';
 const seasonTag=sn=>'S'+sn+(statusLabel(subStatus[sn])?'·'+statusLabel(subStatus[sn]):'');
 const c=el('div','rec tmdb-hit');
 const meta=[isTV?'电视剧':'电影',
  String(r.date||r.year||'').slice(0,4),
  r.rating?'★ '+Number(r.rating).toFixed(1)+(r.vote_count?'（'+r.vote_count+' 人）':''):'',
  'TMDB '+(r.tmdb_id||r.id||'')].filter(Boolean).join(' · ');
 const stateTag=()=>{const parts=[];
  if(r.in_library)parts.push('<span class="tag ok">已入库</span>');
  if(isTV&&subSeasons.length)parts.push(`<span class="tag warn">已订阅 ${subSeasons.map(seasonTag).join('、')}</span>`);
  if(!isTV&&r.subscribed)parts.push(`<span class="tag warn">已订阅${statusLabel(subStatus[0])?'·'+statusLabel(subStatus[0]):''}</span>`);
  return parts.join(' ')};
 c.innerHTML=`<span class="tmdb-hit-poster">
   <span class="media-poster-fallback" aria-hidden="true">${esc(title.slice(0,1)||'?')}</span>
   ${r.poster?`<img class="media-poster" loading="lazy" decoding="async" src="${esc(r.poster)}" alt="${esc(title)} 海报" onerror="this.classList.add('is-broken')">`:''}</span>
  <span class="tmdb-hit-body"><span class="t">${esc(title)}</span>
   ${r.original_title&&r.original_title!==title?`<span class="tmdb-hit-orig">${esc(r.original_title)}</span>`:''}
   <span class="m">${esc(meta)}</span>
   <span class="m tmdb-hit-state">${stateTag()}</span>
   ${r.overview?`<span class="tmdb-hit-overview">${esc(r.overview)}</span>`:''}</span>`;
 const body=c.querySelector('.tmdb-hit-body');
 let seasonIn,fromIn,toIn;
 if(isTV){
  /* 默认季号 = 第一个未订阅的季（已订 S1 时打开就是 S2，
     不用先点一次才知道）；集数范围留空=整季/跟播，已入库
     时与发现页口径一致、先定范围再订。 */
  let defSeason=1;while(subSeasons.includes(defSeason)&&
   (subStatus[defSeason]||'following')==='following')defSeason++;
  const ctl=el('div','tmdb-hit-ctl');
  ctl.innerHTML=`<label>第 <input type="number" min="1" inputmode="numeric" class="th-season" value="${defSeason}" aria-label="订阅季号"> 季</label>
   <label>从 <input type="number" min="1" inputmode="numeric" class="th-from" placeholder="1" aria-label="从第几集开始"> 集</label>
   <label>到 <input type="number" min="1" inputmode="numeric" class="th-to" placeholder="不限" aria-label="订阅到第几集"> 集</label>`;
  seasonIn=ctl.querySelector('.th-season');
  fromIn=ctl.querySelector('.th-from');toIn=ctl.querySelector('.th-to');
  body.append(ctl);
 }
 const ops=el('div','ops');
 const movieDone=!isTV&&r.subscribed&&(subStatus[0]||'following')==='following';
 const subBtn=opBtn(movieDone?'✓ 已订阅':(!isTV&&r.subscribed?'↻ 恢复订阅':'＋ 订阅'),async ev=>{
  const btn=ev.currentTarget;
  const payload={...r};
  delete payload.in_library;delete payload.subscribed;delete payload.subscribed_seasons;
  delete payload.subscribed_season_status;
  let season=0;
  if(isTV){
   season=parseInt(seasonIn.value,10)||0;
   const ef=parseInt(fromIn.value,10)||0,et=parseInt(toIn.value,10)||0;
   if(season<1){toastError('季号不对');return}
   if(ef<0||et<0||(ef&&et&&et<ef)){toastError('集数范围不对：结束集小于起始集');return}
   if(subSeasons.includes(season)&&
    (subStatus[season]||'following')==='following'){
    toastError('第 '+season+' 季已订阅，订其他季请改季号');return}
   payload.season=season;payload.episode_from=ef;payload.episode_to=et;
  }
  const reactivating=isTV?subSeasons.includes(season):!!r.subscribed;
  await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(payload)});
  if(isTV){
   if(!subSeasons.includes(season))subSeasons.push(season);
   subSeasons.sort((a,b)=>a-b);subStatus[season]='following';
   r.subscribed=true;r.subscribed_seasons=subSeasons;
   c.querySelector('.tmdb-hit-state').innerHTML=stateTag();
   let next=1;while(subSeasons.includes(next)&&
    (subStatus[next]||'following')==='following')next++;
   seasonIn.value=next;
   toast((reactivating?'已恢复订阅第 ':'已订阅第 ')+season+' 季，可在「订阅」查看');
  }else{
   r.subscribed=true;subStatus[0]='following';
   c.querySelector('.tmdb-hit-state').innerHTML=stateTag();
   btn.dataset.done='1';btn.textContent='✓ 已订阅';
   toast(reactivating?'已恢复订阅':'已订阅');
  }
  if(onDone)onDone()},'btn-primary hit-sub');
 if(movieDone){subBtn.dataset.done='1';subBtn.disabled=true}
 ops.append(subBtn);
 body.append(ops);
 return c}
/* 搜索结果渲染（订阅页/搜索页共用）：TMDB 只回第一页 20 条，
   满页时明示截断，别让第 21 条像不存在。 */
function renderTmdbHits(container,rs,onDone){
 container.innerHTML='';
 (rs||[]).forEach(r=>container.append(tmdbHitCard(r,onDone)));
 if(rs&&rs.length>=20){
  const note=el('p','muted small','仅显示前 '+rs.length+' 条，换更准确的名称可缩小结果');
  container.append(note);
 }
 return (rs||[]).length}
/* 豆瓣搜索结果卡（2026-12-23 订阅页合并搜索）：与 TMDB 卡
   同版式；订阅先按标题+年份匹配 TMDB（resolve），匹配不到
   不订并明示，季号/集数范围与 TMDB 卡一致可改。 */
function doubanHitCard(it,onDone){
 const isTV=it.media_type!=='movie';
 const c=el('div','rec tmdb-hit');
 const meta=['豆瓣',isTV?'电视剧':'电影',it.year||'',
  it.rating?'★ '+Number(it.rating).toFixed(1)+(it.rating_count?'（'+it.rating_count+' 人）':''):'',
  it.episodes_info||''].filter(Boolean).join(' · ');
 const subSeasons=Array.isArray(it.subscribed_seasons)?it.subscribed_seasons.slice():[];
 const subStatus={...(it.subscribed_season_status||{})};
 const statusLabel=st=>st==='paused'?'已暂停':st==='done'?'已完成':'';
 const stateTag=()=>{const parts=[];
  if(it.in_library)parts.push('<span class="tag ok">已入库</span>');
  if(isTV&&subSeasons.length)parts.push(`<span class="tag warn">已订阅 ${subSeasons.map(sn=>'S'+sn+(statusLabel(subStatus[sn])?'·'+statusLabel(subStatus[sn]):'')).join('、')}</span>`);
  else if(it.subscribed)parts.push(`<span class="tag warn">已订阅${statusLabel(subStatus[0])?'·'+statusLabel(subStatus[0]):''}</span>`);
  return parts.join(' ')};
 c.innerHTML=`<span class="tmdb-hit-poster">
   <span class="media-poster-fallback" aria-hidden="true">${esc((it.title||'?').slice(0,1))}</span>
   ${it.poster?`<img class="media-poster" loading="lazy" decoding="async" src="${esc(it.poster)}" alt="${esc(it.title)} 海报" onerror="this.classList.add('is-broken')">`:''}</span>
  <span class="tmdb-hit-body"><span class="t">${esc(it.title)}</span>
   ${it.original_title&&it.original_title!==it.title?`<span class="tmdb-hit-orig">${esc(it.original_title)}</span>`:''}
   <span class="m">${esc(meta)}</span>
   <span class="m tmdb-hit-state">${stateTag()}</span>
   ${it.overview?`<span class="tmdb-hit-overview">${esc(it.overview)}</span>`:''}</span>`;
 const body=c.querySelector('.tmdb-hit-body');
 let seasonIn,fromIn,toIn;
 if(isTV){
  const ctl=el('div','tmdb-hit-ctl');
  let defSeason=it.season||1;
  while(subSeasons.includes(defSeason)&&
   (subStatus[defSeason]||'following')==='following')defSeason++;
  ctl.innerHTML=`<label>第 <input type="number" min="1" inputmode="numeric" class="th-season" value="${defSeason}" aria-label="订阅季号"> 季</label>
   <label>从 <input type="number" min="1" inputmode="numeric" class="th-from" placeholder="1" aria-label="从第几集开始"> 集</label>
   <label>到 <input type="number" min="1" inputmode="numeric" class="th-to" placeholder="不限" aria-label="订阅到第几集"> 集</label>`;
  seasonIn=ctl.querySelector('.th-season');
  fromIn=ctl.querySelector('.th-from');toIn=ctl.querySelector('.th-to');
  body.append(ctl);
 }
 const ops=el('div','ops');
 const movieDone=!isTV&&it.subscribed&&(subStatus[0]||'following')==='following';
 const subBtn=opBtn(movieDone?'✓ 已订阅':(!isTV&&it.subscribed?'↻ 恢复订阅':'＋ 订阅'),async ev=>{
  const btn=ev.currentTarget;
  let season=0,range={};
  if(isTV){
   season=parseInt(seasonIn.value,10)||0;
   const ef=parseInt(fromIn.value,10)||0,et=parseInt(toIn.value,10)||0;
   if(season<1){toastError('季号不对');return}
   if(ef<0||et<0||(ef&&et&&et<ef)){toastError('集数范围不对：结束集小于起始集');return}
   range={episode_from:ef,episode_to:et};
  }
  const q=new URLSearchParams({type:it.media_type,title:it.title,
   year:String(it.year||''),original_title:it.original_title||''});
  const m=await api('/api/discover/douban/resolve?'+q);
  if(!m.configured){toastError('未配置 TMDB，无法订阅');return}
  if(!m.matched){toastError('未在 TMDB 匹配到《'+it.title+'》，未订阅');return}
  /* Resolve carries the authoritative subscribed state for the
     matched TMDB id (the card flag is title-matched only):
     a following season/movie is refused here instead of
     silently deduping in Create; paused/done reactivates. */
  const mStatus=m.subscribed_season_status||{};
  const mSeasons=Array.isArray(m.subscribed_seasons)?m.subscribed_seasons:[];
  const reactivating=isTV?mSeasons.includes(season):mSeasons.length>0;
  if(reactivating&&(mStatus[isTV?season:0]||'following')==='following'){
   toastError(isTV?'第 '+season+' 季已订阅，订其他季请改季号':'《'+it.title+'》已订阅');return}
  await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(
   {id:m.tmdb_id,title:m.title,year:m.year,media_type:m.media_type,
    season:isTV?season:0,...range})});
  it.subscribed=true;
  if(isTV){if(!subSeasons.includes(season))subSeasons.push(season);
   subSeasons.sort((a,b)=>a-b);subStatus[season]='following';
   let next=1;while(subSeasons.includes(next)&&
    (subStatus[next]||'following')==='following')next++;
   seasonIn.value=next}
  else subStatus[0]='following';
  c.querySelector('.tmdb-hit-state').innerHTML=stateTag();
  if(!isTV){btn.dataset.done='1';btn.textContent='✓ 已订阅'}
  toast((reactivating?'已恢复订阅《':'已订阅《')+it.title+'》，可在下方订阅列表查看');
  if(onDone)onDone()},'btn-primary hit-sub');
 if(movieDone){subBtn.dataset.done='1';subBtn.disabled=true}
 ops.append(subBtn);
 body.append(ops);
 return c}
function renderDoubanHits(container,rs,onDone,total){
 container.innerHTML='';
 (rs||[]).forEach(it=>container.append(doubanHitCard(it,onDone)));
 if(total&&rs&&total>rs.length){
  const note=el('p','muted small','豆瓣共 '+total+' 条匹配，仅显示前 '+rs.length+' 条，换更准确的名称可缩小结果');
  container.append(note);
 }
 return (rs||[]).length}
/* 真开关（左文右开关）：复用 .mw-switch 轨道样式，靠右对齐
   用 inline style（CSS 另有任务）。input 必须紧贴 track，
   :checked + .mw-switch-track 才生效。 */
function makeSwitch(checked,ariaLabel){
 const sw=el('label','mw-switch');
 sw.style.cssText='margin-left:auto;flex:none;cursor:pointer';
 const cb=el('input');cb.type='checkbox';cb.checked=!!checked;
 if(ariaLabel)cb.setAttribute('aria-label',ariaLabel);
 sw.append(cb,el('span','mw-switch-track'));
 return{sw,cb}}
function switchRowEl(label,checked){
 const row=el('div','setting-row');
 row.style.cssText='display:flex;flex-direction:row;align-items:center;justify-content:space-between;gap:14px';
 const{sw,cb}=makeSwitch(checked,label);
 row.append(el('span','',esc(label)),sw);
 return{row,cb}}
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
 parse_failed:'解析失败',unlock_failed:'解锁失败',cooldown:'风控冷却',
 transfer_failed:'转存失败',skipped_success:'今日已完成',
 skipped_wait:'等待重试',skipped_exhausted:'今日次数已满',
 needs_login:'需登录',accepted:'已接受',reused:'复用链接',
 charged_no_link:'已扣·无链接'};
/* Unknown statuses render 未知状态， never the raw English code
   (raw value stays in title for debugging). */
const statusTag=s=>{if(!s||s==='—'||s==='-')return '<span class="tag warn">未运行</span>';
 const ok=['ok','done','success','unlocked','following','completed','archived','transferred','start','valid','enabled','pushed','added'].includes(s);
 const bad=['failed','error','rejected','unavailable','expired','missing','timeout'].includes(s);
 return `<span class="tag ${ok?'ok':bad?'bad':'warn'}"${s&&!STATUS_LABEL[s]?` title="${esc(s)}"`:''}>${esc(STATUS_LABEL[s]||(s?'未知状态':'—'))}</span>`};
const LIB_TYPE_LABEL={movies:'电影',tvshows:'剧集',homevideos:'家庭视频',mixed:'混合',music:'音乐',audiobooks:'有声书'};
const libTypeLabel=t=>LIB_TYPE_LABEL[t]||'其他';
const KIND_LABEL={transfer:'转存',unlock:'解锁',archive:'归档',play:'播放',
 job:'任务',scan:'扫描',checkin:'签到','pt-checkin':'PT 签到',qb:'qB 归档',
 moved_strm_missing:'归档文件缺失',orphan:'孤儿记录'};
const kindLabel=k=>KIND_LABEL[k]||'其他';
const SOURCE_LABEL={hdhaven:'HDHaven',jying:'聚影',radar:'雷达',
 p115:'115',guangya:'光鸭',pt:'PT',manual:'手动'};
const sourceLabel=s=>SOURCE_LABEL[s]||(s?'其他':'');
const ITEM_TYPE_LABEL={movie:'电影',series:'剧集',season:'季',episode:'集',video:'视频',
 album:'专辑',audiobook:'有声书',audio:'音频'};
const itemTypeLabel=t=>ITEM_TYPE_LABEL[t]||'其他';
/* Music / audiobooks: album+audiobook parents, audio leaves
   (tracks / chapters ordered by episode_no). */
const isAudioParent=it=>!!it&&(it.type==='album'||it.type==='audiobook');
const isAudioLeaf=it=>!!it&&it.type==='audio';
const isAudioType=t=>['album','audiobook','audio','music','audiobooks'].includes(t);
const audioUnit=it=>it&&it.type==='audiobook'?'章':'首';
const audioListLabel=it=>it&&it.type==='audiobook'?'章节':'曲目';
const AUDIO_ICON={
 music:'<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/></svg>',
 headphones:'<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4 15v-3a8 8 0 0 1 16 0v3"/><rect x="2.5" y="14" width="4.5" height="7" rx="2"/><rect x="17" y="14" width="4.5" height="7" rx="2"/></svg>'};
const audioIcon=t=>AUDIO_ICON[t==='audiobook'||t==='audiobooks'?'headphones':'music'];
const posterFallback=it=>isAudioType(it.type)?audioIcon(it.type):esc((it.name||'?').slice(0,1));
const clockText=ticks=>{const sec=Math.round((+ticks||0)/1e7);if(!sec)return'';
 const p=n=>String(n).padStart(2,'0');
 return sec>=3600?`${Math.floor(sec/3600)}:${p(Math.floor(sec%3600/60))}:${p(sec%60)}`
  :`${Math.floor(sec/60)}:${p(sec%60)}`};
const sortAudio=items=>(items||[]).filter(isAudioLeaf).slice().sort((a,b)=>
 ((a.episode_no||0)-(b.episode_no||0))||
 String(a.name||'').localeCompare(String(b.name||''),'zh-Hans-CN'));

/* poster card (Tesee .media-card) with episode-count badge toggle */
function posterCard(it){
 const a=el('a','media-card-link');a.href='/item?id='+it.id;a.setAttribute('aria-label',it.name||'');
 const n=it.type==='series'?(badgeMode()==='unplayed'?it.unplayed_count:it.episode_count)
  :(it.type==='season'||isAudioParent(it))?it.child_count:0;
 const unit=isAudioParent(it)?audioUnit(it):'集';
 const pct=it.runtime_ticks&&it.position_ticks?
  Math.min(100,Math.round(it.position_ticks/it.runtime_ticks*100)):0;
 a.innerHTML=`<span class="media-poster-wrap${it.poster_url?' is-loading':''}">
   <span class="media-poster-fallback${isAudioType(it.type)?' media-poster-fallback-audio':''}" aria-hidden="true">${posterFallback(it)}</span>
   ${it.poster_url?`<img class="media-poster" loading="lazy" decoding="async" src="${esc(it.poster_url)}" alt="${esc(it.name||'')} 海报" onload="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-loaded')" onerror="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-error');this.classList.add('is-broken')">`:''}
   ${it.played?'<span class="badge badge-ok media-played-badge">已播</span>':''}
   ${n?`<span class="media-count-badge${badgeMode()==='unplayed'&&it.type==='series'?' media-count-badge-unplayed':''}" title="${badgeMode()==='unplayed'&&it.type==='series'?'未看':'已入库'} ${n} ${unit}">${badgeMode()==='unplayed'&&it.type==='series'?'未看':''}${n}${unit}</span>`:''}
   ${(it.community_rating||(it.quality_badges||[]).length)?`<span class="media-quality-badges">${it.community_rating?`<span class="media-quality-badge">★ ${Number(it.community_rating).toFixed(1)}</span>`:''}${(it.quality_badges||[]).slice(0,2).map(b=>`<span class="media-quality-badge">${esc(b)}</span>`).join('')}</span>`:''}
   ${pct?`<span class="media-progress" aria-hidden="true"><span class="media-progress-fill" style="width:${pct}%"></span></span>`:''}
  </span>
  <span class="media-card-body">
   <span class="media-card-title">${esc(it.name)}</span>
  </span>`;
 const card=el('article','media-card');card.append(a);return card;
}
const badgeBtn=onToggle=>{
 const b=el('button','btn btn-sm','角标：'+(badgeMode()==='unplayed'?'未看集数':'入库集数'));
 b.onclick=()=>{localStorage.setItem('badge',badgeMode()==='unplayed'?'total':'unplayed');
  b.textContent='角标：'+(badgeMode()==='unplayed'?'未看集数':'入库集数');onToggle()};
 return b};

/* ---------- auth ---------- */
/* B5 next 回程校验：只许站内绝对路径，防开放重定向；
   /login、/setup 本身不作回程（防登录后又回登录页）。 */
function safeNext(){
 const n=qs.get('next')||'/';
 if(!n.startsWith('/')||n.startsWith('//')||n.includes('\\'))return'/';
 const path=n.split(/[?#]/)[0];
 if(path==='/login'||path==='/setup')return'/';
 return n}
async function authPage(setup){
 let st;
 try{st=await api('/api/auth/status')}
 catch(e){const app=$('#app');app.innerHTML='';
  const card=el('div','card');
  card.innerHTML='<h2>无法连接服务器</h2>';
  card.append(el('p','muted',esc(e.message||'网络连接失败，请检查网络后重试')));
  const row=el('div','btn-row');
  const retry=el('button','btn btn-primary','重试');
  retry.onclick=()=>location.reload();
  row.append(retry);card.append(row);app.append(card);return}
 if(setup&&!st.setup_required){location.href='/login';return}
 if(!setup&&st.setup_required){location.href='/setup';return}
 if(st.authenticated&&!setup){location.href=safeNext();return}
 const app=$('#app');
 app.innerHTML=`<div class="auth-body"><div class="auth-card">
  <div class="auth-badge"><img src="${iconURL('icon-192.png')}" alt=""><span class="auth-word">Te<span class="grad">sea</span></span></div>
  <form class="form" id="auth-form">
   <label>用户名<input type="text" id="u" autocomplete="username"></label>
   <label>密码<input type="password" id="p" autocomplete="${setup?'new-password':'current-password'}"></label>
   ${setup?'':'<label id="totp-wrap" hidden>二次验证码<input type="text" id="totp" inputmode="numeric" autocomplete="one-time-code" maxlength="6" placeholder="验证器 App 的 6 位码"></label>'}
   ${setup?'':'<label class="auth-check"><input type="checkbox" id="r" checked>记住我（30 天）</label>'}
   <button class="btn btn-primary btn-block" type="submit" id="go">${setup?'创建管理员':'登录'}</button>
  </form>
  <p class="auth-version">Tesea v${esc(version)}</p></div></div>`;
 const saved=localStorage.getItem('username');if(saved)$('#u').value=saved;
 let authBusy=false;
 $('#auth-form').addEventListener('submit',async e=>{e.preventDefault();
  if(authBusy)return;authBusy=true;$('#go').disabled=true;
  try{
   await api(setup?'/api/auth/setup':'/api/auth/login',{method:'POST',
    body:JSON.stringify({username:$('#u').value.trim(),password:$('#p').value,
     totp_code:setup?'':($('#totp')?$('#totp').value.trim():''),
     remember:setup?true:$('#r').checked})});
   localStorage.setItem('username',$('#u').value.trim());location.href=setup?'/':safeNext();
  }catch(err){
   if(err.data&&err.data.totp_required){const w=$('#totp-wrap');
    if(w){w.hidden=false;$('#totp').focus()}}
   toastError(err.message)}
  finally{authBusy=false;const g=$('#go');if(g)g.disabled=false}});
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
