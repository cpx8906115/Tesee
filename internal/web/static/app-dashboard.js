'use strict';
/* Tesea Web UI — 仪表盘页（2026-12-18 按 Symedia 截图排版）:
   全幅 hero（最近入库）+ 海报条、系统占用卡（系统/任务切换、
   上下行速率曲线、CPU/MEM、硬盘分段条）、媒体库卡
   （媒体库/构成切换）+ 海报墙。 */
const fmtRate=n=>{n=+n||0;if(n<1024)return n.toFixed(n<10?1:0)+' B/s';
 if(n<1048576)return (n/1024).toFixed(1)+' KB/s';return (n/1048576).toFixed(1)+' MB/s'};
const spark=(up,down)=>{
 const pts=a=>{const m=Math.max(1,...up,...down);
  return a.map((v,i)=>`${(i/Math.max(1,a.length-1)*100).toFixed(1)},${(34-v/m*30).toFixed(1)}`).join(' ')};
 if(up.length<2){up=[up[0]||0,up[0]||0];down=[down[0]||0,down[0]||0]}
 const area=a=>`0,36 ${pts(a)} 100,36`;
 return `<svg class="dash-spark" viewBox="0 0 100 36" preserveAspectRatio="none" aria-hidden="true">
  <polygon class="spark-area-down" points="${area(down)}"/>
  <polygon class="spark-area-up" points="${area(up)}"/>
  <polyline class="spark-up" points="${pts(up)}"/><polyline class="spark-down" points="${pts(down)}"/></svg>`};
async function dashboard(){
 document.body.classList.add('is-dashboard');
 const body=await shell('仪表盘');if(!body)return;
 const hero=el('section','dash-hero');
 hero.innerHTML='<div class="dash-hero-empty">加载中…</div>';
 const sys=el('section','card dash-card');
 const media=el('section','card dash-card');
 body.append(hero,sys,media);
 let sysTab='system',mediaTab='library',lastStatus=null;
 const upHist=[],downHist=[];
 const seg=(opts,cur,fn)=>{const w=el('div','dash-seg');
  opts.forEach(([v,label])=>{const b=el('button','dash-seg-btn'+(v===cur?' active':''),label);
   b.type='button';b.onclick=()=>fn(v);w.append(b)});return w};
 const renderStatus=s=>{
  lastStatus=s;
  upHist.push(+s.net_up_bps||0);downHist.push(+s.net_down_bps||0);
  if(upHist.length>24){upHist.shift();downHist.shift()}
  const memPct=s.mem_total?Math.round(s.mem_used/s.mem_total*100):0;
  const diskPct=s.disk_total?Math.round(s.disk_used/s.disk_total*100):0;
  const loadPct=s.cpus?Math.min(100,Math.round(s.load1/s.cpus*100)):0;
  const it=s.items||{};
  sys.innerHTML='';
  const head=el('div','dash-card-head');
  head.innerHTML=`<span class="dash-card-icon">${ICON.cpu}</span><h2>系统占用</h2>`;
  head.append(seg([['system','系统'],['task','任务']],sysTab,v=>{sysTab=v;renderStatus(s)}));
  sys.append(head);
  if(sysTab==='task'){
   const grid=el('div','dash-task-grid');
   [['待处理',s.pending_total??0,'/logs'],['订阅',`${s.subs_following??0}/${s.subs_total??0}`,'/subs'],
    ['今日播放',s.today_play??0,'/records?kind=play'],['今日解锁',s.unlocks_today??0,'/records?kind=unlock'],
    /* PT 关闭时不亮 PT 入口（A1)，该格换插件。 */
    ptEnabledState?['PT 站',s.pt_sites??0,'/pt']:['插件','打开','/plugins'],
    ['写路径',s.cloud_write?'开':'关','/settings']]
    .forEach(([label,val,href])=>{const a=el('a','dash-task');
     a.href=href;a.innerHTML=`<span>${label}</span><strong>${esc(String(val))}</strong>`;grid.append(a)});
   sys.append(grid);
   const foot=el('div','dash-foot',`运行 ${fmtDur(s.uptime_sec)} · 更新于 ${fmtTime(s.server_time)}`);
   sys.append(foot);
  }else{
   const net=el('div','dash-net');
   net.innerHTML=`<div><span class="dash-net-label up">↑ 上传</span><strong>${fmtRate(s.net_up_bps)}</strong></div>
    <div><span class="dash-net-label down">↓ 下载</span><strong>${fmtRate(s.net_down_bps)}</strong></div>
    <div class="dash-spark-wrap">${spark(upHist,downHist)}</div>`;
   sys.append(net);
   const pills=el('div','dash-pills');
   pills.innerHTML=`<div class="dash-pill"><span>CPU</span><strong>${loadPct}%</strong><i style="--p:${loadPct}%"></i></div>
    <div class="dash-pill"><span>MEM</span><strong>${fmtSize(s.mem_used)}</strong><i style="--p:${memPct}%"></i></div>`;
   sys.append(pills);
   const segs=Array.from({length:24},(_,i)=>`<i class="${i<Math.round(diskPct/100*24)?'on':''}"></i>`).join('');
   const disk=el('div','dash-disk');
   disk.innerHTML=`<div class="dash-disk-row"><span>${ICON.db} 硬盘&nbsp; ${fmtSize(s.disk_used)} / ${fmtSize(s.disk_total)}</span><strong>${diskPct}%</strong></div>
    <div class="dash-disk-segs">${segs}</div>`;
   sys.append(disk);
  }
  /* 海报墙常驻：只清 mediaBody，wallWrap 不摘下重挂——每 10s 刷新
     若 media.innerHTML='' 后重 append wall，WKWebView 会把横向
     scrollLeft 归零，海报自己跳回第一组（2026-12-22 用户 截图）。 */
  mediaBody.innerHTML='';
  const mh=el('div','dash-card-head');
  mh.innerHTML=`<span class="dash-card-icon">${ICON.db}</span><h2>媒体库</h2>`;
  mh.append(seg([['library','媒体库'],['trend','构成']],mediaTab,v=>{mediaTab=v;renderStatus(s)}));
  mediaBody.append(mh);
  const works=(it.movie||0)+(it.series||0);
  if(mediaTab==='trend'){
   const rows=[['电影',it.movie||0],['电视剧',it.series||0],['集',it.episode||0]];
   const max=Math.max(1,...rows.map(r=>r[1]));
   const box=el('div','dash-trend');
   rows.forEach(([label,n])=>{const r=el('div','dash-trend-row');
    r.innerHTML=`<span>${label}</span><div class="dash-trend-bar"><i style="width:${Math.round(n/max*100)}%"></i></div><strong>${n}</strong>`;
    box.append(r)});
   mediaBody.append(box);
  }else{
   const big=el('div','dash-media-big');
   big.innerHTML=`<div><strong>${it.episode||0}</strong><span> 集</span></div><div class="dash-media-works">${works} 部</div>`;
   mediaBody.append(big);
   const sub=el('div','dash-foot',`电影 ${it.movie||0} · 电视剧 ${it.series||0} · 平均每部 ${it.series?Math.round((it.episode||0)/it.series):0} 集`);
   mediaBody.append(sub);
   if(s.items_stale){
    mediaBody.append(el('div','dash-foot','⚠ 媒体计数刷新失败，显示上次数据，稍后自动重试'));
   }
  }
  const actions=el('div','dash-actions');
  actions.innerHTML='<a class="btn btn-sm" href="/media">打开海报墙</a><a class="btn btn-sm" href="/libraries">媒体服务端面板</a>';
  actions.append(badgeBtn(()=>location.reload()));
  mediaBody.append(actions);
 };
 const mediaBody=el('div');media.append(mediaBody);
 const wallWrap=el('div');media.append(wallWrap);
 const wall=el('div','poster-wall-grid');wall.setAttribute('aria-label','最近入库海报，左滑加载更多');
 const wallStatus=el('div','poster-wall-status');wallStatus.setAttribute('aria-live','polite');
 wallWrap.append(wall,wallStatus);
 let heroItems=[],heroIdx=0,heroTimer=null,heroPaused=false,heroTouchX=null;
 const heroDetail=async i=>{const h=heroItems[i];if(!h||h._detail)return;
  h._detail=true;
  try{const det=await api('/api/media/items/'+h.id);
   if(det&&(det.overview||det.item))heroItems[i]={...h,...(det.item||det),_detail:true}}
  catch(e){}};
 const heroStop=()=>{if(heroTimer){clearInterval(heroTimer);heroTimer=null}};
 const heroStart=()=>{heroStop();
  if(heroItems.length<2||heroPaused||document.hidden)return;
  if(matchMedia('(prefers-reduced-motion: reduce)').matches)return;
  heroTimer=setInterval(()=>{if(!hero.isConnected){heroStop();return}
   if(document.hidden||heroPaused)return;
   heroIdx=(heroIdx+1)%heroItems.length;renderHero()},4500)};
 const heroGo=i=>{heroIdx=(i+heroItems.length)%heroItems.length;renderHero();heroStart()};
 const renderHero=()=>{
  const it=heroItems[heroIdx];if(!it)return;
  const img=it.backdrop_url||it.poster_url||'';
  hero.innerHTML=`${img?`<img class="dash-hero-img" src="${esc(img)}" alt="" onerror="this.remove()">`:''}
   <div class="dash-hero-shade"></div>
   <div class="dash-hero-body">
    <h1>${esc(it.name||'')}</h1>
    <div class="dash-hero-pills">
     ${it.community_rating?`<span class="dash-hero-pill rating">★ ${Number(it.community_rating).toFixed(1)}</span>`:''}
     ${it.year?`<span class="dash-hero-pill">${it.year}</span>`:''}
     <span class="dash-hero-pill">${esc(itemTypeLabel(it.type))}${it.episode_count?' · '+it.episode_count+' 集':''}${isAudioParent(it)&&it.child_count?' · '+it.child_count+' '+audioUnit(it):''}</span>
    </div>
    <p>${esc(it.overview||' ')}</p>
    <div class="dash-hero-btns">
     <a class="dash-hero-btn primary" href="/item?id=${it.id}">查看详情</a>
     <a class="dash-hero-btn glass" href="/subs?tab=discover">探索更多</a>
    </div>
    <div class="dash-hero-strip">${heroItems.slice(0,8).map((h,i)=>
      `<button type="button" class="dash-hero-thumb${i===heroIdx?' active':''}" data-i="${i}" aria-label="${esc(h.name||'')}">
       ${h.poster_url?`<img loading="lazy" src="${esc(h.poster_url)}" alt="" onerror="this.remove()">`:''}
       <span>${posterFallback(h)}</span></button>`).join('')}
    </div>
    ${heroItems.length>1?'<div class="dash-hero-progress" aria-hidden="true"><i></i></div>':''}
   </div>`;
  hero.classList.toggle('is-paused',heroPaused);
  hero.classList.remove('dash-hero-swap');void hero.offsetWidth;
  hero.classList.add('dash-hero-swap');
  hero.querySelectorAll('.dash-hero-thumb').forEach(b=>b.onclick=()=>heroGo(+b.dataset.i));
  /* Centre the active thumb by scrolling ONLY the strip. scrollIntoView
     here also scrolls the page itself in WKWebView, so every 4.5s
     carousel tick yanked the dashboard back up to the hero while the
     user was reading further down (2026-12-18). */
  const strip=hero.querySelector('.dash-hero-strip');
  const active=hero.querySelector('.dash-hero-thumb.active');
  if(strip&&active){
   const left=strip.scrollLeft+active.getBoundingClientRect().left
    -strip.getBoundingClientRect().left-(strip.clientWidth-active.clientWidth)/2;
   strip.scrollTo({left,behavior:'smooth'})}
  heroDetail(heroIdx).then(()=>{const p=hero.querySelector('.dash-hero-body p');
   if(heroItems[heroIdx]&&heroItems[heroIdx].overview&&p&&!p.textContent.trim())renderHero()});
  heroDetail((heroIdx+1)%heroItems.length);
 };
 hero.addEventListener('pointerenter',()=>{heroPaused=true;hero.classList.add('is-paused');heroStop()});
 hero.addEventListener('pointerleave',()=>{heroPaused=false;hero.classList.remove('is-paused');renderHero();heroStart()});
 hero.addEventListener('focusin',()=>{heroPaused=true;heroStop()});
 hero.addEventListener('focusout',()=>{heroPaused=false;heroStart()});
 hero.addEventListener('touchstart',e=>{
  heroTouchX=e.target.closest('.dash-hero-strip')?null:e.touches[0].clientX;
  heroPaused=true;hero.classList.add('is-paused');heroStop()},{passive:true});
 hero.addEventListener('touchend',e=>{heroPaused=false;
  if(heroTouchX!==null){const dx=e.changedTouches[0].clientX-heroTouchX;
   if(Math.abs(dx)>48){heroGo(heroIdx+(dx<0?1:-1));heroTouchX=null;return}}
  heroTouchX=null;heroStart()},{passive:true});
 /* Named + self-removing: every dashboard mount used to add
    another permanent visibilitychange listener (and the
    status interval below never cleared), so navigating
    away and back stacked duplicate refreshers forever
    (B8, 2026-12-25). */
 const heroVis=()=>{
  if(!hero.isConnected){document.removeEventListener('visibilitychange',heroVis);heroStop();return}
  if(document.hidden)heroStop();else heroStart()};
 document.addEventListener('visibilitychange',heroVis);
 let offset=0,loading=false,done=false,cursor='';const seen=new Set();
 const setWallStatus=(text,retry)=>{wallStatus.innerHTML='';
  if(text)wallStatus.append(el('span','',esc(text)));
  if(retry){const b=el('button','btn btn-sm','重试');b.onclick=loadMore;wallStatus.append(b)}};
 const loadMore=async()=>{if(loading||done)return;loading=true;setWallStatus('正在加载…');
  /* 仪表盘只显示影视：hero+海报墙同源，types 限定电影/剧集，
     音乐专辑/有声书不进（音乐库与 8320 货架不受影响）。 */
  try{const d=await api(`/api/media/items?limit=36&sort=added_desc&types=movie,series${cursor?'&cursor='+encodeURIComponent(cursor):''}`);
   cursor=d.next_cursor||'';
   const items=d.items||[];
   if(!heroItems.length&&items.length){
    heroItems=(items.filter(x=>x.poster_url||x.backdrop_url).length?items.filter(x=>x.poster_url||x.backdrop_url):items).slice(0,8);
    if(heroItems.length){
     renderHero();heroStart();
    }else hero.innerHTML='<div class="dash-hero-empty">媒体库暂无海报</div>';
   }
   for(const it of items){if(seen.has(it.id))continue;seen.add(it.id);wall.append(posterCard(it))}
   offset+=items.length;
   if(offset>=(d.total||0)||!items.length){done=true;
    if(!seen.size){wall.innerHTML=emptyState('媒体库暂无海报',true,'影片入库并刮削海报后会出现在这里。');
     hero.innerHTML='<div class="dash-hero-empty">媒体库暂无海报</div>'}}
   setWallStatus(done&&seen.size?'已加载全部':'');
  }catch(e){setWallStatus('加载失败',true);
   if(!heroItems.length)hero.innerHTML='<div class="dash-hero-empty">加载失败</div>'}
  loading=false};
 wall.addEventListener('scroll',()=>{
  if(wall.scrollWidth-wall.scrollLeft-wall.clientWidth<600)loadMore()});
 /* C1: 进详情前存海报墙状态（页滚动/墙横滑/已加载数），
    返回仪表盘时恢复，不再跳回第一组。 */
 const saveWallReturn=()=>{try{sessionStorage.setItem('tesea-dash-return',
  JSON.stringify({y:window.scrollY,wall:wall.scrollLeft,loaded:offset,at:Date.now()}))}catch(e){}};
 wall.addEventListener('click',e=>{if(e.target.closest('a'))saveWallReturn()},true);
 hero.addEventListener('click',e=>{if(e.target.closest('a[href^="/item"]'))saveWallReturn()},true);
 wall.addEventListener('wheel',e=>{if(e.ctrlKey||Math.abs(e.deltaX)>Math.abs(e.deltaY))return;
  if(wall.scrollWidth<=wall.clientWidth)return;
  wall.scrollLeft+=e.deltaY;e.preventDefault()},{passive:false});
 let firstRefresh=true,refreshTimer=null;
 const stopRefresh=()=>{if(refreshTimer){clearInterval(refreshTimer);refreshTimer=null}
  document.removeEventListener('visibilitychange',refreshVis)};
 const refresh=async()=>{
  if(!sys.isConnected){stopRefresh();return}
  if(document.hidden)return;
  if(firstRefresh)firstRefresh=false;else statusPromise=null;
  const s=await loadStatus();
  if(!sys.isConnected){stopRefresh();return}
  if(s)renderStatus(s);
  else if(!lastStatus){sys.innerHTML='<div class="system-unavailable">不可用</div>'}};
 const refreshVis=()=>{
  if(!sys.isConnected){stopRefresh();return}
  if(!document.hidden)refresh()};
 refresh();refreshTimer=setInterval(refresh,10000);
 document.addEventListener('visibilitychange',refreshVis);
 await loadMore();
 /* C1 恢复：补齐已加载页数后还原横滑与页滚动（30 分钟内有效，一次性）。 */
 try{
  const raw=sessionStorage.getItem('tesea-dash-return');
  if(raw){
   sessionStorage.removeItem('tesea-dash-return');
   const saved=JSON.parse(raw);
   if(saved&&Date.now()-saved.at<30*60*1000){
    while(offset<(saved.loaded||0)&&!done){
     const before=offset;await loadMore();if(offset===before)break}
    wall.scrollLeft=saved.wall||0;
    if(saved.y>0){window.scrollTo(0,saved.y);
     setTimeout(()=>window.scrollTo(0,saved.y),120)}
   }
  }
 }catch(e){}
}
