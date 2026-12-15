'use strict';
/* Tesea Web UI — AI 助手/备份/发现/归档任务/字幕/识别/缓存/秒传页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- AI assistant ---------- */
async function aiPage(){
 const body=await shell('助手');if(!body)return;
 const st=await api('/api/ai/status').catch(()=>({}));
 const card=el('div','card');
 card.innerHTML=`<div class="muted small">${st.configured?esc(st.model)+' · '+esc(st.base_url):'未配置：在设置里填写 ai_base_url / ai_model / ai_api_key'}</div>
  <div id="chat" class="list" style="margin:10px 0"></div>
  <div class="toolbar" style="margin:0"><input id="q" placeholder="问库、订阅、签到…" style="flex:1" ${st.configured?'':'disabled'}>
  <button class="btn btn-primary" id="send" ${st.configured?'':'disabled'}>发送</button></div>`;
 body.append(card);
 const chat=card.querySelector('#chat'),history=[];
 const bubble=(who,text)=>{const c=el('div','rec');
  c.innerHTML=`<div class="m"><span>${who}</span></div><div style="white-space:pre-wrap;word-break:break-word">${esc(text)}</div>`;
  chat.append(c);c.scrollIntoView({block:'end'});return c};
 const send=async()=>{
  const q=card.querySelector('#q'),text=q.value.trim();if(!text)return;
  q.value='';bubble('我',text);history.push({role:'user',content:text});
  const wait=bubble('AI','思考中…');card.querySelector('#send').disabled=true;
  try{const r=await api('/api/ai/chat',{method:'POST',body:JSON.stringify({messages:history})});
   wait.remove();bubble('AI',r.content||'');
   history.push({role:'assistant',content:r.content||''});
   (r.tools||[]).forEach(t=>bubble('工具',`${t.name} ${t.ok?'✓':'✗'}${t.detail?' · '+t.detail:''}`));
   (r.cards||[]).forEach(cd=>{
    const c=el('div','rec');
    c.innerHTML=`<div class="t">${esc(cd.summary)}</div><div class="m"><span>确认后才执行 · ${fmtTime(cd.expires_at)} 前有效</span></div>`;
    const ops=el('div','ops');
    const ok=opBtn('确认执行',async()=>{ok.disabled=true;
     try{const res=await api('/api/ai/confirm',{method:'POST',body:JSON.stringify({id:cd.id})});
      c.innerHTML=`<div class="t">${esc(res.summary)}</div><div class="m"><span>已执行</span></div>`}
     catch(e){toast(e.message);ok.disabled=false}},'btn-primary');
    const no=opBtn('取消',async()=>{
     await api('/api/ai/cancel',{method:'POST',body:JSON.stringify({id:cd.id})}).catch(()=>{});
     c.remove()});
    ops.append(ok,no);c.append(ops);chat.append(c)});
  }catch(e){wait.remove();bubble('AI','出错：'+e.message)}
  card.querySelector('#send').disabled=false};
 card.querySelector('#send').onclick=send;
 card.querySelector('#q').addEventListener('keydown',e=>{if(e.key==='Enter')send()});
}

/* ---------- backup ---------- */
async function backupPage(){
 const body=await shell('备份');if(!body)return;
 const bar=el('div','toolbar');
 bar.innerHTML=`<button class="btn btn-primary" id="create">创建备份</button>
  <select id="mode" aria-label="恢复模式"><option value="merge">合并恢复</option><option value="overwrite">覆盖恢复</option></select>`;
 body.append(bar);
 const list=el('div','list');body.append(list);
 const diffBox=el('div');body.append(diffBox);
 const load=async()=>{
  const rows=await api('/api/backups').catch(()=>[]);
  list.innerHTML='';
  rows.forEach(b=>{
   const tables=b.tables?Object.entries(b.tables).reduce((a,[,n])=>a+n,0):0;
   list.append(recCard(b.name,
    `<span>${fmtTime(b.created_at)} · ${fmtSize(b.size)} · ${esc(b.generator||'')} · ${tables} 行${b.kind==='pre-restore'?' · 恢复前自动备份':''}</span>`,[
    opBtn('下载',()=>{location.href='/api/backups/'+encodeURIComponent(b.name)+'/download'}),
    opBtn('恢复预览',async()=>{
     const mode=bar.querySelector('#mode').value;
     diffBox.innerHTML='<div class="card">生成差异预览…</div>';
     try{const pv=await api(`/api/backups/${encodeURIComponent(b.name)}/preview`,
       {method:'POST',body:JSON.stringify({mode})});
      renderDiff(pv)}catch(e){diffBox.innerHTML='';toast(e.message)}}),
    opBtn('删除',async()=>{if(!confirm('删除备份 '+b.name+'？'))return;
     await api('/api/backups/'+encodeURIComponent(b.name),{method:'DELETE'});load()},'btn-danger')]))});
  if(!rows.length)list.innerHTML=emptyState('暂无备份')};
 const renderDiff=pv=>{
  const card=el('div','card');
  const modeLabel=pv.mode==='overwrite'?'覆盖':'合并';
  let html=`<h2>差异预览 · ${esc(pv.name)} · ${modeLabel}</h2>`;
  (pv.warnings||[]).forEach(w=>{html+=`<div class="muted small">${esc(w)}</div>`});
  html+='<div class="list" style="margin-top:8px">';
  for(const t of pv.tables){
   if(t.skipped){html+=`<div class="rec"><div class="t">${esc(t.table)}</div><div class="m"><span>跳过：${esc(t.skipped)} · 备份 ${t.backup_rows} 行</span></div></div>`;continue}
   html+=`<div class="rec"><div class="t">${esc(t.table)}</div>
    <div class="m"><span>新增 ${t.insert} · 覆盖 ${t.overwrite} · 相同 ${t.identical} · 仅当前 ${t.current_only}${pv.mode==='overwrite'?'（将删除）':'（保留）'}</span></div>
    ${(t.warnings||[]).map(w=>`<div class="m"><span>${esc(w)}</span></div>`).join('')}</div>`}
  html+='</div>';
  card.innerHTML=html;
  const ops=el('div','btn-row');
  const go=opBtn(`确认${modeLabel}恢复`,async()=>{
   if(!confirm(`按预览执行${modeLabel}恢复？`))return;
   go.disabled=true;go.textContent='恢复中…';
   try{const r=await api(`/api/backups/${encodeURIComponent(pv.name)}/restore`,
     {method:'POST',body:JSON.stringify({mode:pv.mode,token:pv.token,confirm:true})});
    toast('恢复完成'+(r.pre_backup?'，恢复前备份 '+r.pre_backup:''));
    diffBox.innerHTML='';load()}
   catch(e){toast(e.message);go.disabled=false;go.textContent=`确认${modeLabel}恢复`}},'btn-primary');
  ops.append(go,opBtn('取消',()=>{diffBox.innerHTML=''}));
  card.append(ops);diffBox.innerHTML='';diffBox.append(card);
  card.scrollIntoView({block:'start'})};
 bar.querySelector('#create').onclick=async e=>{
  e.target.disabled=true;e.target.textContent='备份中…';
  try{const b=await api('/api/backups',{method:'POST'});toast('已备份 '+b.name);load()}
  catch(err){toast(err.message)}
  e.target.disabled=false;e.target.textContent='创建备份'};
 load();
}


/* ---------- discover / tasks / subtitles / recognize / cache / rapid ---------- */
async function discoverPage(){
 const body=await shell('发现');if(!body)return;
 const list=el('div','list');body.append(list);
 let curType='movie';const load=async type=>{curType=type;
  list.innerHTML=emptyState('加载中…',true);
  let d;try{d=await api('/api/discover?type='+type)}
  catch(e){list.innerHTML=emptyState(e.message,true);return}
  if(!d.configured){list.innerHTML=emptyState('未配置 TMDB：在设置里填写 tmdb_api_key');return}
  list.innerHTML='';
  (d.items||[]).forEach(it=>{
   const ops=[];
   if(it.subscribed)ops.push(opBtn('已订阅',()=>{}));
   else ops.push(opBtn('订阅',async ev=>{try{
     await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(
      {id:it.tmdb_id,title:it.title,year:it.year,media_type:type})});
     ev.target.textContent='已订阅';toast('已订阅')}catch(e){toast(e.message)}},'btn-primary'));
   list.append(recCard(it.title,
    `<span>${it.year||''} · ★ ${Number(it.rating||0).toFixed(1)}</span>${it.in_library?'<span class="tag ok">已入库</span>':''}<span>${esc((it.overview||'').slice(0,60))}</span>`,
    ops))});
  if(!(d.items||[]).length)list.innerHTML=emptyState('暂无榜单',true)};
 const initial=tabs(body,[['movie','电影'],['tv','剧集']],load,'movie');
 const refresh=opBtn('刷新榜单',()=>load(curType));body.append(refresh);
 body.append(list);load(initial);
}
async function tasksPage(){
 const body=await shell('归档任务');if(!body)return;
 const bar=el('div','btn-row subnav');
 bar.append(opBtn('新建任务',()=>toast('归档任务创建未实现'),'btn-primary'),
  opBtn('立即扫描',()=>toast('归档扫描由调度执行')));body.append(bar);
 const rows=await api('/api/archive-tasks').catch(()=>[]);
 const list=el('div','list');body.append(list);
 rows.forEach(r=>list.append(recCard(r.title||'—',
  `<span>${esc({archive:'归档',qb:'qB 归档',transfer:'待转存'}[r.kind]||r.kind)}</span>${statusTag(r.status)}<span>${fmtTime(r.created_at)}</span>`,
  null,r.detail||'')));
 if(!rows.length)list.innerHTML=emptyState('暂无归档任务');
}
async function subtitlesPage(){
 const body=await shell('字幕补全');if(!body)return;
 const st=await api('/api/subtitles/status').catch(()=>({}));
 const bar=el('div','btn-row subnav');
 const subList=el('div','list');
 bar.append(opBtn('扫描缺字幕',async()=>{try{const d=await api('/api/subtitles/scan',{method:'POST'});
   toast(`缺字幕 ${d.missing} 条`);subList.innerHTML='';
   (d.items||[]).forEach(it=>subList.append(recCard(it.title||'—',
    `<span>${it.season?`S${it.season}E${it.episode}`:''}</span><span>缺 ${(it.missing_langs||[]).join('/')}</span>`,
    [opBtn('补全',async()=>{try{const r=await api('/api/subtitles/fill',{method:'POST',body:JSON.stringify({item_id:it.item_id})});
      toast(r.ok?'已补全':(r.error||r.status))}catch(e){toast(e.message)}})])));
   if(!(d.items||[]).length)subList.innerHTML=emptyState('不缺字幕',true);
  }catch(e){toast(e.message)}},'btn-primary'),
  opBtn('补全一批（最多 20 条）',async()=>{try{const r=await api('/api/subtitles/fill-batch',{method:'POST',body:'{}'});
   toast(`补全 ${r.filled}/${r.attempted}，失败 ${r.failed}`);setTimeout(()=>location.reload(),800)}catch(e){toast(e.message)}}),
  opBtn('去设置修改字幕配置',()=>location.href='/settings'));body.append(bar);body.append(subList);
 const card=el('div','card');card.innerHTML='<h2>补全记录</h2>';
 const stBox=el('div');card.append(stBox);
 stBox.innerHTML=st.configured
  ?`<div class="muted small">OpenSubtitles 已配置 · 电影 ${st.movies||0} · 集 ${st.episodes||0}</div>`
  :emptyState('未配置 OpenSubtitles：在设置里填写 opensubtitles_api_key 后启用');
 body.append(card);
}
async function recognizePage(){
 const body=await shell('识别测试');if(!body)return;
 const card=el('div','card');
 card.innerHTML=`<div class="toolbar" style="margin:0">
  <input id="name" placeholder="文件名，如 金关.S01E01.2026.2160p.WEB-DL.mkv" style="flex:1;min-width:200px">
  <button class="btn btn-primary" id="go">开始识别</button></div>
  <div class="list" id="out" style="margin-top:10px"></div>`;
 body.append(card);
 const run=async()=>{
  const name=card.querySelector('#name').value.trim();if(!name)return;
  const out=card.querySelector('#out');out.innerHTML=emptyState('识别中…',true);
  try{const d=await api('/api/recognize',{method:'POST',body:JSON.stringify({name})});
   const p=d.parsed;out.innerHTML='';
   out.append(el('h2','','一、规则解析结果'));
   out.append(recCard(p.title||'（未识别标题）',
    `<span>${p.year||''}${p.is_episode?` · S${p.season}E${p.episode}`:''}${p.tmdb_id?' · TMDB '+p.tmdb_id:''}</span>`));
   out.append(el('h2','','二、AI 解析结果'));
   out.append(recCard('AI 解析','<span>未启用</span>'));
   out.append(el('h2','','三、TMDB 匹配结果'));
   (d.matches||[]).forEach(m=>out.append(recCard(m.name,
    `<span class="tag ok">库内匹配</span><span>${esc(m.type)} · ${m.year||''}${m.tmdb_id?' · TMDB '+m.tmdb_id:''}</span>`,
    [opBtn('详情',()=>location.href='/item?id='+m.id)])));
   if(!(d.matches||[]).length)
    out.append(recCard('库内无匹配','<span>可到订阅页添加</span>',
     [opBtn('去订阅',()=>location.href='/subs')]));
  }catch(e){out.innerHTML=emptyState(e.message,true)}};
 card.querySelector('#go').onclick=run;
 card.querySelector('#name').addEventListener('keydown',e=>{if(e.key==='Enter')run()});
}
async function cachePage(){
 const body=await shell('直链缓存');if(!body)return;
 const d=await api('/api/playback/cache').catch(()=>({total:0,valid:0,rows:[]}));
 const bar=el('div','btn-row subnav');
 bar.append(opBtn('清空缓存',async()=>{
  if(!confirm(`确认清空全部 ${d.total||0} 条直链缓存？`))return;
  try{const r=await api('/api/playback/cache/clear',{method:'POST'});
   toast(`已清空 ${r.cleared} 条`);location.reload()}catch(e){toast(e.message)}},'btn-danger'));body.append(bar);
 const card=el('div','card');
 card.innerHTML=`<div class="muted small">共 ${d.total||0} 条 · 有效 ${d.valid||0} 条</div>`;
 body.append(card);
 const list=el('div','list');body.append(list);
 (d.rows||[]).forEach(r=>list.append(recCard(r.key,
  `${statusTag(r.valid?'ok':'failed')}<span>${r.valid?'有效':'已过期'} · 到期 ${fmtTime(r.expires_at)}</span><span>${fmtTime(r.created_at)}</span>`)));
 if(!(d.rows||[]).length)list.innerHTML=emptyState('暂无直链缓存',true);
}
async function rapidPage(){
 const tab=qs.get('tab')||'tasks';
 const body=await shell({tasks:'115 秒传任务',codes:'秒传码',clean:'115 清理任务',account:'115 账号'}[tab]||'115 秒传任务');if(!body)return;
 subnav(body,RAPID_TABS,tab);
 if(tab==='codes'){const exp=sectionCard('导出秒传码');
  exp.append(el('div','btn-row'));exp.querySelector('.btn-row').append(
   opBtn('下载秒传码',()=>toast('秒传码导出未启用：写路径开启后可用')),
   opBtn('在页面显示',()=>toast('秒传码导出未启用：写路径开启后可用')));body.append(exp);
  const imp=sectionCard('导入秒传码');
  imp.innerHTML+='<div class="toolbar" style="margin:0"><input id="code" placeholder="秒传码" style="flex:1;min-width:180px"><button class="btn btn-primary" id="go">导入秒传码</button></div>';
  body.append(imp);imp.querySelector('#go').onclick=()=>toast('秒传码导入未启用：写路径开启后可用');
  const last=sectionCard('最近一次导入结果');
  last.append(el('div','',emptyState('暂无导入记录',true)));body.append(last);return}
 if(tab==='clean'){const bar=el('div','btn-row subnav');
  bar.append(opBtn('新建清理任务',()=>toast('清理任务未启用：写路径开启后可用'),'btn-primary'));body.append(bar);
  body.append(el('div','card',emptyState('暂无清理任务',true)));return}
 const [st,status]=await Promise.all([
  api('/api/cloud/status').catch(()=>({})),
  loadStatus().then(s=>s||{})]);
 const present=st.login_state_present||{};
 const card=el('div','card');
 const rows=Object.entries(present).map(([k,v])=>
  `<div class="drawer-status-row" style="display:flex;justify-content:space-between;padding:3px 0">
   <span>${esc(k)}</span><span class="dot ${v?'dot-ok':'dot-warn'}"></span></div>`).join('');
 card.innerHTML=`<h2>${tab==='account'?'登录状态':'秒传任务'}</h2>${rows||emptyState('暂无',true)}
  <div class="muted small" style="margin-top:8px">写路径${status.cloud_write?'开':'关（并行期由 Tesee 执行）'} · 今日解锁 ${st.unlocks_today??0}</div>`;
 body.append(card);
 if(tab==='tasks'){const form=sectionCard('新建秒传任务');
  form.innerHTML+='<div class="toolbar" style="margin:0;flex-wrap:wrap"><input id="r-name" placeholder="名称" style="flex:1;min-width:120px"><input id="r-src" placeholder="源目录" style="flex:2;min-width:180px"><input id="r-dst" placeholder="目标路径 /" style="flex:1;min-width:120px"><label class="small"><input type="checkbox" id="r-dry" checked> 预演</label><button class="btn btn-primary" id="r-add">新建并运行</button></div>';
  body.append(form);
  form.querySelector('#r-add').onclick=async()=>{try{
   const r=await api('/api/rapid/tasks',{method:'POST',body:JSON.stringify({
    name:form.querySelector('#r-name').value.trim()||'秒传任务',
    source_dir:form.querySelector('#r-src').value.trim(),
    target_path:form.querySelector('#r-dst').value.trim()||'/',
    dry_run:form.querySelector('#r-dry').checked,run_immediately:true})});
   toast('已创建并运行');setTimeout(()=>location.reload(),800)}catch(e){toast(e.message)}};
  const d=await api('/api/rapid/tasks').catch(()=>({tasks:[]}));
  const list=el('div','list');body.append(list);
  (d.tasks||[]).forEach(t=>{const lr=t.latest_run||{};
   const ops=[];
   if(!t.running)ops.push(opBtn('运行',async()=>{try{await api(`/api/rapid/tasks/${t.id}/run`,{method:'POST',body:'{}'});
     toast('已开始');setTimeout(()=>location.reload(),800)}catch(e){toast(e.message)}}));
   if(lr.status==='failed'||lr.need_upload)ops.push(opBtn('重试',async()=>{try{
     await api(`/api/rapid/tasks/${t.id}/retry`,{method:'POST',body:JSON.stringify({dry_run:false,upload_fallback:true})});
     toast('已重试');setTimeout(()=>location.reload(),800)}catch(e){toast(e.message)}}));
   list.append(recCard(t.name||'秒传任务',
    `${statusTag(t.running?'running':(lr.status||'idle'))}<span>${esc(t.source_dir||'')} → ${esc(t.target_path||'/')}</span><span>成功 ${lr.rapid_ok||0} · 待上传 ${lr.need_upload||0} · 失败 ${lr.failed||0}</span>`,ops))});
  if(!(d.tasks||[]).length)list.innerHTML=emptyState('暂无秒传任务',true)}
 if(tab==='account'){const c=sectionCard('扫码登录 115');
  c.append(el('div','btn-row'));c.querySelector('.btn-row').append(
   opBtn('扫码登录',()=>toast('扫码登录未启用：切换后可用'),'btn-primary'),
   opBtn('退出 115 登录',()=>toast('未执行')));body.append(c)}
 if(!status.cloud_write&&tab==='tasks')
  body.append(el('div','card',emptyState('写路径未开启，秒传执行不可用',true)));
}

