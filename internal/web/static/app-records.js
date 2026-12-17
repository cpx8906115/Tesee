'use strict';
/* Tesea Web UI — 下载/记录/全局日志页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- downloads / records / logs ---------- */
async function downloadsPage(){
 const body=await shell('下载');if(!body)return;
 const add=sectionCard('添加下载');
 add.innerHTML+='<div class="toolbar" style="margin:0"><input id="magnet" placeholder="磁力 / 种子链接" style="flex:1;min-width:180px"><button class="btn btn-primary" id="add">添加下载</button></div>';
 body.append(add);
 onBusy(add.querySelector('#add'),async()=>{const url=add.querySelector('#magnet').value.trim();if(!url)return;
  const r=await api('/api/downloads/add',{method:'POST',body:JSON.stringify({url})});
  toast(r.message||'已添加');setTimeout(()=>location.reload(),600)});
 const listCard=sectionCard('任务列表');
 const list=el('div','list');list.innerHTML=loadingState();listCard.append(list);
 const statusTabs=el('div','btn-row subnav');
 /* Filter by dataset, not textContent (2026-12-15 A组): a
    title containing 失败/已完成 used to match the wrong tab. */
 [['','全部'],['active','下载中'],['done','已完成'],['failed','失败']].forEach(([v,label],i)=>{
  const b=el('button','btn btn-sm'+(i===0?' btn-primary':''),label);
  b.onclick=()=>{[...statusTabs.children].forEach(x=>x.classList.toggle('btn-primary',x===b));
   [...list.children].forEach(c=>{c.style.display=(!v||c.dataset.statusGroup===v)?'':'none'})};
  statusTabs.append(b)});
 body.append(statusTabs);body.append(listCard);
 let rows=[];try{rows=await api('/api/downloads');list.innerHTML=''}
 catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()))}
 rows.forEach(r=>{const c=recCard(r.name||r.hash,
  `${statusTag(r.status)}<span>尝试 ${r.attempts}</span><span>${fmtTime(r.updated_at)}</span>`);
  c.dataset.statusGroup=['failed','error'].includes(r.status)?'failed':
   ['done','success','completed','archived'].includes(r.status)?'done':'active';
  list.append(c)});
 if(!rows.length&&!list.querySelector('.empty-state'))list.innerHTML=emptyState('暂无下载归档记录');
}
async function recordsPage(){
 const kind=qs.get('kind')||'transfer';
 const title=kind==='archive'?'归档历史':kind==='play'?'播放记录':kind==='unlock'?'解锁记录':'转存记录';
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
   `${statusTag(r.status)}<span>${esc(kindLabel(r.kind))}</span><span>${esc(r.drive||'')}</span><span>${fmtTime(r.updated_at)}</span>`,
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
  if(!rows.length)list.innerHTML=emptyState('暂无记录',true)};
 if(kind==='play'){const bar=el('div','btn-row subnav');
  [['','全部'],['start','开始'],['progress','播放中'],['pause','暂停'],['stop','停止'],['stopped','已停止']]
  .forEach(([v,label],i)=>{const b=el('button','btn btn-sm'+(i===0?' btn-primary':''),label);
   b.onclick=()=>{[...bar.children].forEach(x=>x.classList.toggle('btn-primary',x===b));
    [...list.children].forEach(c=>{c.style.display=(!v||c.dataset.status===v)?'':'none'})};
   bar.append(b)});body.append(bar)}
 body.append(list);load(kind);
}
const JOB_LABEL={'subs-run':'订阅检查','radar':'雷达','subs-brief':'订阅简报',
 'pt-subs':'PT 订阅','checkin':'签到','checkin-retry':'签到重试','pt-checkin':'PT 签到',
 'media-scan':'媒体扫描','housekeeping':'每日清理','archive-poll':'归档轮询',
 'qb-archive':'qB 归档','gap-totals-refresh':'缺集统计'};
async function logsPage(){
 const body=await shell('全局日志');if(!body)return;
 const schedCard=sectionCard('调度状态');body.append(schedCard);
 const schedList=el('div','list');schedCard.append(schedList);
 api('/api/scheduler').then(jobs=>{
  (jobs||[]).forEach(j=>{
   const cadence=j.daily_at?`每日 ${j.daily_at}`:(j.interval_sec>=3600?`每 ${Math.round(j.interval_sec/3600)} 小时`:`每 ${Math.max(1,Math.round((j.interval_sec||0)/60))} 分钟`);
   schedList.append(recCard(JOB_LABEL[j.name]||'定时任务',
    `${j.running?'<span class="tag warn">运行中</span>':statusTag(j.last_status||'—')}`+
    `<span>${cadence}</span>`+
    `<span>上次成功 ${j.last_success?fmtTime(j.last_success):'—'}</span>`+
    `<span>下次 ${j.next_run?fmtTime(j.next_run):'—'}</span>`+
    `${j.last_error?`<span>${esc(j.last_error)}</span>`:''}`))});
  if(!(jobs||[]).length)schedList.innerHTML=emptyState('暂无调度任务',true);
 }).catch(()=>{schedList.innerHTML=emptyState('调度状态加载失败',true)});
 const filterBar=el('div','btn-row subnav');
 const list=el('div','list');
 [['','全部'],['system','系统'],['subs','订阅'],['archive','归档'],
  ['checkin','签到']].forEach(([v,label],i)=>{
  const b=el('button','btn btn-sm'+(i===0?' btn-primary':''),label);
  b.onclick=()=>{[...filterBar.children].forEach(x=>x.classList.toggle('btn-primary',x===b));
   [...list.children].forEach(c=>{c.style.display=(!v||c.dataset.category===v)?'':'none'})};
  filterBar.append(b)});
 const routineLabel=el('label','small muted',' 显示例行任务');
 const routine=el('input');routine.type='checkbox';routineLabel.prepend(routine);filterBar.append(routineLabel);
 const clearBtn=el('button','btn btn-sm','一键清理');
 onBusy(clearBtn,async()=>{if(!await confirmModal('清理任务/扫描日志？签到与播放记录保留。'))return;
  const r=await api('/api/logs/clear',{method:'POST'});
  toast(`已清理 ${(r.job_runs||0)+(r.scan_runs||0)} 条`);load()});
 filterBar.append(clearBtn);
 body.append(filterBar);body.append(list);
 const logSeq=makeSeq();
 const load=async()=>{const my=logSeq.next();list.innerHTML=loadingState();
  let rows;try{rows=await api('/api/logs'+(routine.checked?'?include_routine=1':''))}
  catch(e){if(logSeq.current(my)){list.innerHTML='';list.append(errorState(e.message,load))}return}
  if(!logSeq.current(my))return;
  list.innerHTML='';
  rows.forEach(r=>{const title=r.kind==='job'?(JOB_LABEL[r.title]||'任务'):r.title;
   const c=recCard(`${kindLabel(r.kind)} · ${title||''}`,
   `${statusTag(r.status)}<span>${esc(r.detail||'')}</span><span>${fmtTime(r.created_at)}</span>`);
   c.dataset.kind=r.kind||'';
   c.dataset.category=
    r.kind==='checkin'||r.kind==='pt-checkin'||/checkin/.test(r.title||'')?'checkin':
    /subs|radar|pt-subs/.test(r.title||'')?'subs':
    /archive|qb/.test(r.title||'')?'archive':
    /play/.test(r.title||'')?'play':'system';
   list.append(c)});
  if(!rows.length)list.innerHTML=emptyState('暂无日志')};
 routine.onchange=load;
 await load();
}

