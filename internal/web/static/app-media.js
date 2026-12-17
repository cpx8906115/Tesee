'use strict';
/* Tesea Web UI — 媒体墙/详情/播放/媒体服务端页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- media library entry ---------- */
/* /media (dashboard/search/bookmark links) jumps same-page to
   the media web UI on :8320 instead of rendering a local wall —
   collections/recommendations/resume live there. */
async function mediaPage(){
 const me=await api('/api/auth/me').catch(()=>null);
 if(!me){location.href='/login';return}
 const app=$('#app');
 app.innerHTML='';
 const card=el('div','card');
 card.innerHTML='<h2>媒体库</h2>';
 const note=el('p','muted','正在打开媒体库…');
 const manual=el('a','btn btn-primary','打开媒体库');
 manual.href=mediaBase()+'/';
 manual.onclick=e=>{e.preventDefault();gotoMedia(manual.href)};
 card.append(note,manual);app.append(card);
 gotoMedia();
}

/* ---------- item detail ---------- */
async function itemPage(){
 const id=qs.get('id');const body=await shell('详情',{head:false});if(!body)return;
 let it;try{it=await api('/api/media/items/'+id)}
 catch(e){body.innerHTML=emptyState(e.message);return}
 const wrap=el('div','media-detail');
 const rating=it.community_rating?
  `<span class="media-rating">★ ${Number(it.community_rating).toFixed(1)}</span>`:'';
 wrap.innerHTML=`
  <div class="media-backdrop">${it.poster_url?`<img src="${esc(it.poster_url)}" alt="" onerror="this.remove()">`:''}</div>
  <div class="card media-detail-card"><div class="media-detail-head">
   <span class="media-detail-poster-wrap">
    <span class="media-poster-fallback" aria-hidden="true">${esc((it.name||'?').slice(0,1))}</span>
    ${it.poster_url?`<img class="media-detail-poster" src="${esc(it.poster_url)}" alt="${esc(it.name||'')} 海报" onerror="this.classList.add('is-broken')">`:''}
    ${((it.type==='series'||it.type==='season')&&(it.episode_count||it.child_count))?`<span class="media-count-badge" title="已入库 ${it.episode_count||it.child_count} 集">${it.episode_count||it.child_count}集</span>`:''}
   </span>
   <div class="media-detail-main">
    <h1 class="page-title media-detail-title">${esc(it.name)}</h1>
    <p class="media-detail-meta">${[it.year,rating,
      it.file_size?fmtSize(it.file_size):''].filter(Boolean).join('<span aria-hidden="true">·</span>')}</p>
    ${(it.genres||[]).length?`<div class="media-genres">${it.genres.map(g=>`<span class="badge badge-muted">${esc(g)}</span>`).join('')}</div>`:''}
    ${it.overview?`<p class="media-overview">${esc(it.overview)}</p>`:''}
    <div class="btn-row" id="ops"></div>
   </div>
  </div></div>`;
 body.append(wrap);
 const ops=wrap.querySelector('#ops');
 if(['movie','episode','video'].includes(it.type)){
  const play=el('button','btn btn-primary',it.position_ticks?'继续播放':'播放');
  play.onclick=()=>location.href='/play?id='+it.id;ops.append(play)}
 const playedBtn=el('button','btn',it.played?'标为未看':'标为已看');
 onBusy(playedBtn,async()=>{await api(`/api/media/items/${it.id}/played`,
  {method:'POST',body:JSON.stringify({played:!it.played})});location.reload()});
 ops.append(playedBtn);
 const scrape=el('button','btn','重新刮削');
 scrape.onclick=async()=>{scrape.disabled=true;
  try{await api(`/api/media/items/${it.id}/scrape`,{method:'POST'});location.reload()}
  catch(e){toastError(e.message);scrape.disabled=false}};
 ops.append(scrape);
 if(it.type==='series'||it.type==='season'){
  let kids={items:[],total:0};
  try{for(let off=0;;off+=500){
   const pg=await api(`/api/media/items?parent_id=${it.id}&limit=500&offset=${off}&sort=episode`);
   kids.items.push(...(pg.items||[]));kids.total=pg.total??kids.items.length;
   if(!pg.items||pg.items.length<500||kids.items.length>=kids.total)break}}
  catch(e){body.append(errorState(e.message,()=>location.reload()));return}
  const card=el('div','card');
  card.innerHTML=`<h2>${it.type==='series'?'季集':'集'}（${kids.total??kids.items.length}）</h2>`;
  const list=el('ol','media-episodes');
  for(const k of kids.items){
   const li=el('li','media-episode');
   const no=k.type==='episode'?`E${k.episode_no}`:(k.season_no?'S'+k.season_no:'—');
   const label=k.type==='episode'&&k.season_no?`S${String(k.season_no).padStart(2,'0')}E${String(k.episode_no).padStart(2,'0')}`:no;
   li.innerHTML=`<a class="media-episode-link" href="${k.type==='episode'?'/play?id=':'/item?id='}${k.id}">
     <span class="media-episode-no">${label}</span>
     <span class="media-episode-title">${esc(k.name)}</span></a>
    <span class="media-episode-meta">${k.episode_count?k.episode_count+' 集 · ':''}${fmtTime(k.added_at)}${k.played?' · 已看':''}</span>
    ${k.type==='episode'?`<a class="media-episode-meta" href="/item?id=${k.id}">详情</a>`:''}`;
   list.append(li)}
  if(!kids.items.length)list.innerHTML=emptyState('暂无',true);
  card.append(list);body.append(card)}
}

/* ---------- player ---------- */
async function playPage(){
 const id=qs.get('id');
 const back=el('a','btn btn-sm','返回详情');back.href='/item?id='+id;
 const body=await shell('播放',{headAction:back});if(!body)return;
 let it;try{it=await api('/api/media/items/'+id)}
 catch(e){body.innerHTML=emptyState(e.message);return}
 document.querySelector('.page-title').textContent=
  (it.series_name?it.series_name+' · ':'')+it.name;
 document.querySelector('.page-title').classList.add('media-play-title');
 const card=el('div','card media-player-card');
 const video=el('video','media-player');
 video.controls=true;video.autoplay=true;video.playsInline=true;
 video.src=`/api/media/items/${it.id}/stream`;card.append(video);
 const versionsRow=el('div','version-row');card.append(versionsRow);
 const bar=el('div','toolbar');bar.style.marginTop='10px';
 bar.innerHTML=`<select id="audio" title="音轨" aria-label="音轨"><option value="">音轨</option></select>
  <button class="media-ctl-btn" id="chapPrev">上一章</button>
  <button class="media-ctl-btn" id="chapNext">下一章</button>
  <label class="small muted" style="display:inline-flex;gap:6px;align-items:center"><input type="checkbox" id="autoNext" checked> 自动连播</label>
  <span class="muted small" id="stat"></span>`;
 card.append(bar);
 const actions=el('div','btn-row');
 actions.innerHTML=`<a class="btn" href="/item?id=${it.id}">条目详情</a><a class="btn" href="/media">媒体库首页</a>`;
 card.append(actions);body.append(card);
 let versions;try{versions=await api(`/api/media/items/${it.id}/versions`)}
 catch(e){versions=[it];toastError('版本列表加载失败：'+e.message)}
 versions.forEach((v,i)=>{
  const b=el('button','media-version-btn'+(v.id===it.id?' is-active':''),
   esc((i===0?'当前 · ':'')+((v.path||'').split('/').pop()||v.name)+(v.file_size?' · '+fmtSize(v.file_size):'')));
  b.setAttribute('aria-pressed',String(v.id===it.id));
  b.onclick=()=>{if(v.id!==it.id)location.href='/play?id='+v.id};
  versionsRow.append(b)});
 const chapters=it.chapters||[];
 const seekChap=dir=>{if(!chapters.length){toast('无章节信息');return}
  const t=video.currentTime;
  const target=dir>0?chapters.find(c=>c.start>t+1):[...chapters].reverse().find(c=>c.start<t-2);
  if(target)video.currentTime=target.start};
 bar.querySelector('#chapPrev').onclick=()=>seekChap(-1);
 bar.querySelector('#chapNext').onclick=()=>seekChap(1);
 let startReported=false;
 const reportStart=()=>{if(startReported)return;startReported=true;report('start')};
 video.addEventListener('seeked',reportStart,{once:true});
 video.addEventListener('loadedmetadata',()=>{
  if(it.position_ticks)video.currentTime=it.position_ticks/1e7;
  else reportStart();
  const sel=bar.querySelector('#audio');
  const tracks=video.audioTracks;
  if(tracks&&tracks.length){sel.innerHTML='';
   for(let i=0;i<tracks.length;i++){const o=el('option','',tracks[i].label||('音轨 '+(i+1)));o.value=i;sel.append(o)}
   sel.onchange=()=>{for(let i=0;i<tracks.length;i++)tracks[i].enabled=i===+sel.value};
  }else sel.innerHTML='<option value="">音轨（浏览器不支持切换）</option>'});
 const report=event=>api(`/api/media/items/${it.id}/progress`,{method:'POST',
  body:JSON.stringify({position_ticks:Math.floor(video.currentTime*1e7),event})}).catch(()=>{});
 /* start is reported from loadedmetadata/seeked above: firing
    it now would send position 0 and (pre-fix) erase resume. */
 let last=0;
 video.addEventListener('timeupdate',()=>{const now=Date.now();
  bar.querySelector('#stat').textContent=
   `${Math.floor(video.currentTime/60)}:${String(Math.floor(video.currentTime%60)).padStart(2,'0')}`+
   (video.duration?` / ${Math.floor(video.duration/60)}:${String(Math.floor(video.duration%60)).padStart(2,'0')}`:'');
  if(now-last>10000){last=now;report('progress')}});
 video.addEventListener('pause',()=>report('progress'));
 let ended=false;
 video.addEventListener('ended',async()=>{if(ended)return;ended=true;
  await report('stopped');
  await api(`/api/media/items/${it.id}/played`,{method:'POST',
   body:JSON.stringify({played:true})}).catch(()=>{});
  if(!bar.querySelector('#autoNext').checked)return;
  try{const next=await api(`/api/media/items/${it.id}/next`);
   location.href='/play?id='+next.id}catch(e){toast('已是最后一集')}});
 video.addEventListener('error',()=>toast('播放失败：源不可达或浏览器不支持该编码'));
}

/* ---------- libraries （媒体服务端） ---------- */
async function librariesPage(){
 const body=await shell('媒体库管理');if(!body)return;
 const status=await loadStatus().catch(()=>({}))||{};
 const svc=sectionCard('服务状态');
 svc.append(recCard('媒体服务端',`<span>版本 v${esc(status.version||version)} · 条目 ${Object.values(status.items||{}).reduce((a,n)=>a+n,0)} · 今日播放 ${status.today_play??0}</span>`,
  [opBtn('打开海报墙',()=>location.href='/media'),opBtn('服务端设置',()=>location.href='/settings')]));
 body.append(svc);
 const form=el('div','card');
 form.innerHTML=`<h2>添加媒体库</h2><div class="toolbar" style="margin:0">
  <input id="name" placeholder="名称">
  <select id="type"><option value="movies">电影</option><option value="tvshows">剧集</option>
  <option value="homevideos">家庭视频</option><option value="mixed">混合</option></select>
  <input id="root" placeholder="根路径" style="flex:1;min-width:160px">
  <button class="btn btn-primary" id="create">创建</button></div>`;
 body.append(form);
 onBusy(form.querySelector('#create'),async()=>{
  await api('/api/libraries',{method:'POST',body:JSON.stringify({
   name:form.querySelector('#name').value.trim(),type:form.querySelector('#type').value,
   root:form.querySelector('#root').value.trim()})});location.reload()});
 const list=el('div','list');list.innerHTML=loadingState();body.append(list);
 let libs=[];try{libs=await api('/api/libraries');list.innerHTML=''}
 catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()))}
 for(const lib of libs){
  const roots=(lib.roots||[]).map(r=>r.path);
  const c=recCard(`${lib.name}（${lib.item_count||0}）`,
   `<span class="badge badge-muted">${esc(libTypeLabel(lib.type))}</span>`,[
   opBtn('扫描',async()=>{try{await api(`/api/libraries/${lib.id}/scan`,
     {method:'POST',body:JSON.stringify({async:true})});toast('扫描已启动')}catch(e){toastError(e.message)}}),
   opBtn('试扫',async()=>{try{const r=await api(`/api/libraries/${lib.id}/scan/dry-run`,
     {method:'POST',body:JSON.stringify({})});
     const roots=r.roots||[];
     toast('试扫完成（未写入）：'+roots.map(x=>x.error?`${x.path} ${x.error}`:
      `发现 ${x.seen} · 新增 ${x.new} · 变更 ${x.changed} · 未变 ${x.unchanged} · 预估缺失 ${x.would_missing}（将删 ${x.would_delete}）${x.note?' · '+x.note:''}`).join('；')||'无根');
    }catch(e){toastError(e.message)}}),
   opBtn('加根',async()=>{const p=await promptModal('根路径');if(!p)return;
     try{await api(`/api/libraries/${lib.id}/roots`,{method:'POST',body:JSON.stringify({path:p})});location.reload()}
     catch(e){toastError(e.message)}}),
   opBtn('删除',async()=>{if(!await confirmModal(`删除库「${lib.name}」？条目一并删除`))return;
     try{await api('/api/libraries/'+lib.id,{method:'DELETE'});location.reload()}catch(e){toastError(e.message)}},'btn-danger')],
   roots.join(' · '));
  list.append(c)}
 if(!libs.length&&!list.querySelector('.empty-state'))list.innerHTML=emptyState('暂无媒体库');
 let runs=[];try{runs=await api('/api/scan-runs?limit=20')}catch(e){runs=null}
 const activity=sectionCard('播放活动');
 let plays=[];try{plays=await api('/api/records?kind=play&limit=10')}catch(e){plays=null}
 const al=el('div','list');
 if(plays===null)al.append(errorState('播放活动加载失败',()=>location.reload()));
 (plays||[]).forEach(r=>al.append(recCard(r.title||'—',
  `${statusTag(r.status)}<span>${fmtTime(r.created_at)}</span>`)));
 if(plays&&!plays.length)al.innerHTML=emptyState('暂无播放活动',true);
 activity.append(al);body.append(activity);
 if(runs===null)body.append(errorState('扫描记录加载失败',()=>location.reload()));
 if(runs&&runs.length){const card=el('div','card');card.innerHTML='<h2>扫描记录</h2>';
  const l=el('div','list');
  runs.forEach(r=>l.append(recCard(`库 ${r.library_id}`,
   `${statusTag(r.status)}<span>发现 ${r.seen} · 新增 ${r.added} · 移除 ${r.removed} · 缺失 ${r.missing||0}</span><span>${fmtTime(r.started_at)}</span>${r.error?`<span>${esc(r.error)}</span>`:''}`)));
  card.append(l);body.append(card)}
}

