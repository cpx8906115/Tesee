'use strict';
/* Tesea Web UI — 路由表与 service worker 注册（最后加载）。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- router ---------- */
const routes={'':dashboard,login:()=>authPage(false),setup:()=>authPage(true),
 discover:discoverPage,media:mediaPage,item:itemPage,play:playPage,
 libraries:librariesPage,subs:subsPage,pt:ptPage,checkin:checkinPage,
 tasks:tasksPage,downloads:downloadsPage,subtitles:subtitlesPage,
 recognize:recognizePage,cache:cachePage,rapid:rapidPage,records:recordsPage,
 logs:logsPage,ai:aiPage,backup:backupPage,settings:settingsPage};
(routes[page]||dashboard)().catch(e=>{
 const app=$('#app');if(app)app.innerHTML=emptyState(e.message)});
if('serviceWorker' in navigator){navigator.serviceWorker.register('/sw.js').catch(()=>{})}
