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
 let me;
 try{me=await api('/api/auth/me')}
 catch(e){if(e.status===401)return;
  const app=$('#app');app.innerHTML='';
  app.append(errorState(e.message,()=>location.reload()));return}
 currentMe=me;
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

/* ---------- audio (music / audiobooks) ---------- */
const PLAY_ICON='<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M8 5.5v13l11-6.5z"/></svg>';
async function fetchItemChildren(id){
 const out=[];
 for(let off=0;;off+=500){
  const pg=await api(`/api/media/items?parent_id=${id}&limit=500&offset=${off}&sort=episode`);
  out.push(...(pg.items||[]));
  const total=pg.total??out.length;
  if(!pg.items||pg.items.length<500||out.length>=total)break}
 return out}
/* Inline <audio controls> player: current title, prev/next,
   auto-advance within the parent queue, progress reporting. */
function audioPlayer(parent){
 let par=parent||{},queue=[],idx=-1,seekDone=false,ended=false,lastReport=0;
 const card=el('div','card audio-player-card');card.hidden=true;
 card.innerHTML=`<div class="audio-now">
   <span class="audio-now-icon" aria-hidden="true">${audioIcon(par.type)}</span>
   <div class="audio-now-main"><div class="audio-now-title">未播放</div>
   <div class="audio-now-sub muted small"></div></div>
   <button type="button" class="media-ctl-btn" data-audio-prev>上一${audioUnit(par)}</button>
   <button type="button" class="media-ctl-btn" data-audio-next>下一${audioUnit(par)}</button></div>
  <audio class="audio-el" controls preload="metadata"></audio>`;
 const audio=card.querySelector('.audio-el');
 const titleEl=card.querySelector('.audio-now-title');
 const subEl=card.querySelector('.audio-now-sub');
 const prevBtn=card.querySelector('[data-audio-prev]');
 const nextBtn=card.querySelector('[data-audio-next]');
 const markRows=()=>{const cur=queue[idx];
  document.querySelectorAll('[data-audio-row]').forEach(r=>{
   const on=!!cur&&!card.hidden&&String(r.dataset.audioRow)===String(cur.id);
   r.classList.toggle('is-playing',on);
   if(on)r.setAttribute('aria-current','true');else r.removeAttribute('aria-current')})};
 const report=(event,keepalive)=>{const it=queue[idx];if(!it)return;
  const secs=Number.isFinite(audio.currentTime)?audio.currentTime:0;
  if(!seekDone&&secs<=0)return;
  if(event==='progress'&&secs<=0)return;
  it.position_ticks=Math.floor(secs*1e7);
  fetch(`/api/media/items/${it.id}/progress`,{method:'POST',keepalive:!!keepalive,
   headers:{'Content-Type':'application/json','X-Tesea-Request':'1'},
   body:JSON.stringify({position_ticks:Math.floor(secs*1e7),
    duration_ticks:Number.isFinite(audio.duration)?Math.floor(audio.duration*1e7):0,event})})
   .catch(()=>{})};
 function start(i){
  idx=i;const it=queue[idx];if(!it)return;
  seekDone=false;ended=false;lastReport=Date.now();
  card.hidden=false;
  titleEl.textContent=it.name||'';
  subEl.textContent=[par.name||'',it.episode_no?`第 ${it.episode_no} ${audioUnit(par)}`:'',
   `${idx+1} / ${queue.length}`].filter(Boolean).join(' · ');
  prevBtn.disabled=idx<=0;nextBtn.disabled=idx>=queue.length-1;
  audio.src=`/api/media/items/${it.id}/stream`;audio.load();
  const p=audio.play();if(p&&p.catch)p.catch(()=>{});
  markRows()}
 function playQueue(q,i){
  const it=q[i];if(!it)return;
  const cur=queue[idx];
  if(cur&&String(cur.id)===String(it.id)&&!card.hidden&&!ended){
   if(audio.paused){const p=audio.play();if(p&&p.catch)p.catch(()=>{})}
   else audio.pause();
   return}
  if(cur&&!ended)report('pause');
  queue=q;start(i)}
 const step=d=>{const n=idx+d;if(n<0||n>=queue.length)return;
  if(!ended)report('pause');start(n)};
 prevBtn.onclick=()=>step(-1);nextBtn.onclick=()=>step(1);
 audio.addEventListener('loadedmetadata',()=>{
  const it=queue[idx];if(seekDone||!it)return;seekDone=true;
  const pos=(it.position_ticks||0)/1e7;
  if(pos>10&&Number.isFinite(audio.duration)&&pos<audio.duration-30){
   try{audio.currentTime=pos;toast('已从上次位置继续播放')}catch(e){}}});
 audio.addEventListener('timeupdate',()=>{const now=Date.now();
  if(now-lastReport>10000){lastReport=now;report('progress')}});
 audio.addEventListener('pause',()=>{if(!ended)report('pause')});
 audio.addEventListener('ended',()=>{
  const it=queue[idx];if(!it||ended)return;ended=true;
  report('stopped',true);
  api(`/api/media/items/${it.id}/played`,{method:'POST',
   body:JSON.stringify({played:true})}).catch(()=>{});
  it.played=true;it.position_ticks=0;
  if(idx+1<queue.length)start(idx+1);
  else{toast('播放结束');markRows()}});
 audio.addEventListener('error',()=>{
  if(!card.hidden&&audio.src)toastError('播放失败：源不可达或浏览器不支持该编码')});
 return{card,playQueue,
  setParent(p){par=p||par;
   card.querySelector('.audio-now-icon').innerHTML=audioIcon(par.type);
   prevBtn.textContent='上一'+audioUnit(par);
   nextBtn.textContent='下一'+audioUnit(par)}}}
/* Track/chapter list + player for an album/audiobook parent
   (or a leaf's siblings). Rows sorted by episode_no. */
async function buildAudioSection(parent,leaf){
 let par=parent||{};
 let tracks;
 if(leaf&&par.id){
  const p=await api('/api/media/items/'+par.id).catch(()=>null);
  if(p&&isAudioParent(p))par=p;
  tracks=sortAudio(await fetchItemChildren(par.id));
  if(!tracks.some(t=>String(t.id)===String(leaf.id)))tracks=[leaf,...tracks];
 }else if(par.id){
  tracks=sortAudio(await fetchItemChildren(par.id));
 }else tracks=leaf?[leaf]:[];
 const player=audioPlayer(par);
 const wrap=el('div','audio-section');
 const card=el('div','card');
 card.innerHTML=`<h2>${audioListLabel(par)}（${tracks.length}）</h2>`;
 const list=el('ol','media-episodes audio-list');
 tracks.forEach((t,i)=>{
  const pct=t.runtime_ticks&&t.position_ticks?
   Math.min(100,Math.round(t.position_ticks/t.runtime_ticks*100)):0;
  const li=el('li','media-episode audio-row');
  li.dataset.audioRow=t.id;
  li.innerHTML=`<button type="button" class="media-episode-link audio-row-btn"
     aria-label="播放 ${esc(t.name)}">
    <span class="media-episode-no">${t.episode_no||i+1}</span>
    <span class="audio-row-icon" aria-hidden="true">${audioIcon(par.type)}</span>
    <span class="media-episode-title">${esc(t.name)}</span>
    <span class="media-episode-meta">${[clockText(t.runtime_ticks),
     t.played?'已听完':pct?'已听 '+pct+'%':''].filter(Boolean).join(' · ')}</span>
    <span class="audio-row-state" aria-hidden="true">${PLAY_ICON}</span></button>`;
  li.querySelector('button').onclick=()=>player.playQueue(tracks,i);
  list.append(li)});
 if(!tracks.length)list.innerHTML=emptyState('暂无'+audioListLabel(par),true);
 card.append(list);wrap.append(player.card,card);
 return{wrap,player,tracks,parent:par}}

/* ---------- manual scrape （手动刮削） ---------- */
/* Admin picks the TMDB entry by hand when auto-scrape keeps
   landing wrong. Search defaults to the path-parsed title
   (backend), type can switch movie/tv for inspection, but
   applying requires the type to match the item — the backend
   rejects a mismatch, the dialog disables 应用 up front.
   Episode/season picks apply to their series. */
/* Scrape diff preview (B3): read-only old→new table from
   POST scrape/preview; apply carries the expected token back
   so a row changed since preview refuses with 409. */
function renderScrapeDiff(box,d){
 const rows=(d.diff||[]).map(f=>
  '<div style="display:flex;gap:8px;padding:3px 0;border-bottom:1px solid var(--border,transparent)">'+
  '<span style="flex:0 0 84px" class="muted small">'+esc(f.label)+'</span>'+
  '<span style="flex:1;min-width:0;overflow-wrap:anywhere" class="small">'+
  esc(f.old||'（空）')+(f.changed?' → <strong>'+esc(f.new||'（空）')+'</strong>':'')+
  '</span></div>').join('');
 box.innerHTML='<div class="muted small">变更字段 '+(d.changed_fields||0)+' 个'+
  ((d.warnings||[]).length?' · '+esc(d.warnings.join('；')):'')+'</div>'+rows;
 box.hidden=false}
async function fetchScrapePreview(it,tmdbId,mediaType){
 return api(`/api/media/items/${it.id}/scrape/preview`,
  {method:'POST',timeout:120000,body:JSON.stringify(
   {tmdb_id:tmdbId||0,media_type:mediaType||''})})}
/* 重刮预览：先看当前身份的 TMDB 最新元数据 diff，确认后才
   自动重刮（带乐观锁 token，不锁定字段，与手动应用区分）。 */
function openRescrapePreview(it){
 const opener=document.activeElement;
 const overlay=el('div','modal-overlay');const card=el('div','modal-card');
 card.style.width='min(640px,100%)';
 card.setAttribute('role','dialog');card.setAttribute('aria-modal','true');
 card.setAttribute('aria-label','重刮预览');
 card.innerHTML=`<h2 class="modal-title">重刮预览</h2>
  <p class="modal-msg muted small">只读预览：确认前不会改动任何元数据。确认后按当前身份自动重刮（不锁定字段）。</p>
  <div data-rp-diff></div>
  <div class="btn-row modal-actions">
   <button type="button" class="btn btn-sm" data-rp-cancel>取消</button>
   <button type="button" class="btn btn-sm btn-primary" data-rp-apply disabled>确认重刮</button></div>`;
 overlay.append(card);document.body.append(overlay);
 document.body.classList.add('modal-open');
 const diffBox=card.querySelector('[data-rp-diff]');
 const applyBtn=card.querySelector('[data-rp-apply]');
 let expected=null,closed=false;
 const close=()=>{if(closed)return;closed=true;overlay.remove();
  document.body.classList.remove('modal-open');
  document.removeEventListener('keydown',onKey,true);
  if(opener&&opener.focus)opener.focus()};
 const onKey=e=>{if(e.key==='Escape'){e.preventDefault();close()}};
 document.addEventListener('keydown',onKey,true);
 overlay.addEventListener('click',e=>{if(e.target===overlay)close()});
 card.querySelector('[data-rp-cancel]').onclick=close;
 diffBox.innerHTML=loadingState('拉取 TMDB 详情并生成 diff…');
 fetchScrapePreview(it,0,'').then(d=>{
  if(closed)return;
  expected=d.expected;renderScrapeDiff(diffBox,d);applyBtn.disabled=false;
 }).catch(e=>{if(!closed){diffBox.innerHTML='';diffBox.append(errorState(e.message))}});
 applyBtn.onclick=async()=>{
  applyBtn.disabled=true;
  try{
   await api(`/api/media/items/${it.id}/scrape`,{method:'POST',timeout:120000,
    body:JSON.stringify({expected_tmdb_id:expected?expected.tmdb_id:0,
     expected_updated_at:expected?expected.updated_at:''})});
   toast('重刮完成');close();location.reload();
  }catch(e){toastError(e.message);applyBtn.disabled=false}};
}
function openManualScrape(it){
 const itemType=(it.type==='movie')?'movie':'tv';
 const opener=document.activeElement;
 const overlay=el('div','modal-overlay');
 const card=el('div','modal-card');
 card.style.width='min(640px,100%)';
 card.setAttribute('role','dialog');card.setAttribute('aria-modal','true');
 card.setAttribute('aria-label','手动刮削');
 const sub=(it.type==='episode'||it.type==='season')
  ?'所选条目将应用到所属剧集，覆盖现有刮削结果并锁定，自动刮削不再改动。'
  :'所选条目将覆盖现有刮削结果并锁定，自动刮削不再改动。';
 card.innerHTML=`<h2 class="modal-title">手动刮削</h2>
  <p class="modal-msg muted small">${esc(sub)}${it.tmdb_id?` 当前 TMDB ${it.tmdb_id}。`:''}</p>
  <div style="display:flex;gap:8px;flex-wrap:wrap;margin-bottom:10px">
   <input data-ms-q type="search" placeholder="关键词" aria-label="搜索关键词"
    style="flex:1 1 120px;min-width:0">
   <select data-ms-type aria-label="类型">
    <option value="movie">电影</option><option value="tv">电视剧</option></select>
   <button type="button" class="btn btn-primary" data-ms-search>搜索</button></div>
  <p class="small" data-ms-note hidden style="margin:0 0 10px"></p>
  <div data-ms-list style="display:flex;flex-direction:column;gap:8px"></div>
  <div data-ms-diff hidden style="margin-top:10px"></div>
  <div class="btn-row modal-actions">
   <button type="button" class="btn btn-sm" data-ms-cancel>取消</button>
   <button type="button" class="btn btn-sm" data-ms-preview disabled>预览变更</button>
   <button type="button" class="btn btn-sm btn-primary" data-ms-apply disabled>应用所选</button></div>`;
 overlay.append(card);document.body.append(overlay);
 document.body.classList.add('modal-open');
 const qInput=card.querySelector('[data-ms-q]');
 const typeSel=card.querySelector('[data-ms-type]');
 const searchBtn=card.querySelector('[data-ms-search]');
 const note=card.querySelector('[data-ms-note]');
 const list=card.querySelector('[data-ms-list]');
 const applyBtn=card.querySelector('[data-ms-apply]');
 const previewBtn=card.querySelector('[data-ms-preview]');
 const diffBox=card.querySelector('[data-ms-diff]');
 let previewExpected=null,previewFor=null;
 typeSel.value=itemType;
 let selected=null,seq=0,closed=false;
 const close=()=>{if(closed)return;closed=true;overlay.remove();
  document.body.classList.remove('modal-open');
  document.removeEventListener('keydown',onKey,true);
  if(opener&&opener.focus)opener.focus()};
 const onKey=e=>{if(e.key==='Escape'){e.preventDefault();close()}};
 document.addEventListener('keydown',onKey,true);
 overlay.addEventListener('click',e=>{if(e.target===overlay)close()});
 card.querySelector('[data-ms-cancel]').onclick=close;
 const syncApply=()=>{
  const mismatch=selected&&selected.media_type!==itemType;
  previewBtn.disabled=!selected||!!mismatch;
  const previewed=selected&&previewFor===selected.tmdb_id+'/'+selected.media_type;
  applyBtn.disabled=!previewed||!!mismatch;
  applyBtn.textContent=previewed?'应用所选':'先预览变更';
  note.hidden=!mismatch;
  if(mismatch)note.textContent='所选是'+(selected.media_type==='tv'?'电视剧':'电影')
   +'，与条目类型不一致，不能应用；请切换到'
   +(itemType==='tv'?'电视剧':'电影')+'后重新选择。'};
 const render=cands=>{
  selected=null;syncApply();list.innerHTML='';
  if(!cands.length){list.innerHTML=emptyState('没有找到候选，换个关键词试试',true);return}
  for(const c of cands){
   const row=el('button','btn');
   row.type='button';row.setAttribute('aria-pressed','false');
   row.style.cssText='display:flex;gap:10px;align-items:flex-start;width:100%;'
    +'text-align:left;padding:8px;white-space:normal';
   const meta=[c.year||'',c.rating?'★ '+Number(c.rating).toFixed(1):'',
    'TMDB '+c.tmdb_id].filter(Boolean).join(' · ');
   row.innerHTML=`
    ${c.poster_url?`<img src="${esc(c.poster_url)}" alt="" loading="lazy"
      style="width:46px;height:69px;object-fit:cover;border-radius:6px;flex:none"
      onerror="this.remove()">`
     :`<span aria-hidden="true" style="width:46px;height:69px;border-radius:6px;flex:none;
      display:flex;align-items:center;justify-content:center;background:var(--tile-bg,var(--muted-bg))">无海报</span>`}
    <span style="flex:1;min-width:0">
     <span style="display:flex;gap:6px;align-items:baseline;flex-wrap:wrap">
      <strong style="overflow-wrap:anywhere">${esc(c.title||'（无标题）')}</strong>
      ${c.current?'<span class="badge badge-ok">当前</span>':''}
      <span class="muted small">${esc(meta)}</span></span>
     ${c.original_title&&c.original_title!==c.title
      ?`<span class="muted small" style="display:block;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">${esc(c.original_title)}</span>`:''}
     ${c.overview?`<span class="muted small" style="display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden">${esc(c.overview)}</span>`:''}
    </span>`;
   row.onclick=()=>{
    selected=c;previewExpected=null;previewFor=null;diffBox.hidden=true;
    list.querySelectorAll('button').forEach(b=>{
     b.setAttribute('aria-pressed',String(b===row));
     b.style.outline=b===row?'2px solid var(--accent)':''});
    syncApply()};
   list.append(row)}};
 const search=async(initial)=>{
  const my=++seq;
  searchBtn.disabled=true;list.innerHTML=loadingState('搜索 TMDB…');
  try{
   const path=initial
    ?`/api/media/items/${it.id}/scrape/candidates`
    :`/api/media/items/${it.id}/scrape/candidates?q=${encodeURIComponent(qInput.value.trim())}&type=${typeSel.value}`;
   const out=await api(path);
   if(closed||my!==seq)return;
   if(initial){qInput.value=out.query||'';typeSel.value=out.media_type||itemType}
   render(out.candidates||[]);
  }catch(e){
   if(closed||my!==seq)return;
   list.innerHTML='';list.append(errorState(e.message,()=>search(initial)));
  }finally{if(!closed&&my===seq)searchBtn.disabled=false}};
 searchBtn.onclick=()=>search(false);
 typeSel.onchange=()=>search(false);
 qInput.addEventListener('keydown',e=>{
  if(e.key==='Enter'){e.preventDefault();search(false)}});
 previewBtn.onclick=async()=>{
  if(!selected)return;
  previewBtn.disabled=true;diffBox.hidden=false;
  diffBox.innerHTML=loadingState('生成变更预览…');
  try{
   const d=await fetchScrapePreview(it,selected.tmdb_id,selected.media_type);
   previewExpected=d.expected;
   previewFor=selected.tmdb_id+'/'+selected.media_type;
   renderScrapeDiff(diffBox,d);
  }catch(e){diffBox.innerHTML='';diffBox.append(errorState(e.message))}
  finally{syncApply()}};
 applyBtn.onclick=async()=>{
  if(!selected||!previewExpected)return;
  applyBtn.disabled=true;searchBtn.disabled=true;
  try{
   const out=await api(`/api/media/items/${it.id}/scrape/manual`,
    {method:'POST',body:JSON.stringify(
     {tmdb_id:selected.tmdb_id,media_type:selected.media_type,
      expected_tmdb_id:previewExpected.tmdb_id,
      expected_updated_at:previewExpected.updated_at})});
   toast('已应用：'+((out&&out.name)||selected.title||''));
   close();location.reload();
  }catch(e){toastError(e.message);searchBtn.disabled=false;syncApply()}};
 qInput.focus();
 search(true);
}

/* ---------- item detail ---------- */
async function itemPage(){
 const id=qs.get('id');const body=await shell('详情',{head:false});if(!body)return;
 let it;try{it=await api('/api/media/items/'+id)}
 catch(e){body.innerHTML='';body.append(errorState(e.message,()=>location.reload()));return}
 const wrap=el('div','media-detail');
 const rating=it.community_rating?
  `<span class="media-rating">★ ${Number(it.community_rating).toFixed(1)}</span>`:'';
 wrap.innerHTML=`
  <div class="media-backdrop">${it.poster_url?`<img src="${esc(it.poster_url)}" alt="" onerror="this.remove()">`:''}</div>
  <div class="card media-detail-card"><div class="media-detail-head">
   <span class="media-detail-poster-wrap${it.poster_url?' is-loading':''}">
    <span class="media-poster-fallback${isAudioType(it.type)?' media-poster-fallback-audio':''}" aria-hidden="true">${posterFallback(it)}</span>
    ${it.poster_url?`<img class="media-detail-poster" src="${esc(it.poster_url)}" alt="${esc(it.name||'')} 海报" onload="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-loaded')" onerror="this.parentElement.classList.remove('is-loading');this.parentElement.classList.add('is-error');this.classList.add('is-broken')">`:''}
    ${((it.type==='series'||it.type==='season')&&(it.episode_count||it.child_count))?`<span class="media-count-badge" title="已入库 ${it.episode_count||it.child_count} 集">${it.episode_count||it.child_count}集</span>`:''}
    ${(isAudioParent(it)&&it.child_count)?`<span class="media-count-badge" title="已入库 ${it.child_count} ${audioUnit(it)}">${it.child_count}${audioUnit(it)}</span>`:''}
   </span>
   <div class="media-detail-main">
    <h1 class="page-title media-detail-title">${esc(it.name)}</h1>
    <p class="media-detail-meta">${[it.year,rating,
      isAudioType(it.type)?esc(itemTypeLabel(it.type)):'',
      isAudioParent(it)&&it.child_count?it.child_count+' '+audioUnit(it):'',
      isAudioLeaf(it)?clockText(it.runtime_ticks):'',
      it.file_size?fmtSize(it.file_size):''].filter(Boolean).join('<span aria-hidden="true">·</span>')}</p>
    ${(it.genres||[]).length?`<div class="media-genres">${it.genres.map(g=>`<span class="badge badge-muted">${esc(g)}</span>`).join('')}</div>`:''}
    ${it.overview?`<p class="media-overview">${esc(it.overview)}</p>`:''}
    <div class="btn-row" id="ops"></div>
   </div>
  </div></div>`;
 body.append(wrap);
 const ops=wrap.querySelector('#ops');
 let audioCtl=null;
 if(['movie','episode','video'].includes(it.type)){
  const play=el('button','btn btn-primary',it.position_ticks?'继续播放':'播放');
  play.onclick=()=>location.href='/play?id='+it.id;ops.append(play)}
 if(isAudioParent(it)||isAudioLeaf(it)){
  const play=el('button','btn btn-primary',
   isAudioParent(it)?(it.child_count?'播放全部':'待入库')
    :(it.position_ticks?'继续播放':'播放'));
  play.disabled=isAudioParent(it)&&!it.child_count;
  play.onclick=()=>{
   if(!audioCtl){toast('正在加载…');return}
   const tracks=audioCtl.tracks;
   if(!tracks.length){toast('没有可播放的'+audioListLabel(it));return}
   const pick=isAudioLeaf(it)
    ?Math.max(0,tracks.findIndex(t=>String(t.id)===String(it.id)))
    :Math.max(0,tracks.indexOf(
      tracks.find(t=>t.position_ticks>0)||tracks.find(t=>!t.played)||tracks[0]));
   audioCtl.player.playQueue(tracks,pick);
   audioCtl.player.card.scrollIntoView({behavior:'smooth',block:'nearest'})};
  ops.append(play)}
 const playedBtn=el('button','btn',
  isAudioType(it.type)?(it.played?'标为未听':'标为已听')
   :(it.played?'标为未看':'标为已看'));
 onBusy(playedBtn,async()=>{await api(`/api/media/items/${it.id}/played`,
  {method:'POST',body:JSON.stringify({played:!it.played})});location.reload()});
 ops.append(playedBtn);
 /* Scrape is admin-only; non-admins used to see the button
    and only learn from the 403. Point them at the media UI. */
 if(currentMe&&currentMe.is_admin){
  const scrape=el('button','btn','重刮预览');
  scrape.onclick=()=>openRescrapePreview(it);
  ops.append(scrape);
  /* Playback acceptance (C2): resolve + ≤1KB Range probe,
     no play record, signed URL never shown. */
  if(['movie','episode','video','audio'].includes(it.type)){
   const accept=el('button','btn','播放验收');
   accept.onclick=async()=>{accept.disabled=true;
    try{const a=await api('/api/playback/acceptance',{method:'POST',timeout:120000,
      body:JSON.stringify({item_id:it.id})});
     toast(({alive:'验收通过',dead:'判定死链',unknown:'未能确认'}[a.state]||a.state)+
      '：'+(a.message||'')+(a.bytes_read?'（读 '+a.bytes_read+'B'+
      (a.range_supported?'，支持 Range':'')+'）':''),
      a.state==='alive'?'':'error')}
    catch(e){toastError(e.message)}
    finally{accept.disabled=false}};
   ops.append(accept)}
  /* Manual pick for the repeatedly-mis-scraped titles;
     only movie/series (episode/season → series) scrape. */
  if(['movie','series','season','episode'].includes(it.type)){
   const manual=el('button','btn','手动刮削');
   manual.onclick=()=>openManualScrape(it);
   ops.append(manual)}}
 /* 收藏/演职员在 8320 详情页：同页深链到对应条目，不只首页。 */
 const go8320=el('button','btn','在媒体库打开（收藏/演员表）');
 go8320.onclick=()=>gotoMediaItem(it.id);ops.append(go8320);
 if(it.type==='series'||it.type==='season'){
  let kids={items:[],total:0};
  try{kids.items=await fetchItemChildren(it.id);kids.total=kids.items.length}
  catch(e){body.append(errorState(e.message,()=>location.reload()));return}
  const card=el('div','card');
  card.innerHTML=`<h2>${it.type==='series'?'季集':'集'}（${kids.total??kids.items.length}）</h2>`;
  const list=el('ol','media-episodes');
  /* Season 0 （特别篇） sorts after the real seasons. */
  kids.items.sort((a,b)=>{
   const sa=a.type==='season'?(a.season_no||0):null;
   const sb=b.type==='season'?(b.season_no||0):null;
   if(sa===null||sb===null)return 0;
   return (sa===0)-(sb===0)||sa-sb});
  for(const k of kids.items){
   const li=el('li','media-episode');
   const no=k.type==='episode'?`E${k.episode_no}`:(k.season_no?'S'+k.season_no:'特别篇');
   const label=k.type==='episode'&&k.season_no?`S${String(k.season_no).padStart(2,'0')}E${String(k.episode_no).padStart(2,'0')}`:no;
   li.innerHTML=`<a class="media-episode-link" href="${k.type==='episode'?'/play?id=':'/item?id='}${k.id}">
     <span class="media-episode-no">${label}</span>
     <span class="media-episode-title">${esc(k.name)}</span></a>
    <span class="media-episode-meta">${k.episode_count?k.episode_count+' 集 · ':''}${fmtTime(k.added_at)}${k.played?' · 已看':''}</span>
    ${k.type==='episode'?`<a class="media-episode-meta" href="/item?id=${k.id}">详情</a>`:''}`;
   list.append(li)}
  if(!kids.items.length)list.innerHTML=emptyState('暂无内容',true,'内容入库后会出现在这里。');
  card.append(list);body.append(card)}
 else if(isAudioParent(it)||isAudioLeaf(it)){
  try{
   audioCtl=await buildAudioSection(
    isAudioParent(it)?it:{id:it.parent_id||null,name:it.series_name||''},
    isAudioLeaf(it)?it:null);
   body.append(audioCtl.wrap)}
  catch(e){body.append(errorState(e.message,()=>location.reload()))}}
}

/* ---------- player ---------- */
async function playPage(){
 const id=qs.get('id');
 const back=el('a','btn btn-sm','返回详情');back.href='/item?id='+id;
 const body=await shell('播放',{headAction:back});if(!body)return;
 let it;try{it=await api('/api/media/items/'+id)}
 catch(e){body.innerHTML='';body.append(errorState(e.message,()=>location.reload()));return}
 document.querySelector('.page-title').textContent=
  (it.series_name?it.series_name+' · ':'')+it.name;
 document.querySelector('.page-title').classList.add('media-play-title');
 if(isAudioParent(it)||isAudioLeaf(it)){
  /* Audio never goes through the <video> player. */
  let section;
  try{section=await buildAudioSection(
   isAudioParent(it)?it:{id:it.parent_id||null,name:it.series_name||''},
   isAudioLeaf(it)?it:null)}
  catch(e){body.append(errorState(e.message,()=>location.reload()));return}
  const actions=el('div','btn-row');
  actions.innerHTML=`<a class="btn" href="/item?id=${isAudioLeaf(it)&&it.parent_id?it.parent_id:it.id}">${isAudioLeaf(it)&&it.parent_id?'返回专辑/有声书':'条目详情'}</a><a class="btn" href="/media">媒体库首页</a>`;
  body.append(section.wrap,actions);
  const tracks=section.tracks;
  if(tracks.length){
   const pick=isAudioLeaf(it)
    ?Math.max(0,tracks.findIndex(t=>String(t.id)===String(it.id)))
    :Math.max(0,tracks.indexOf(
     tracks.find(t=>t.position_ticks>0)||tracks.find(t=>!t.played)||tracks[0]));
   section.player.playQueue(tracks,pick)}
  return}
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
  body:JSON.stringify({position_ticks:Math.floor(video.currentTime*1e7),duration_ticks:Number.isFinite(video.duration)?Math.floor(video.duration*1e7):0,event})}).catch(()=>{});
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
 /* 链接同步/添加同步两入口（扫描动作在链接同步页内）。 */
 const mode=qs.get('mode')==='add'?'add':'sync';
 const body=await shell(mode==='add'?'添加同步':'链接同步');if(!body)return;
 const status=await loadStatus().catch(()=>({}))||{};
 const svc=sectionCard('服务状态');
 svc.append(recCard('媒体服务端',`<span>条目 ${Object.values(status.items||{}).reduce((a,n)=>a+n,0)} · 今日播放 ${status.today_play??0}</span>`,
  [opBtn('打开海报墙',()=>location.href='/media'),opBtn('服务端设置',()=>location.href='/settings')]));
 if(mode!=='add')body.append(svc);
 const form=el('div','card');
 form.innerHTML=`<h2>添加媒体库</h2><div class="toolbar" style="margin:0">
  <input id="name" placeholder="名称">
  <select id="type"><option value="movies">电影</option><option value="tvshows">剧集</option>
  <option value="music">音乐</option><option value="audiobooks">有声书</option>
  <option value="homevideos">家庭视频</option><option value="mixed">混合</option></select>
  <input id="root" placeholder="根路径" style="flex:1;min-width:160px">
  <button class="btn btn-primary" id="create">创建</button></div>`;
 if(mode==='add')body.append(form);
 onBusy(form.querySelector('#create'),async()=>{
  await api('/api/libraries',{method:'POST',body:JSON.stringify({
   name:form.querySelector('#name').value.trim(),type:form.querySelector('#type').value,
   root:form.querySelector('#root').value.trim()})});location.href='/libraries?mode=sync'});
 const bar=el('div','btn-row');
 const scanAllBtn=el('button','btn btn-primary','全部手动扫描');
 const addBtn=el('button','btn','添加同步');
 addBtn.onclick=()=>location.href='/libraries?mode=add';
 bar.append(scanAllBtn,addBtn);if(mode!=='add')body.append(bar);
 const list=el('div','list');list.innerHTML=loadingState();if(mode!=='add')body.append(list);
 let libs=[];try{libs=await api('/api/libraries');list.innerHTML=''}
 catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()))}
 onBusy(scanAllBtn,async()=>{
  if(!libs.length){toast('暂无媒体库');return}
  let ok=0;const errs=[];
  for(const lib of libs){
   try{await api(`/api/libraries/${lib.id}/scan`,
     {method:'POST',body:JSON.stringify({async:true})});ok++}
   catch(e){errs.push(`${lib.name}：${e.message}`)}}
  if(ok)toast(`已启动 ${ok} 个库的手动扫描`);
  if(errs.length)toastError(errs.join('；'))});
 for(const lib of libs){
  const roots=(lib.roots||[]).map(r=>r.path);
  const c=recCard(`${lib.name}（${lib.item_count||0}）`,
   `<span class="badge badge-muted">${esc(libTypeLabel(lib.type))}</span>`,[
   opBtn('改名',async()=>{const name=(await promptModal('媒体库名称',lib.name)||'').trim();
     if(!name||name===lib.name)return;
     try{await api('/api/libraries/'+lib.id,{method:'PUT',
       body:JSON.stringify({name})});toast('已改名');location.reload()}
     catch(e){toastError(e.message)}}),
   opBtn('删根',async()=>{
     const rs=lib.roots||[];
     if(!rs.length){toast('该库暂无根目录');return}
     const pick=rs.length===1?rs[0].path
      :await promptModal('输入要删除的根路径（'+rs.map(r=>r.path).join(' / ')+'）',rs[0].path);
     const root=rs.find(r=>r.path===(pick||'').trim());
     if(!root){if(pick)toastError('未找到该根路径');return}
     if(!await confirmModal('删除根「'+root.path+'」？该根下条目将在下次扫描时清理。'))return;
     try{await api(`/api/libraries/${lib.id}/roots/${root.id}`,{method:'DELETE'});
      toast('根已删除');location.reload()}catch(e){toastError(e.message)}},'btn-danger'),
   opBtn('手动扫描',async()=>{try{await api(`/api/libraries/${lib.id}/scan`,
     {method:'POST',body:JSON.stringify({async:true})});toast('扫描已启动')}catch(e){toastError(e.message)}}),
   opBtn('试扫',async()=>{try{const r=await api(`/api/libraries/${lib.id}/scan/dry-run`,
     {method:'POST',body:JSON.stringify({}),timeout:120000});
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
 if(!libs.length&&!list.querySelector('.empty-state'))list.innerHTML=emptyState('暂无媒体库',false,'在媒体库管理新建媒体库，内容会出现在这里。');
 if(mode==='add')return;
 /* 规则分库编辑器已迁 8320（FBZ A+B核心）：此处只留入口，
    同页直跳，深链走 query ?route=/rules（B1 禁跨端口 hash）。 */
 const ruleCard=sectionCard('规则分库');
 const ruleNote=el('p','muted','规则库（华语精选 / 4K HDR / 豆瓣Top250 等智能分库）在媒体库端编辑：新建、模板一键建、个人库与首页货架都在那边。');
 const ruleBtn=el('button','btn','打开规则库编辑');
 ruleBtn.onclick=()=>gotoMediaRoute('/rules');
 ruleCard.append(ruleNote,ruleBtn);body.append(ruleCard);
 /* 系列合集：按 TMDB 合集信息自动生成（原 8320 设置页入口，
    B组纯观看端后迁管理端）。同步跑，200 部约 1 分钟。 */
 const colCard=sectionCard('系列合集');
 const colBtn=el('button','btn','自动生成合集');
 colBtn.onclick=async()=>{colBtn.disabled=true;colBtn.textContent='生成中…';
  try{const d=await api('/api/collections/auto-generate',
    {method:'POST',body:JSON.stringify({limit:200}),timeout:180000})||{};
   toast(`合集生成完成：检查 ${d.checked||0} · 新建 ${d.created||0} · 更新 ${d.updated||0} · 合集共 ${d.collections||0} 个`)}
  catch(e){toastError(e.message)}
  colBtn.disabled=false;colBtn.textContent='自动生成合集'};
 colCard.append(colBtn);body.append(colCard);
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

