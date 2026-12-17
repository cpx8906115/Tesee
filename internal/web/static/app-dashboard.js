'use strict';
/* Tesea Web UI — 仪表盘页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- dashboard ---------- */
const sysSection=(icon,name,inner,level)=>`<section class="sys-section${level?' level-'+level:''}">
 <h3><span class="sys-section-icon" aria-hidden="true">${icon}</span>${name}</h3>${inner}</section>`;
const sysRow=(label,value,main)=>`<div class="sys-row${main?' sys-row-main':''}"><span class="sys-label">${label}</span><span class="sys-value">${value}</span></div>`;
const meter=(pct,level)=>`<div class="meter"><div class="meter-fill${level?' level-'+level:''}" style="width:${Math.min(100,Math.max(0,pct))}%"></div></div>`;
const pctLevel=p=>p>=90?'error':p>=80?'warn':'';
async function dashboard(){
 const body=await shell('仪表盘');if(!body)return;
 const sys=el('details','card system-single drawer');sys.open=true;
 sys.innerHTML=`<summary class="system-panel-head drawer-head"><h2>当前系统情况</h2>
   <span class="badge badge-lg badge-muted" id="sys-level">加载中</span>
   <span class="system-updated" id="sys-updated"></span>
   <span class="drawer-chevron" aria-hidden="true"></span></summary>
  <div class="drawer-body"><div class="system-unavailable">加载中…</div></div>`;
 const biz=el('details','card biz-panel drawer');biz.open=true;
 biz.innerHTML=`<summary class="biz-panel-head drawer-head"><h2>业务概览</h2>
   <span class="drawer-chevron" aria-hidden="true"></span></summary>
  <div class="drawer-body"><div class="biz-strip" id="biz-strip"></div></div>`;
 /* 0.7.27: big-number business deck leads, system strip follows */
 body.append(biz,sys);
 const renderStatus=s=>{
  const memPct=s.mem_total?Math.round(s.mem_used/s.mem_total*100):0;
  const diskPct=s.disk_total?Math.round(s.disk_used/s.disk_total*100):0;
  const loadPct=s.cpus?Math.round(s.load1/s.cpus*100):0;
  const it=s.items||{};
  const level=(memPct>=90||diskPct>=90)?'error':(memPct>=80||diskPct>=80||(s.pending_total||0)>0)?'warn':'ok';
  const lvl=sys.querySelector('#sys-level');
  lvl.className='badge badge-lg '+(level==='error'?'badge-err':level==='warn'?'badge-warn':'badge-ok');
  lvl.textContent=level==='error'?'异常':level==='warn'?'需注意':'正常';
  sys.querySelector('#sys-updated').textContent='更新于 '+fmtTime(s.server_time);
  sys.querySelector('.drawer-body').innerHTML=`<div class="sys-sections">
   ${sysSection(ICON.cpu,'主机',
     sysRow('负载',loadPct+'%',true)+meter(loadPct,pctLevel(loadPct))+
     sysRow('负载均值',`${(+s.load1||0).toFixed(2)} · ${s.cpus||0} 核`)+
     sysRow('内存',`${fmtSize(s.mem_used)} / ${fmtSize(s.mem_total)} · ${memPct}%`)+
     meter(memPct,pctLevel(memPct))+
     sysRow('运行时间',fmtDur(s.uptime_sec)),pctLevel(Math.max(loadPct,memPct)))}
   ${sysSection(ICON.db,'存储',
     sysRow('数据盘',`${fmtSize(s.disk_used)} / ${fmtSize(s.disk_total)} · ${diskPct}%`,true)+
     meter(diskPct,pctLevel(diskPct))+
     sysRow('可用',fmtSize(s.disk_total-s.disk_used)),pctLevel(diskPct))}
   ${sysSection(ICON.film,'媒体',
     sysRow('条目',`电影 ${it.movie||0} · 剧集 ${it.series||0} · 集 ${it.episode||0}`,true)+
     sysRow('订阅',`${s.subs_following??0}/${s.subs_total??0}`)+
     sysRow('PT 站',s.pt_sites??0)+
     sysRow('今日解锁',s.unlocks_today??0))}
   ${sysSection(ICON.bolt,'Tesea',
     sysRow('版本','v'+esc(s.version))+
     sysRow('运行时长',fmtDur(s.uptime_sec))+
     sysRow('写路径',s.cloud_write?'开':'关')+
     sysRow('今日播放',`${s.today_play??0}`))}
  </div>`;
  const total=(it.movie||0)+(it.series||0)+(it.episode||0);
  biz.querySelector('#biz-strip').innerHTML=`
   <a class="biz-item" href="/subs"><span class="biz-item-head"><span class="dot dot-ok"></span><span class="biz-name">追更</span></span>
    <span class="biz-num">${s.subs_following}<span class="stat-sub"> / ${s.subs_total}</span></span>
    <span class="biz-sub">追更订阅 · 今日解锁 ${s.unlocks_today} · PT 站 ${s.pt_sites}</span></a>
   <a class="biz-item" href="/downloads"><span class="biz-item-head"><span class="dot ${(s.pending_total||0)>0?'dot-warn':'dot-ok'}"></span><span class="biz-name">归档</span></span>
    <span class="biz-num">${s.pending_total??0}</span>
    <span class="biz-sub">待处理 · 写路径${s.cloud_write?'开':'关'}</span></a>
   <a class="biz-item" href="/records?kind=play"><span class="biz-item-head"><span class="dot dot-ok"></span><span class="biz-name">播放</span></span>
    <span class="biz-num">${s.today_play??0}</span>
    <span class="biz-sub">今日播放</span></a>
   <a class="biz-item" href="/media"><span class="biz-item-head"><span class="dot dot-ok"></span><span class="biz-name">媒体库</span></span>
    <span class="biz-num">${total}</span>
    <span class="biz-sub">电影 ${it.movie||0} · 剧集 ${it.series||0} · 集 ${it.episode||0}</span></a>`;
 };
 let firstRefresh=true;
 const refresh=async()=>{if(document.hidden)return;
  /* First paint reuses the shell's in-flight status fetch;
     interval refreshes fetch fresh. */
  if(firstRefresh)firstRefresh=false;else statusPromise=null;
  const s=await loadStatus();
  if(s)renderStatus(s);
  else sys.querySelector('.drawer-body').innerHTML='<div class="system-unavailable">不可用</div>'};
 refresh();setInterval(refresh,30000);
 document.addEventListener('visibilitychange',()=>{if(!document.hidden)refresh()});
 /* poster wall: two rows, swipe left to load more */
 const card=el('details','card drawer');card.open=true;
 card.innerHTML=`<summary class="section-head drawer-head"><h2>媒体库</h2>
   <span class="drawer-chevron" aria-hidden="true"></span></summary>
  <div class="drawer-body">
   <div class="section-head" id="wall-actions">
    <a class="btn btn-sm" href="/media">打开海报墙</a>
    <a class="btn btn-sm" href="/libraries">媒体服务端面板</a>
   </div>
   <div class="poster-wall-grid" id="poster-wall" aria-label="最近入库海报，左滑加载更多"></div>
   <div class="poster-wall-status" id="wall-status" aria-live="polite"></div>
  </div>`;
 body.append(card);
 const wall=card.querySelector('#poster-wall');
 const wallStatus=card.querySelector('#wall-status');
 let offset=0,loading=false,done=false,cursor='';const seen=new Set();
 const setWallStatus=(text,retry)=>{wallStatus.innerHTML='';
  if(text)wallStatus.append(el('span','',esc(text)));
  if(retry){const b=el('button','btn btn-sm','重试');b.onclick=loadMore;wallStatus.append(b)}};
 const loadMore=async()=>{if(loading||done)return;loading=true;setWallStatus('正在加载…');
  try{const d=await api(`/api/media/items?limit=36&sort=added_desc${cursor?'&cursor='+encodeURIComponent(cursor):''}`);cursor=d.next_cursor||'';
   const items=d.items||[];
   for(const it of items){if(seen.has(it.id))continue;seen.add(it.id);wall.append(posterCard(it))}
   offset+=items.length;
   if(offset>=(d.total||0)||!items.length){done=true;
    if(!seen.size)wall.innerHTML=emptyState('媒体库暂无海报',true)}
   setWallStatus(done&&seen.size?'已加载全部':'');
  }catch(e){setWallStatus('加载失败',true)}loading=false};
 card.querySelector('#wall-actions').append(badgeBtn(()=>location.reload()));
 wall.addEventListener('scroll',()=>{
  if(wall.scrollWidth-wall.scrollLeft-wall.clientWidth<600)loadMore()});
 wall.addEventListener('wheel',e=>{if(e.ctrlKey||Math.abs(e.deltaX)>Math.abs(e.deltaY))return;
  if(wall.scrollWidth<=wall.clientWidth)return;
  wall.scrollLeft+=e.deltaY;e.preventDefault()},{passive:false});
 await loadMore();
}

