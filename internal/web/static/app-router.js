'use strict';
/* Tesea Web UI — 路由表与 service worker 注册（最后加载）。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope.
   Per-page loading (2026-12-20 A组6): a shell only carries
   core + its own page file(s) + router (web.go pageScripts),
   so most page functions are undefined here — register only
   the ones actually loaded (typeof guard) instead of naming
   them all in one object literal, which would throw a
   ReferenceError and white-screen every page. */
const routes={};
const defRoute=(key,fn)=>{if(typeof fn==='function')routes[key]=fn};
defRoute('',typeof dashboard!=='undefined'?dashboard:undefined);
defRoute('login',()=>authPage(false));
defRoute('setup',()=>authPage(true));
defRoute('discover',typeof discoverPage!=='undefined'?discoverPage:undefined);
defRoute('media',typeof mediaPage!=='undefined'?mediaPage:undefined);
defRoute('item',typeof itemPage!=='undefined'?itemPage:undefined);
defRoute('play',typeof playPage!=='undefined'?playPage:undefined);
defRoute('libraries',typeof librariesPage!=='undefined'?librariesPage:undefined);
defRoute('subs',typeof subsPage!=='undefined'?subsPage:undefined);
defRoute('pt',typeof ptPage!=='undefined'?ptPage:undefined);
defRoute('checkin',typeof checkinPage!=='undefined'?checkinPage:undefined);
defRoute('tasks',typeof tasksPage!=='undefined'?tasksPage:undefined);
defRoute('downloads',typeof downloadsPage!=='undefined'?downloadsPage:undefined);
defRoute('subtitles',typeof subtitlesPage!=='undefined'?subtitlesPage:undefined);
defRoute('recognize',typeof recognizePage!=='undefined'?recognizePage:undefined);
defRoute('cache',typeof cachePage!=='undefined'?cachePage:undefined);
defRoute('rapid',typeof rapidPage!=='undefined'?rapidPage:undefined);
defRoute('records',typeof recordsPage!=='undefined'?recordsPage:undefined);
defRoute('logs',typeof logsPage!=='undefined'?logsPage:undefined);
defRoute('ai',typeof aiPage!=='undefined'?aiPage:undefined);
defRoute('backup',typeof backupPage!=='undefined'?backupPage:undefined);
defRoute('settings',typeof settingsPage!=='undefined'?settingsPage:undefined);
defRoute('plugins',typeof pluginsPage!=='undefined'?pluginsPage:undefined);
defRoute('extensions',typeof extensionsPage!=='undefined'?extensionsPage:undefined);
defRoute('search',typeof searchPage!=='undefined'?searchPage:undefined);
defRoute('meta-weight',typeof metaWeightPage!=='undefined'?metaWeightPage:undefined);
defRoute('archive-settings',typeof archiveSettingsPage!=='undefined'?archiveSettingsPage:undefined);
defRoute('files',typeof filesPage!=='undefined'?filesPage:undefined);
const routeFn=routes[page]||routes[''];
if(routeFn){routeFn().catch(e=>{
 if(e&&e.status===401)return; /* api() already sent us to /login */
 const app=$('#app');if(!app)return;app.innerHTML='';
 app.append(errorState(e&&e.message,()=>location.reload()))})}
else{const app=$('#app');if(app){app.innerHTML='';
 app.append(errorState('页面脚本未加载，请刷新重试',()=>location.reload()))}}
if('serviceWorker' in navigator){navigator.serviceWorker.register('/sw.js').catch(()=>{})}
