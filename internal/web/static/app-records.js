'use strict';
/* Tesea Web UI — qB归档记录/记录/全局日志页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- downloads / records / logs ---------- */
async function downloadsPage(){
 const body=await shell('qB归档记录');if(!body)return;
 const add=sectionCard('添加下载');
 add.innerHTML+='<div class="toolbar" style="margin:0"><input id="magnet" placeholder="磁力 / 种子链接" style="flex:1;min-width:180px"><button class="btn btn-primary" id="add">添加下载</button></div>';
 body.append(add);
 onBusy(add.querySelector('#add'),async()=>{const url=add.querySelector('#magnet').value.trim();if(!url)return;
  const r=await api('/api/downloads/add',{method:'POST',body:JSON.stringify({url})});
  toast(r.message||'已添加');setTimeout(()=>location.reload(),600)});
 const listCard=sectionCard('任务列表');
 const list=el('div','list');list.innerHTML=loadingState();listCard.append(list);
 const filterEmpty=el('div');filterEmpty.hidden=true;listCard.append(filterEmpty);
 let curFilter='';
 const applyFilter=()=>{let shown=0;
  [...list.children].forEach(c=>{const hit=!curFilter||c.dataset.statusGroup===curFilter;
   c.style.display=hit?'':'none';if(hit)shown++});
  filterEmpty.hidden=shown>0||!list.querySelector('.rec');
  if(!filterEmpty.hidden)filterEmpty.innerHTML=emptyState('该状态下暂无任务',true)};
 const statusTabs=el('div','btn-row subnav');
 /* Filter by dataset, not textContent (2026-12-15 A组): a
    title containing 失败/已完成 used to match the wrong tab. */
 [['','全部'],['active','下载中'],['done','已完成'],['failed','失败']].forEach(([v,label],i)=>{
  const b=el('button','btn btn-sm'+(i===0?' btn-primary':''),label);
  b.onclick=()=>{curFilter=v;
   [...statusTabs.children].forEach(x=>x.classList.toggle('btn-primary',x===b));
   applyFilter()};
  statusTabs.append(b)});
 body.append(statusTabs);body.append(listCard);
 let rows=[];try{rows=await api('/api/downloads');list.innerHTML=''}
 catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()))}
 rows.forEach(r=>{const ops=r.status==='failed'?[opBtn('关闭',async()=>{
   if(!await confirmModal('关闭这个失败任务？内容已在库或不需要归档时用，关闭后不再重试、不再计入待处理。'))return;
   await api(`/api/downloads/${encodeURIComponent(r.hash)}/dismiss`,{method:'POST',body:'{}'});
   toast('已关闭');setTimeout(()=>location.reload(),600)})]:[];
  const c=recCard(r.name||r.hash,
  `${statusTag(r.status)}<span>尝试 ${r.attempts}</span><span>${fmtTime(r.updated_at)}</span>`,ops);
  c.dataset.statusGroup=['failed','error'].includes(r.status)?'failed':
   ['done','success','completed','archived','dismissed'].includes(r.status)?'done':'active';
  list.append(c)});
 if(!rows.length&&!list.querySelector('.empty-state'))list.innerHTML=emptyState('暂无下载归档记录');
 applyFilter();
}
async function recordsPage(){
 /* Illegal kind falls back to the default instead of
    silently rendering a mismatched page. */
 const kind=['transfer','unlock','archive','play'].includes(qs.get('kind'))
  ?qs.get('kind'):'transfer';
 const title=kind==='archive'?'历史记录':kind==='play'?'播放记录':kind==='unlock'?'解锁记录':'转存记录';
 const body=await shell(title);if(!body)return;
 if(kind==='transfer'||kind==='unlock')subnav(body,RECORDS_TABS,kind);
 if(kind==='transfer'){const c=sectionCard('手动转存');
  c.innerHTML+='<div class="toolbar" style="margin:0"><input id="link" placeholder="分享链接" style="flex:1;min-width:180px"><button class="btn btn-primary" id="go">转存</button></div>';
  body.append(c);onBusy(c.querySelector('#go'),async()=>{const link=c.querySelector('#link').value.trim();if(!link)return;
   const send=confirmFlag=>api('/api/cloud/transfer',{method:'POST',body:JSON.stringify({link,confirm:confirmFlag})});
   try{let r=await send(false);
    if(r.status==='needs_confirm'){if(!await confirmModal(r.message))return;r=await send(true)}
    toast(r.message||'转存完成');setTimeout(()=>location.reload(),800)}catch(e){toastError(e.message)}})}
 if(kind==='unlock'){const c=sectionCard('待回收解锁');body.append(c);
  c.append(el('div','',loadingState()));
  let pend=[];try{pend=await api('/api/unlock/pending');c.lastChild.remove()}
  catch(e){c.lastChild.remove();c.append(errorState(e.message,()=>location.reload()))}
  if(!pend.length&&!c.querySelector('.empty-state'))c.append(el('div','',emptyState('暂无待回收解锁',true)));
  pend.forEach(r=>{const ops=[
   opBtn('已扣·补链接完成',async()=>{const link=await promptModal('粘贴从站点历史找回的分享链接（留空=已扣但无链接，继续拦截重扣）','');if(link===null)return;
    try{const x=await api(`/api/unlock/pending/${r.id}/resolve`,{method:'POST',body:JSON.stringify({action:'charged',link})});
     toast(x.status==='unlocked'?'已完成，链接已入台账':'已标记已扣无链接');setTimeout(()=>location.reload(),600)}catch(e){toastError(e.message)}}),
   opBtn('确认未扣·释放',async()=>{if(!await confirmModal('确认已在站点核查未扣积分？释放后可重新解锁。'))return;
    try{await api(`/api/unlock/pending/${r.id}/resolve`,{method:'POST',body:JSON.stringify({action:'not_charged'})});
     toast('已释放');setTimeout(()=>location.reload(),600)}catch(e){toastError(e.message)}},'btn-danger')];
   c.append(recCard(r.title||r.resource_key,
    `${statusTag(r.status)}<span>${esc(sourceLabel(r.source))} ${r.points}分</span><span>${fmtTime(r.updated_at)}</span>`,ops,r.resource_key))})}
 if(kind==='archive'){const c=sectionCard('归档孤儿对账');body.append(c);
  c.append(el('div','',loadingState()));
  let orphans=[];try{orphans=await api('/api/archive/orphans');c.lastChild.remove()}
  catch(e){c.lastChild.remove();c.append(errorState(e.message,()=>location.reload()))}
  if(!orphans.length&&!c.querySelector('.empty-state'))c.append(el('div','',emptyState('暂无归档孤儿',true)));
  const act=(r,a,label,confirmText)=>opBtn(label,async()=>{if(confirmText&&!await confirmModal(confirmText))return;
   try{const x=await api(`/api/archive/orphans/${r.id}/${a}`,{method:'POST',body:'{}'});
    toast(x.message||'完成');setTimeout(()=>location.reload(),600)}catch(e){toastError(e.message)}});
  orphans.forEach(r=>c.append(recCard(r.target_path||r.source_path,
   `${statusTag(r.status)}<span>${esc(kindLabel(r.kind))}</span><span>${esc(sourceLabel(r.drive))}</span><span>${fmtTime(r.updated_at)}</span>`,
   [act(r,'repair','修复'),act(r,'cleanup','清理','清理只删本地 STRM/副本，云端文件不删。确认？'),act(r,'dismiss','关闭')],
   r.source_path+(r.detail?' · '+r.detail:''))))}
 if(kind==='archive'||kind==='play'){const bar=el('div','btn-row subnav');
  bar.append(opBtn('一键清空',async()=>{
   try{const pre=await api(`/api/records/clear?kind=${kind}&dry_run=1`,{method:'POST'});
    if(!pre.count){toast('暂无记录');return}
    if(!await confirmModal(`确定清空全部 ${pre.count} 条${title}吗？`+
     (kind==='play'?'只删记录，不影响播放进度。':'记录将隐藏，归档台账保留。')))return;
    const r=await api(`/api/records/clear?kind=${kind}`,{method:'POST'});
    toast(`已清空 ${r.cleared} 条`);load(kind);
   }catch(e){toastError(e.message)}},'btn-danger'));body.append(bar)}
 const list=el('div','list');
 const filterEmpty=el('div');filterEmpty.hidden=true;
 let curStatus='';
 const applyPlayFilter=()=>{let shown=0;
  [...list.children].forEach(c=>{const hit=!curStatus||c.dataset.status===curStatus;
   c.style.display=hit?'':'none';if(hit)shown++});
  filterEmpty.hidden=shown>0||!list.querySelector('.rec');
  if(!filterEmpty.hidden)filterEmpty.innerHTML=emptyState('该状态下暂无播放记录',true)};
 const recSeq=makeSeq();
 const load=async k=>{const my=recSeq.next();list.innerHTML=loadingState();
  let rows;try{rows=await api('/api/records'+(k?'?kind='+k:''))}
  catch(e){if(recSeq.current(my)){list.innerHTML='';list.append(errorState(e.message,()=>load(k)))}return}
  if(!recSeq.current(my))return;
  list.innerHTML='';
  rows.forEach(r=>{const c=recCard(r.title||'—',
   `<span>${esc(kindLabel(r.kind))}</span>${statusTag(r.status)}<span>${fmtTime(r.created_at)}</span>`,
   null,r.detail||'');
   c.dataset.kind=r.kind||'';c.dataset.status=r.status||'';list.append(c)});
  if(!rows.length)list.innerHTML=emptyState('暂无记录',true);
  applyPlayFilter()};
 if(kind==='play'){const bar=el('div','btn-row subnav');
  [['','全部'],['start','开始'],['progress','播放中'],['pause','暂停'],['stop','停止'],['stopped','已停止']]
  .forEach(([v,label],i)=>{const b=el('button','btn btn-sm'+(i===0?' btn-primary':''),label);
   b.onclick=()=>{curStatus=v;
    [...bar.children].forEach(x=>x.classList.toggle('btn-primary',x===b));
    applyPlayFilter()};
   bar.append(b)});body.append(bar)}
 body.append(list);body.append(filterEmpty);load(kind);
}
const JOB_LABEL={'subs-run':'订阅检查','radar':'雷达','subs-brief':'订阅简报',
 'pt-subs':'PT 订阅','checkin':'签到','checkin-retry':'签到重试','pt-checkin':'PT 签到',
 'media-scan':'媒体扫描','housekeeping':'每日清理','archive-poll':'归档轮询',
 'qb-archive':'qB 归档','gap-totals-refresh':'缺集统计','recycle-clean':'清空回收站'};
/* 日志页按 Symedia 实时日志排版（2026-12-18 用户「日志也一样」）：
   一张卡，标题「实时日志」+ 日志类型下拉，级别筛选
   ALL/INFO/DEBUG/ERROR/WARNING，清空日志 / 查看全部，
   下面是级别+时间+内容的日志流（最新在上，定时刷新）。
   类型映射 Tesea 真实来源：全局/订阅/归档/同步/签到/异常；
   清空只清当前类型（今日签到记录保留保幂等，旧签到一并清）；
   全局默认只显签到失败，查看全部含例行与签到成功。 */
const LOG_TYPES=[['global','全局日志'],['subs','订阅日志'],['archive','归档日志'],
 ['sync','同步日志'],['checkin','签到日志'],['error','异常日志']];
const LOG_LEVELS=['ALL','INFO','DEBUG','ERROR','WARNING'];
const logLevelOfStatus=s=>['failed','error','timeout'].includes(s)?'ERROR'
 :s==='partial'?'WARNING'
 :s==='skipped'?'DEBUG':'INFO';
const PENDING_LABEL={login_expired:'登录过期',login_manual:'安全验证',
 cooldown:'风控冷却',recycle_failed:'回收站',checkin_failed:'签到失败',
 archive_failed:'归档失败',archive_orphan:'归档孤儿',archive_stuck:'归档卡住',
 qb_failed:'qB归档失败',transfer_pending:'待转存',unlock_pending:'待解锁'};
/* 待处理统一入口（顶栏徽标直达）：登录过期/风控冷却/回收站/
   签到失败/归档失败卡住/待转存/待解锁集中一处，每条直达处理
   页，不再靠黄点和日志猜。数据来自 /api/pending，口径与顶栏
   pending_total 一致。 */
async function pendingCard(body){
 const card=sectionCard('待处理');
 const list=el('div','list');list.innerHTML=loadingState();card.append(list);
 body.append(card);
 let data;try{data=await api('/api/pending');list.innerHTML=''}
 catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()));return}
 const items=data.items||[];
 if(!items.length){list.innerHTML=emptyState('暂无待处理',false,'登录过期、风控冷却、失败与待解锁会汇总到这里。');return}
 items.forEach(it=>{
  const go=el('a','btn btn-sm btn-primary','去处理');go.href=it.link||'/logs';
  list.append(recCard(it.title||'待处理',
   `<span class="tag warn">${esc(PENDING_LABEL[it.type]||'待处理')}</span>`+
   (it.at?`<span>${fmtTime(it.at)}</span>`:''),
   [go],it.detail||''))});
 if((data.total||0)>items.length){
  const more=el('p','muted small',
   `共 ${data.total} 条，上表每类最多显示 50 条，其余到对应处理页查看`);
  card.append(more)}
}
async function logsPage(){
 const body=await shell('日志',{head:false});if(!body)return;
 const isPending=qs.get('view')==='pending';
 if(isPending)await pendingCard(body);
 let curType=isPending?'error':(localStorage.getItem('tesea_selected_logtype')||'global');
 if(!LOG_TYPES.some(([v])=>v===curType))curType='global';
 let curLevel='ALL',showAll=false;
 const card=el('div','card logs-card');
 const toolbar=el('div','logs-toolbar');
 const head=el('div','logs-toolbar__head');
 head.append(el('h1','logs-toolbar__title','实时日志'));
 const typeSelect=el('select','logs-type-select');
 typeSelect.setAttribute('aria-label','日志类型');
 LOG_TYPES.forEach(([v,label])=>{const o=el('option','',label);o.value=v;typeSelect.append(o)});
 typeSelect.value=curType;
 head.append(typeSelect);
 const controls=el('div','logs-toolbar__controls');
 const levelFilter=el('div','log-level-filter');
 levelFilter.setAttribute('role','group');levelFilter.setAttribute('aria-label','日志级别');
 const levelBtns=LOG_LEVELS.map(lv=>{
  const b=el('button','log-level-filter__btn'+(lv===curLevel?` log-level-filter__btn--active log-tone--${lv.toLowerCase()}`:''),lv);
  b.type='button';b.setAttribute('aria-pressed',String(lv===curLevel));
  b.onclick=()=>{curLevel=lv;
   levelBtns.forEach((x,i)=>{const on=LOG_LEVELS[i]===lv;
    x.className='log-level-filter__btn'+(on?` log-level-filter__btn--active log-tone--${lv.toLowerCase()}`:'');
    x.setAttribute('aria-pressed',String(on))});
   load()};
  levelFilter.append(b);return b});
 const actions=el('div','logs-toolbar__actions');
 const clearBtn=el('button','btn btn-danger','清空日志');clearBtn.type='button';
 const allBtn=el('button','btn btn-primary','查看全部');allBtn.type='button';
 actions.append(clearBtn,allBtn);
 controls.append(levelFilter,actions);
 toolbar.append(head,controls);
 const list=el('div','virtual-log-scroll');
 list.setAttribute('aria-label','日志列表');
 card.append(toolbar,list);body.append(card);
 const typeLabel=()=>LOG_TYPES.find(([v])=>v===curType)[1];
 onBusy(clearBtn,async()=>{
  const pre=await api(`/api/logs/clear?type=${curType}&dry_run=1`,{method:'POST'});
  if(!pre.total){toast('暂无可清理日志（今日签到记录保留）');return}
  if(!await confirmModal(`确认清空当前日志（${typeLabel()}，${pre.total} 条）吗？`+
   '今日签到与播放记录保留，运行中的任务不受影响。'))return;
  const r=await api(`/api/logs/clear?type=${curType}`,{method:'POST'});
  toast(`已清理 ${r.total||0} 条`);load()});
 allBtn.onclick=()=>{showAll=!showAll;
  allBtn.textContent=showAll?'收起例行':'查看全部';
  allBtn.classList.toggle('is-active',showAll);load()};
 typeSelect.onchange=()=>{curType=typeSelect.value;
  localStorage.setItem('tesea_selected_logtype',curType);
  /* Switching type with ERROR/WARNING filter kept silently
     showed 暂无日志； reset to ALL and say so. */
  if(curLevel!=='ALL'){curLevel='ALL';
   levelBtns.forEach((x,i)=>{const on=LOG_LEVELS[i]==='ALL';
    x.className='log-level-filter__btn'+(on?' log-level-filter__btn--active log-tone--all':'');
    x.setAttribute('aria-pressed',String(on))});
   toast('已重置级别筛选为 ALL')}
  load()};
 const copyLog=async text=>{
  try{await navigator.clipboard.writeText(text);toast('已复制诊断信息');return}catch(e){}
  const ta=document.createElement('textarea');ta.value=text;
  ta.setAttribute('readonly','true');ta.style.position='fixed';ta.style.opacity='0';
  document.body.append(ta);ta.select();
  let ok=false;try{ok=document.execCommand('copy')}catch(e){}
  ta.remove();ok?toast('已复制诊断信息'):toastError('复制失败，请手动选中复制')};
 const logSeq=makeSeq();
 const load=async(quiet)=>{
  const my=logSeq.next();
  const prevTop=list.scrollTop;
  const prevKey=list.querySelector('.log-stream-row')?.dataset.key;
  if(!quiet)list.innerHTML=loadingState();
  const q=new URLSearchParams({type:curType,level:curLevel,limit:'300'});
  if(showAll||curLevel!=='ALL')q.set('include_routine','1');
  let rows;
  try{rows=await api('/api/logs?'+q)}
  catch(e){if(logSeq.current(my)&&!quiet){list.innerHTML='';list.append(errorState(e.message,()=>load()))}return}
  if(!logSeq.current(my))return;
  list.innerHTML='';
  if(!rows.length){list.innerHTML=emptyState('暂无日志',false,'任务运行后，日志会出现在这里。');return}
  rows.forEach(r=>{
   const level=logLevelOfStatus(r.status);
   const title=r.kind==='job'?(JOB_LABEL[r.title]||'任务')
    :r.kind==='checkin'||r.kind==='pt-checkin'?(sourceLabel(r.title)||r.title||'签到')
    :r.kind==='scan'?`媒体扫描 ${r.title||''}`.trim():(r.title||'');
   const content=`【${title}】${STATUS_LABEL[r.status]||''}`+
    (r.detail?` - ${r.detail}`:'');
   const row=el('div','log-stream-row');
   row.dataset.key=`${r.kind}-${r.id}`;
   row.append(el('span',`log-stream-row__level log-tone--${level.toLowerCase()}`,level));
   row.append(el('span','log-stream-row__time',fmtTime(r.created_at)));
   const cell=el('div','log-stream-row__content');
   cell.append(el('span','log-human-text',esc(content)));
   if(level==='ERROR'||level==='WARNING'){
    const cp=el('button','log-copy-btn','⧉');cp.type='button';
    cp.title='复制报错与诊断信息';cp.setAttribute('aria-label','复制报错与诊断信息');
    cp.onclick=()=>copyLog(`[${typeLabel()}] 【${level}】${fmtTime(r.created_at)} - ${content}`);
    cell.append(cp)}
   row.append(cell);list.append(row)});
  /* 实时刷新时用户正往下翻看：保持原位置，不被新日志顶走 */
  if(quiet&&prevTop>40&&prevKey){
   const anchor=list.querySelector(`[data-key="${prevKey}"]`);
   if(anchor)list.scrollTop=prevTop+anchor.offsetTop;
   else list.scrollTop=prevTop}
 };
 await load();
 /* 实时日志：15 秒静默刷新，页面不可见时不刷 */
 const timer=setInterval(()=>{if(!document.body.contains(list)){clearInterval(timer);return}
  if(!document.hidden)load(true)},15000);
}
