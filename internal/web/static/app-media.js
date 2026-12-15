'use strict';
/* Tesea Web UI — 媒体墙/详情/播放/媒体服务端页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- media wall ---------- */
async function mediaPage(){
 const body=await shell('媒体库');if(!body)return;
 const libs=await api('/api/libraries').catch(()=>[]);
 let libFilter='';
 if(libs.length){
  const cards=el('div','media-lib-cards');cards.setAttribute('aria-label','媒体库列表');
  libs.forEach(lib=>{
   const c=el('button','media-lib-card',
    `<span class="media-lib-name">${esc(lib.name)}</span>
     <span class="media-lib-meta"><span class="badge badge-muted">${esc({movies:'电影',tvshows:'剧集',homevideos:'家庭视频',mixed:'混合'}[lib.type]||lib.type)}</span>${lib.item_count||0} 个条目</span>`);
   c.onclick=()=>{libFilter=libFilter===String(lib.id)?'':String(lib.id);
    [...cards.children].forEach(x=>x.classList.toggle('is-active',x===c&&!!libFilter));
    const sel=$('#lib');if(sel)sel.value=libFilter;load(true)};
   cards.append(c)});
  body.append(cards)}
 const bar=el('div','toolbar');
 bar.innerHTML=`<input type="search" id="q" placeholder="搜索">
  <select id="lib" aria-label="媒体库"><option value="">全部库</option>${libs.map(l=>`<option value="${l.id}">${esc(l.name)}</option>`).join('')}</select>
  <select id="sort" aria-label="排序"><option value="added_desc">最近添加</option><option value="name">名称</option>
  <option value="year_desc">年份</option><option value="rating_desc">评分</option></select>`;
 body.append(bar);
 const section=el('section','card media-section');
 section.innerHTML='<h2>最近添加</h2>';
 const reco=sectionCard('今日推荐');
 reco.append(el('div','',emptyState('暂无推荐',true)));
 const collections=sectionCard('合集');
 collections.append(el('div','',emptyState('暂无合集',true)));
 const resume=sectionCard('继续观看');
 resume.append(el('div','',emptyState('暂无继续观看',true)));
 body.append(reco,collections,resume);
 const grid=el('div','media-grid');section.append(grid);
 const status=el('div','media-load-status');status.setAttribute('role','status');
 const sentinel=el('div');sentinel.style.height='1px';
 section.append(status,sentinel);body.append(section);
 let offset=0,total=0,loading=false,cursor='';
 const load=async reset=>{if(loading&&!reset)return;loading=true;
  if(reset){offset=0;cursor='';grid.innerHTML=''}
  const p=new URLSearchParams({limit:72,sort:$('#sort').value});if(cursor)p.set('cursor',cursor);
  if($('#q').value.trim())p.set('search',$('#q').value.trim());
  if(libFilter)p.set('library_id',libFilter);
  status.textContent='正在加载…';
  try{const d=await api('/api/media/items?'+p);total=d.total;
   d.items.forEach(it=>grid.append(posterCard(it)));offset+=d.items.length;cursor=d.next_cursor||'';
   if(!offset)grid.innerHTML=emptyState('暂无条目',true);
   status.textContent=total?`已加载 ${Math.min(offset,total)} / 共 ${total} 个条目`:'';
  }catch(e){status.innerHTML='';status.append(el('span','','加载失败'));
   const b=el('button','btn btn-sm','重试');b.onclick=()=>load(reset);status.append(b)}
  loading=false};
 bar.append(badgeBtn(()=>load(true)));
 let deb;$('#q').addEventListener('input',()=>{clearTimeout(deb);deb=setTimeout(()=>load(true),300)});
 $('#lib').onchange=e=>{libFilter=e.target.value;load(true)};
 $('#sort').onchange=()=>load(true);
 const io=new IntersectionObserver(es=>{if(es[0].isIntersecting&&offset<total)load(false)},{rootMargin:'600px'});
 io.observe(sentinel);
 load(true);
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
   </span>
   <div class="media-detail-main">
    <h1 class="page-title media-detail-title">${esc(it.name)}</h1>
    <p class="media-detail-meta">${[it.year,rating,
      it.episode_count?it.episode_count+' 集':'',
      it.file_size?fmtSize(it.file_size):''].filter(Boolean).join('<span aria-hidden="true">·</span>')}</p>
    ${(it.genres||[]).length?`<div class="media-genres">${it.genres.map(g=>`<span class="badge badge-muted">${esc(g)}</span>`).join('')}</div>`:''}
    ${it.overview?`<p class="media-overview">${esc(it.overview)}</p>`:''}
    <div class="btn-row" id="ops"></div>
    ${it.path?`<p class="muted small" style="word-break:break-all;margin:12px 0 0">${esc(it.path)}</p>`:''}
   </div>
  </div></div>`;
 body.append(wrap);
 const ops=wrap.querySelector('#ops');
 if(['movie','episode','video'].includes(it.type)){
  const play=el('button','btn btn-primary',it.position_ticks?'继续播放':'播放');
  play.onclick=()=>location.href='/play?id='+it.id;ops.append(play)}
 const playedBtn=el('button','btn',it.played?'标为未看':'标为已看');
 playedBtn.onclick=async()=>{await api(`/api/media/items/${it.id}/played`,
  {method:'POST',body:JSON.stringify({played:!it.played})});location.reload()};
 ops.append(playedBtn);
 const scrape=el('button','btn','重新刮削');
 scrape.onclick=async()=>{scrape.disabled=true;
  try{await api(`/api/media/items/${it.id}/scrape`,{method:'POST'});location.reload()}
  catch(e){toast(e.message);scrape.disabled=false}};
 ops.append(scrape);
 if(it.type==='series'||it.type==='season'){
  const kids=await api(`/api/media/items?parent_id=${it.id}&limit=500&sort=episode`).catch(()=>({items:[]}));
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
  <button class="media-ctl-btn" id="subMinus" title="字幕提前 0.5 秒">字幕 −0.5</button>
  <span class="muted small" id="subOff">偏移 0s</span>
  <button class="media-ctl-btn" id="subPlus" title="字幕延后 0.5 秒">字幕 +0.5</button>
  <button class="media-ctl-btn" id="chapPrev">上一章</button>
  <button class="media-ctl-btn" id="chapNext">下一章</button>
  <label class="small muted" style="display:inline-flex;gap:6px;align-items:center"><input type="checkbox" id="autoNext" checked> 自动连播</label>
  <span class="muted small" id="stat"></span>`;
 card.append(bar);
 const actions=el('div','btn-row');
 actions.innerHTML=`<a class="btn" href="/item?id=${it.id}">条目详情</a><a class="btn" href="/media">媒体库首页</a>`;
 card.append(actions);body.append(card);
 const versions=await api(`/api/media/items/${it.id}/versions`).catch(()=>[it]);
 versions.forEach((v,i)=>{
  const b=el('button','media-version-btn'+(v.id===it.id?' is-active':''),
   esc((i===0?'当前 · ':'')+((v.path||'').split('/').pop()||v.name)+(v.file_size?' · '+fmtSize(v.file_size):'')));
  b.setAttribute('aria-pressed',String(v.id===it.id));
  b.onclick=()=>{if(v.id!==it.id)location.href='/play?id='+v.id};
  versionsRow.append(b)});
 let subOffset=0;
 const applyOffset=()=>{bar.querySelector('#subOff').textContent='偏移 '+subOffset.toFixed(1)+'s';
  for(const t of video.textTracks){if(!t.cues)continue;
   for(const cue of t.cues){if(cue._orig==null){cue._orig=[cue.startTime,cue.endTime]}
    cue.startTime=cue._orig[0]+subOffset;cue.endTime=cue._orig[1]+subOffset}}};
 bar.querySelector('#subMinus').onclick=()=>{subOffset-=0.5;applyOffset()};
 bar.querySelector('#subPlus').onclick=()=>{subOffset+=0.5;applyOffset()};
 const chapters=it.chapters||[];
 const seekChap=dir=>{if(!chapters.length){toast('无章节信息');return}
  const t=video.currentTime;
  const target=dir>0?chapters.find(c=>c.start>t+1):[...chapters].reverse().find(c=>c.start<t-2);
  if(target)video.currentTime=target.start};
 bar.querySelector('#chapPrev').onclick=()=>seekChap(-1);
 bar.querySelector('#chapNext').onclick=()=>seekChap(1);
 video.addEventListener('loadedmetadata',()=>{
  if(it.position_ticks)video.currentTime=it.position_ticks/1e7;
  const sel=bar.querySelector('#audio');
  const tracks=video.audioTracks;
  if(tracks&&tracks.length){sel.innerHTML='';
   for(let i=0;i<tracks.length;i++){const o=el('option','',tracks[i].label||('音轨 '+(i+1)));o.value=i;sel.append(o)}
   sel.onchange=()=>{for(let i=0;i<tracks.length;i++)tracks[i].enabled=i===+sel.value};
  }else sel.innerHTML='<option value="">音轨（浏览器不支持切换）</option>'});
 const report=event=>api(`/api/media/items/${it.id}/progress`,{method:'POST',
  body:JSON.stringify({position_ticks:Math.floor(video.currentTime*1e7),event})}).catch(()=>{});
 report('start');
 let last=0;
 video.addEventListener('timeupdate',()=>{const now=Date.now();
  bar.querySelector('#stat').textContent=
   `${Math.floor(video.currentTime/60)}:${String(Math.floor(video.currentTime%60)).padStart(2,'0')}`+
   (video.duration?` / ${Math.floor(video.duration/60)}:${String(Math.floor(video.duration%60)).padStart(2,'0')}`:'');
  if(now-last>10000){last=now;report('progress')}});
 video.addEventListener('pause',()=>report('progress'));
 video.addEventListener('ended',async()=>{await report('stopped');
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
 form.querySelector('#create').onclick=async()=>{try{
  await api('/api/libraries',{method:'POST',body:JSON.stringify({
   name:form.querySelector('#name').value.trim(),type:form.querySelector('#type').value,
   root:form.querySelector('#root').value.trim()})});location.reload()}catch(e){toast(e.message)}};
 const libs=await api('/api/libraries').catch(()=>[]);
 const list=el('div','list');body.append(list);
 for(const lib of libs){
  const roots=(lib.roots||[]).map(r=>r.path);
  const c=recCard(`${lib.name}（${lib.item_count||0}）`,
   `<span class="badge badge-muted">${esc({movies:'电影',tvshows:'剧集',homevideos:'家庭视频',mixed:'混合'}[lib.type]||lib.type)}</span>`,[
   opBtn('扫描',async()=>{try{await api(`/api/libraries/${lib.id}/scan`,
     {method:'POST',body:JSON.stringify({async:true})});toast('扫描已启动')}catch(e){toast(e.message)}}),
   opBtn('试扫',async()=>{try{const r=await api(`/api/libraries/${lib.id}/scan/dry-run`,
     {method:'POST',body:JSON.stringify({})});
     const roots=r.roots||[];
     toast('试扫完成（未写入）：'+roots.map(x=>x.error?`${x.path} ${x.error}`:
      `发现 ${x.seen} · 新增 ${x.new} · 变更 ${x.changed} · 未变 ${x.unchanged} · 预估缺失 ${x.would_missing}（将删 ${x.would_delete}）${x.note?' · '+x.note:''}`).join('；')||'无根');
    }catch(e){toast(e.message)}}),
   opBtn('加根',async()=>{const p=prompt('根路径');if(!p)return;
     try{await api(`/api/libraries/${lib.id}/roots`,{method:'POST',body:JSON.stringify({path:p})});location.reload()}
     catch(e){toast(e.message)}}),
   opBtn('删除',async()=>{if(!confirm(`删除库「${lib.name}」？条目一并删除`))return;
     try{await api('/api/libraries/'+lib.id,{method:'DELETE'});location.reload()}catch(e){toast(e.message)}},'btn-danger')],
   roots.join(' · '));
  list.append(c)}
 if(!libs.length)list.innerHTML=emptyState('暂无媒体库');
 const runs=await api('/api/scan-runs?limit=20').catch(()=>[]);
 const pending=sectionCard('待确认');
 pending.append(el('div','',emptyState('暂无待确认条目',true)));body.append(pending);
 const backfill=sectionCard('元数据回填');
 backfill.append(recCard('回填任务','<span>未运行</span>',
  [opBtn('启动回填',()=>toast('回填未启用：配 TMDB key 后可用'))]));body.append(backfill);
 const activity=sectionCard('播放活动');
 const plays=await api('/api/records?kind=play&limit=10').catch(()=>[]);
 const al=el('div','list');
 (plays||[]).forEach(r=>al.append(recCard(r.title||'—',
  `${statusTag(r.status)}<span>${fmtTime(r.created_at)}</span>`)));
 if(!(plays||[]).length)al.innerHTML=emptyState('暂无播放活动',true);
 activity.append(al);body.append(activity);
 if(runs.length){const card=el('div','card');card.innerHTML='<h2>扫描记录</h2>';
  const l=el('div','list');
  runs.forEach(r=>l.append(recCard(`库 ${r.library_id}`,
   `${statusTag(r.status)}<span>发现 ${r.seen} · 新增 ${r.added} · 移除 ${r.removed} · 缺失 ${r.missing||0}</span><span>${fmtTime(r.started_at)}</span>${r.error?`<span>${esc(r.error)}</span>`:''}`)));
  card.append(l);body.append(card)}
}

