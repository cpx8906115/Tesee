'use strict';
/* Tesea Web UI — AI 助手/备份/发现/归档任务/字幕/识别/缓存/秒传页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- AI assistant ---------- */
async function aiPage(){
 const body=await shell('助手');if(!body)return;
 let st;try{st=await api('/api/ai/status')}catch(e){st={error:e.message}}
 const card=el('div','card');
 card.innerHTML=`<div class="muted small">${st.error?'状态加载失败：'+esc(st.error):st.configured?esc(st.model||''):'未配置：在设置里填写 AI 接口地址 / 模型 / 密钥'}</div>
  <div id="chat" class="list" style="margin:10px 0"></div>
  <div class="toolbar" style="margin:0"><input id="q" placeholder="问库、订阅、签到…" style="flex:1" ${st.configured?'':'disabled'}>
  <button class="btn btn-primary" id="send" ${st.configured?'':'disabled'}>发送</button>
  <button class="btn" id="newchat">新对话</button></div>`;
 body.append(card);
 const chat=card.querySelector('#chat'),history=[];
 const TOOL_LABEL={library_stats:'媒体库统计',search_library:'搜索媒体库',
  subscription_status:'订阅状态',recent_activity:'最近活动',checkin_status:'签到状态',
  propose_subscription_status:'提议调整订阅',propose_mark_played:'提议标记已看',
  propose_scan_library:'提议扫描媒体库'};
 const toolLabel=n=>TOOL_LABEL[n]||'其他工具';
 let aiBusy=false;
 /* Restore persisted conversation (server-side, schema v41):
    reopening /ai must not force a re-ask. */
 try{const h=await api('/api/ai/history');
  (h.messages||[]).forEach(m=>{history.push({role:m.role,content:m.content});
   const c=el('div','rec');
   c.innerHTML=`<div class="m"><span>${m.role==='user'?'我':'AI'}</span></div><div style="white-space:pre-wrap;word-break:break-word">${esc(m.content)}</div>`;
   chat.append(c)})}catch(e){}
 const bubble=(who,text)=>{const c=el('div','rec');
  c.innerHTML=`<div class="m"><span>${who}</span></div><div style="white-space:pre-wrap;word-break:break-word">${esc(text)}</div>`;
  chat.append(c);c.scrollIntoView({block:'end'});return c};
 const send=async()=>{
  /* Enter and the send button share this path: without a busy
     guard, Enter during a reply double-sent the question. */
  if(aiBusy)return;
  const q=card.querySelector('#q'),text=q.value.trim();if(!text)return;
  aiBusy=true;
  q.value='';bubble('我',text);history.push({role:'user',content:text});
  const wait=bubble('AI','思考中…');card.querySelector('#send').disabled=true;
  try{const r=await api('/api/ai/chat',{method:'POST',body:JSON.stringify({messages:history}),timeout:180000});
   wait.remove();bubble('AI',r.content||'');
   history.push({role:'assistant',content:r.content||''});
   (r.tools||[]).forEach(t=>bubble('工具',`${toolLabel(t.name)} ${t.ok?'✓':'✗'}${t.detail?' · '+(t.detail==='confirm card'?'已生成确认卡':friendlyErr(t.detail)):''}`));
   (r.cards||[]).forEach(cd=>{
    const c=el('div','rec');
    c.innerHTML=`<div class="t">${esc(cd.summary)}</div><div class="m"><span>确认后才执行 · ${fmtTime(cd.expires_at)} 前有效</span></div>`;
    const ops=el('div','ops');
    const ok=opBtn('确认执行',async()=>{ok.disabled=true;
     try{const res=await api('/api/ai/confirm',{method:'POST',body:JSON.stringify({id:cd.id})});
      c.innerHTML=`<div class="t">${esc(res.summary)}</div><div class="m"><span>已执行</span></div>`}
     catch(e){toastError(e.message);ok.disabled=false}},'btn-primary');
    const no=opBtn('取消',async()=>{
     await api('/api/ai/cancel',{method:'POST',body:JSON.stringify({id:cd.id})}).catch(()=>{});
     c.remove()});
    ops.append(ok,no);c.append(ops);chat.append(c)});
  }catch(e){wait.remove();bubble('AI','出错：'+e.message)}
  aiBusy=false;
  card.querySelector('#send').disabled=!st.configured};
 card.querySelector('#send').onclick=send;
 card.querySelector('#newchat').onclick=async()=>{
  await api('/api/ai/history',{method:'DELETE'}).catch(()=>{});
  history.length=0;chat.innerHTML=''};
 card.querySelector('#q').addEventListener('keydown',e=>{
  if(e.key==='Enter'&&!e.isComposing)send()});
}

/* ---------- backup ---------- */
const TABLE_LABEL={settings:'设置',users:'用户',sessions:'登录会话',libraries:'媒体库',
 library_roots:'媒体库目录',items:'媒体条目',file_index:'文件索引',scan_runs:'扫描记录',
 play_states:'播放进度',play_records:'播放记录',unlock_ledger:'解锁台账',
 transfer_records:'转存记录',archive_records:'归档记录',direct_url_cache:'直链缓存',
 qb_archive_state:'qB 归档状态',archive_stability:'归档稳定性',subscriptions:'订阅',
 sub_candidates:'订阅候选',pt_sites:'PT 站点',pt_subs:'PT 订阅',pt_checkins:'PT 签到',
 checkin_records:'签到记录',job_runs:'任务记录',import_id_map:'导入映射',people:'演职员',
 item_people:'条目演职员',media_streams:'媒体流',item_subtitles:'字幕',
 archive_tasks:'归档任务',sub_rules:'订阅规则',
 subtitle_completion_records:'字幕补全记录',pt_download_ledger:'PT 下载台账',
 rapid_tasks:'秒传任务',rapid_runs:'秒传运行',rapid_history:'秒传历史',
 rapid_states:'秒传状态',audit_log:'审计日志',archive_orphans:'归档孤儿',
 sso_used_tokens:'登录令牌',tmdb_tv_totals:'剧集总集数',collections:'合集',
 collection_items:'合集成员',api_keys:'API 密钥',
 schema_migrations:'结构版本',ai_chat_history:'AI 对话历史'};
const tableLabel=t=>TABLE_LABEL[t]||'其他数据表';
const SKIP_LABEL={'live sessions are never restored':'登录会话不恢复',
 'expiring URLs are never restored':'直链缓存不恢复',
 'SSO tokens are never restored':'登录令牌不恢复',
 'schema version is owned by the running binary':'结构版本由当前程序管理',
 'table does not exist in current schema':'当前结构中无此表'};
const backupWarning=w=>{
 const msg=String(w||'');let m;
 if(m=/^backup schema v(\d+), current schema v(\d+)/.exec(msg))
  return `备份结构版本 v${m[1]}，当前 v${m[2]}，仅比较和恢复共同字段`;
 if(m=/^table (\S+) not in backup/.exec(msg))
  return `${tableLabel(m[1])}不在备份中，当前数据保留`;
 if(/^restore will refuse: unknown table/.test(msg))return'恢复将拒绝：备份含未知数据表';
 if(/not in current schema; ignored$/.test(msg))return'备份中的一个字段不在当前结构中，已忽略';
 if(/missing from backup$/.test(msg)&&/primary key/.test(msg))return'主键字段不在备份中';
 if(/NOT NULL without default/.test(msg))return'当前有必填字段不在备份中，插入可能失败';
 return/[\u4e00-\u9fff]/.test(msg)?msg:'备份包含无法识别的提示，请谨慎恢复'};
const generatorLabel=g=>{
 const v=String(g||'');
 if(v.startsWith('builtin'))return'内置备份'+(v.includes('failed')?'（数据库导出失败，已改用内置）':'');
 if(v.startsWith('pg_dump'))return'数据库导出'+(v.includes('prune failed')?'（清理旧备份失败）':'');
 return v?'未知方式':''};
async function backupPage(){
 const body=await shell('备份');if(!body)return;
 const bar=el('div','toolbar');
 bar.innerHTML=`<button class="btn btn-primary" id="create">创建备份</button>
  <select id="mode" aria-label="恢复模式"><option value="merge">合并恢复</option><option value="overwrite">覆盖恢复</option></select>`;
 body.append(bar);
 const list=el('div','list');body.append(list);
 const diffBox=el('div');body.append(diffBox);
 const load=async()=>{list.innerHTML=loadingState();
  let rows;try{rows=await api('/api/backups')}
  catch(e){list.innerHTML='';list.append(errorState(e.message,load));return}
  list.innerHTML='';
  rows.forEach(b=>{
   const tables=b.tables?Object.entries(b.tables).reduce((a,[,n])=>a+n,0):0;
   list.append(recCard(b.name,
    `<span>${fmtTime(b.created_at)} · ${fmtSize(b.size)} · ${esc(generatorLabel(b.generator))} · ${tables} 行${b.kind==='pre-restore'?' · 恢复前自动备份':''}</span>`,[
    opBtn('下载',()=>{location.href='/api/backups/'+encodeURIComponent(b.name)+'/download'}),
    opBtn('恢复预览',async()=>{
     const mode=bar.querySelector('#mode').value;
     diffBox.innerHTML='<div class="card">生成差异预览…</div>';
     try{const pv=await api(`/api/backups/${encodeURIComponent(b.name)}/preview`,
       {method:'POST',body:JSON.stringify({mode})});
      renderDiff(pv)}catch(e){diffBox.innerHTML='';toastError(e.message)}}),
    opBtn('删除',async()=>{if(!await confirmModal('删除备份 '+b.name+'？'))return;
     await api('/api/backups/'+encodeURIComponent(b.name),{method:'DELETE'});load()},'btn-danger')]))});
  if(!rows.length)list.innerHTML=emptyState('暂无备份')};
 const renderDiff=pv=>{
  const card=el('div','card');
  const modeLabel=pv.mode==='overwrite'?'覆盖':'合并';
  let html=`<h2>差异预览 · ${esc(pv.name)} · ${modeLabel}</h2>`;
  (pv.warnings||[]).forEach(w=>{html+=`<div class="muted small">${esc(backupWarning(w))}</div>`});
  html+='<div class="list" style="margin-top:8px">';
  for(const t of pv.tables||[]){
   if(t.skipped){html+=`<div class="rec"><div class="t">${esc(tableLabel(t.table))}</div><div class="m"><span>跳过：${esc(SKIP_LABEL[t.skipped]||'不恢复')} · 备份 ${t.backup_rows} 行</span></div></div>`;continue}
   html+=`<div class="rec"><div class="t">${esc(tableLabel(t.table))}</div>
    <div class="m"><span>新增 ${t.insert} · 覆盖 ${t.overwrite} · 相同 ${t.identical} · 仅当前 ${t.current_only}${pv.mode==='overwrite'?'（将删除）':'（保留）'}</span></div>
    ${(t.warnings||[]).map(w=>`<div class="m"><span>${esc(backupWarning(w))}</span></div>`).join('')}</div>`}
  html+='</div>';
  card.innerHTML=html;
  const ops=el('div','btn-row');
  const go=opBtn(`确认${modeLabel}恢复`,async()=>{
   if(!await confirmModal(`按预览执行${modeLabel}恢复？`))return;
   go.disabled=true;go.textContent='恢复中…';
   try{const r=await api(`/api/backups/${encodeURIComponent(pv.name)}/restore`,
     {method:'POST',body:JSON.stringify({mode:pv.mode,token:pv.token,confirm:true}),timeout:180000});
    toast('恢复完成'+(r.pre_backup?'，恢复前备份 '+r.pre_backup:''));
    diffBox.innerHTML='';load()}
   catch(e){toastError(e.message);go.disabled=false;go.textContent=`确认${modeLabel}恢复`}},'btn-primary');
  ops.append(go,opBtn('取消',()=>{diffBox.innerHTML=''}));
  card.append(ops);diffBox.innerHTML='';diffBox.append(card);
  card.scrollIntoView({block:'start'})};
 bar.querySelector('#create').onclick=async e=>{const btn=e.currentTarget;
  btn.disabled=true;btn.textContent='备份中…';
  try{const b=await api('/api/backups',{method:'POST',timeout:180000});toast('已备份 '+b.name);load()}
  catch(err){toastError(err.message)}
  btn.disabled=false;btn.textContent='创建备份'};
 load();
}


/* ---------- discover / tasks / subtitles / recognize / cache / rapid ---------- */
async function discoverPage(){
 /* 发现已并入订阅页（2026-12-17）：旧链接重定向，榜单页签经 dtab 保留。 */
 const dtab=qs.get('tab');
 location.replace('/subs?tab=discover'+(dtab?'&dtab='+encodeURIComponent(dtab):''));
}
async function tasksPage(){
 const body=await shell('归档刮削');if(!body)return;
 const DRIVE_LABEL={p115:'115 网盘',guangya:'光鸭云盘',local:'本地'};
 /* 任务管理（/api/archive/tasks）：列表/新建/编辑/删除/立即运行。
    新建默认停用+预演（后端安全默认），表单如实呈现开关。
    防误改（2026-12-20 A组7）：保存前 diff 预览（旧→新+影响），
    危险项二次确认并带 confirm:true；后端同规则再拦一道
    （409 confirm_required 带 diff），绕过前端也改不了。 */
 const AT_LABEL={name:'名称',drive:'网盘',watch_dir:'监控目录',
  target_root:'目标根目录',strm_root:'STRM 根目录',category_rules:'分类规则',
  enabled:'启用',dry_run:'预演',interval_minutes:'间隔（分钟）',
  fixed_tmdb_id:'固定映射 TMDB ID',fixed_media_type:'固定映射类型',
  fixed_season:'固定映射季',naming_templates:'命名模板',use_ai:'AI 辅助识别',
  delete_empty_dir:'删除空目录',skip_existing:'跳过已存在'};
 const AT_IMPACT={drive:'改在另一个网盘/本地源上监控与归档',
  watch_dir:'之后只扫新目录，旧目录的新文件不再归档',
  target_root:'之后归档文件落到新根目录下',strm_root:'之后 STRM 写到新根目录下',
  category_rules:'分类落点子目录随之改变',enabled:'启用后按间隔自动运行',
  dry_run:'关闭预演后真实移动/落盘',interval_minutes:'轮询频率改变，过小会增加网盘请求',
  fixed_tmdb_id:'监控目录全部文件按固定作品归档',
  fixed_media_type:'固定映射的电影/电视剧类型改变',
  fixed_season:'固定映射归入的季改变',delete_empty_dir:'归档后会删除源端空目录',
  naming_templates:'之后归档的目录/文件名按新模板生成（已归档文件不改名）'};
 const AT_DANGER=new Set(['drive','watch_dir','target_root','strm_root',
  'category_rules','naming_templates','interval_minutes','fixed_tmdb_id',
  'fixed_media_type','fixed_season']);
 const NAMING_DEFAULTS={folder:'{title}{?year: ({year})} {tmdb_tag}',
  season:'Season {season}',tv_file:'{title}.{season_episode}{ext}',
  movie_file:'{title}{?year:({year})}{ext}'};
 /* 与后端 Normalized 一致：默认组件不存，表单全默认 == 已存 {}。 */
 const atNamingNorm=v=>{const o={};for(const k of Object.keys(NAMING_DEFAULTS)){
   const s=String((v||{})[k]||'').trim();
   if(s&&s!==NAMING_DEFAULTS[k])o[k]=s}return o};
 const atFmt=(k,v)=>k==='category_rules'?JSON.stringify(v||[]):
  k==='naming_templates'?JSON.stringify(atNamingNorm(v)):
  typeof v==='boolean'?(v?'开':'关'):(v===''||v==null?'（空）':String(v));
 const atDiff=(base,payload)=>{
  const old=base||{name:'',drive:'local',watch_dir:'',target_root:'',
   strm_root:'',category_rules:[],enabled:false,use_ai:true,dry_run:true,
   delete_empty_dir:true,interval_minutes:5,fixed_tmdb_id:0,
   fixed_media_type:'',fixed_season:0,skip_existing:false,
   naming_templates:{}};
  const live=!!payload.enabled&&!payload.dry_run;
  const out=[];
  for(const k of Object.keys(AT_LABEL)){
   const ov=atFmt(k,old[k]),nv=atFmt(k,payload[k]);
   if(ov===nv)continue;
   let dangerous=false;
   if(base){dangerous=AT_DANGER.has(k)||
    (k==='enabled'&&!old.enabled&&payload.enabled)||
    (k==='dry_run'&&old.dry_run&&!payload.dry_run)||
    (k==='delete_empty_dir'&&!old.delete_empty_dir&&payload.delete_empty_dir)}
   else if(live&&(k==='enabled'||k==='dry_run'))dangerous=true;
   out.push({field:k,label:AT_LABEL[k],old:ov,new:nv,dangerous,
    impact:dangerous?AT_IMPACT[k]||'':''})}
  return out};
 const atPreview=async(changes,editing)=>{
  const danger=changes.some(c=>c.dangerous);
  const lines=changes.map(c=>(c.dangerous?'[危险] ':'')+c.label+'：'+
   c.old+' → '+c.new+(c.impact?'（'+c.impact+'）':''));
  return confirmModal((editing?'保存前核对变更：':'创建前核对：')+'\n'+
   lines.join('\n')+(danger?'\n含危险变更，确认后立即生效。':''),
   {title:editing?'保存归档任务':'创建归档任务',
    okLabel:danger?'确认保存':'保存',danger})};
 /* 保存（含后端 409 confirm_required 兜底：展示服务端 diff 再确认重试）。 */
 const atSave=async(id,payload)=>{
  const send=()=>id?api('/api/archive/tasks/'+id,
    {method:'PUT',body:JSON.stringify(payload)})
   :api('/api/archive/tasks',{method:'POST',body:JSON.stringify(payload)});
  try{await send();return true}
  catch(e){
   if(!(e.data&&e.data.code==='confirm_required'&&
     Array.isArray(e.data.changes)))throw e;
   const changes=e.data.changes.map(c=>({label:c.label||c.field,
    old:c.old,new:c.new,dangerous:!!c.dangerous,impact:c.impact||''}));
   if(!await atPreview(changes,!!id))return false;
   payload.confirm=true;await send();return true}};
 const mgmt=sectionCard('归档任务管理');body.append(mgmt);
 const mgmtBar=el('div','btn-row');
 const newBtn=el('button','btn btn-primary','新建任务');newBtn.type='button';
 mgmtBar.append(newBtn);mgmt.append(mgmtBar);
 const formCard=el('div','card');formCard.hidden=true;mgmt.append(formCard);
 const taskList=el('div','list');taskList.innerHTML=loadingState();mgmt.append(taskList);
 let editingId=null;
 const field=(label,id,type='text',ph='')=>{
  const row=el('div','setting-row');
  row.innerHTML=`<label for="at-${id}">${esc(label)}</label>`;
  const input=el('input');input.id='at-'+id;input.type=type;
  if(ph)input.placeholder=ph;row.append(input);return{row,input}};
 const buildForm=t=>{
  editingId=t?t.id:null;
  formCard.innerHTML=`<h2>${t?'编辑任务':'新建任务'}</h2>`;
  const name=field('名称','name','text','如 光鸭追更归档');
  name.input.value=t?t.name||'':'';
  const driveRow=el('div','setting-row');
  driveRow.innerHTML='<label for="at-drive">网盘</label>';
  const drive=el('select');drive.id='at-drive';
  [['p115','115 网盘'],['guangya','光鸭云盘'],['local','本地']]
   .forEach(([v,l])=>{const o=el('option','',l);o.value=v;drive.append(o)});
  drive.value=t?t.drive||'local':'local';driveRow.append(drive);
  const watch=field('监控目录','watch_dir','text','网盘/本地源目录');
  watch.input.value=t?t.watch_dir||'':'';
  const target=field('目标根目录','target_root','text','归档落点根目录');
  target.input.value=t?t.target_root||'':'';
  const strm=field('STRM 根目录','strm_root','text','留空用默认');
  strm.input.value=t?t.strm_root||'':'';
  const interval=field('间隔（分钟）','interval_minutes','number');
  interval.input.min='1';interval.input.max='10080';
  interval.input.value=t?t.interval_minutes||5:5;
  const fixedId=field('固定映射 TMDB ID','fixed_tmdb_id','number','0=不固定');
  fixedId.input.min='0';fixedId.input.value=t?t.fixed_tmdb_id||0:0;
  const fixedTypeRow=el('div','setting-row');
  fixedTypeRow.innerHTML='<label for="at-fixed_media_type">固定映射类型</label>';
  const fixedType=el('select');fixedType.id='at-fixed_media_type';
  [['','不固定'],['movie','电影'],['tv','电视剧']]
   .forEach(([v,l])=>{const o=el('option','',l);o.value=v;fixedType.append(o)});
  fixedType.value=t?t.fixed_media_type||'':'';fixedTypeRow.append(fixedType);
  const fixedSeason=field('固定映射季','fixed_season','number','电视剧季号，0=不限');
  fixedSeason.input.min='0';fixedSeason.input.value=t?t.fixed_season||0:0;
  const rulesRow=el('div','setting-row');
  rulesRow.innerHTML='<label for="at-category_rules">分类规则 JSON</label>';
  const rules=el('textarea');rules.id='at-category_rules';rules.rows=3;
  rules.placeholder='[{"media_type":"tv","subdir":"电视剧"}]';
  rules.value=t?JSON.stringify(t.category_rules||[],null,1):'[]';
  rulesRow.append(rules);
  /* 命名模板（B1，v55 入库）：变量按钮+实时预览+识别测试，
     随任务保存到服务端（naming_templates），保存后归档即按
     模板命名。已存值优先；无已存值时兼容读取旧版浏览器草稿
     作为初始值（保存后以服务端为准，草稿不再写入）。 */
  const namingStored=(t&&t.naming_templates)||{};
  let namingDraft={};
  if(!Object.keys(namingStored).length){
   try{namingDraft=JSON.parse(localStorage.getItem(
    'tesea-naming-draft-'+(t?t.id:'new'))||'{}')}catch(_){}}
  const namingInit=k=>namingStored[k]||namingDraft[k]||NAMING_DEFAULTS[k];
  const namingBox=el('div','card');
  namingBox.innerHTML='<h2>命名模板</h2>'+
   '<p class="muted small">随任务保存，保存后归档按此命名；与默认相同的组件不单独存储。'+
   '默认模板与现行命名完全等价。条件段 {?year: ({year})} 表示有年份才显示。</p>';
  const namingInputs={};let namingFocus=null;
  [['folder','目录'],['season','季目录'],['tv_file','剧集文件'],['movie_file','电影文件']]
  .forEach(([k,label])=>{
   const f=field(label,'naming_'+k,'text',NAMING_DEFAULTS[k]);
   f.input.value=namingInit(k);
   f.input.addEventListener('focus',()=>{namingFocus=f.input});
   namingInputs[k]=f.input;namingBox.append(f.row)});
  const varBar=el('div','btn-row');namingBox.append(varBar);
  const FALLBACK_VARS=[['title','标题'],['year','年份'],['year_paren','年份（括号）'],
   ['tmdb_id','TMDB编号'],['tmdb_tag','TMDB标记'],['media_type','类型'],
   ['season','季号'],['season2','季号两位'],['episode','集号'],
   ['episode2','集号两位'],['season_episode','SxxExx'],['ext','扩展名']];
  const renderVarBtns=vars=>{
   varBar.innerHTML='';
   vars.forEach(v=>{
    const name=Array.isArray(v)?v[0]:v.name;
    const label=Array.isArray(v)?v[1]:v.label;
    const b=el('button','btn btn-sm','{'+name+'} '+label);b.type='button';
    b.title='插入变量 {'+name+'}';
    b.onclick=()=>{
     const input=namingFocus||namingInputs.folder;
     const token='{'+name+'}';
     const at=input.selectionStart==null?input.value.length:input.selectionStart;
     input.value=input.value.slice(0,at)+token+input.value.slice(input.selectionEnd==null?at:input.selectionEnd);
     input.focus();input.setSelectionRange(at+token.length,at+token.length);
     namingChanged()};
    varBar.append(b)})};
  renderVarBtns(FALLBACK_VARS);
  api('/api/archive/naming/variables').then(d=>{
   if(d&&Array.isArray(d.variables))renderVarBtns(d.variables)}).catch(()=>{});
  const sampleRow=el('div','btn-row');
  let sampleType='tv';
  const sampleTv=opBtn('示例：电视剧',()=>{sampleType='tv';namingPreview()});
  const sampleMovie=opBtn('示例：电影',()=>{sampleType='movie';namingPreview()});
  const namingReset=opBtn('恢复默认模板',()=>{
   Object.keys(NAMING_DEFAULTS).forEach(k=>{namingInputs[k].value=NAMING_DEFAULTS[k]});
   namingChanged()});
  sampleRow.append(sampleTv,sampleMovie,namingReset);namingBox.append(sampleRow);
  const namingOut=el('div','muted small');namingOut.style.cssText='margin-top:8px;overflow-wrap:anywhere';
  namingBox.append(namingOut);
  const namingTemplates=()=>({folder:namingInputs.folder.value.trim(),
   season:namingInputs.season.value.trim(),tv_file:namingInputs.tv_file.value.trim(),
   movie_file:namingInputs.movie_file.value.trim()});
  let namingTimer=null,namingSeq=0;
  const namingPreview=async()=>{
   const my=++namingSeq;
   try{
    const d=await api('/api/archive/naming/preview',{method:'POST',body:JSON.stringify({
     templates:namingTemplates(),media_type:sampleType,
     title:sampleType==='movie'?'示例电影':'示例剧',
     year:sampleType==='movie'?2023:2024,
     tmdb_id:parseInt(fixedId.input.value,10)||42,season:2,episode:3})});
    if(my!==namingSeq)return;
    namingOut.innerHTML=d.valid
     ?'预览：<strong>'+esc(d.relpath)+'</strong><br>STRM：'+esc(d.strm_relpath)+
      (d.equivalent_to_default?' <span class="tag ok">与默认等价</span>':
       '<br>默认：'+esc(d.default_relpath))
     :'<span class="tag warn">模板无效</span> '+esc((d.errors||[]).join('；'))+
      '<br>实际归档将回退默认命名：'+esc(d.relpath);
   }catch(e){if(my===namingSeq)namingOut.textContent='预览失败：'+e.message}};
  const namingChanged=()=>{
   clearTimeout(namingTimer);namingTimer=setTimeout(namingPreview,350)};
  Object.values(namingInputs).forEach(i=>i.addEventListener('input',namingChanged));
  /* 识别测试：复用归档识别链（固定映射/提示/搜索评分/AI 开关
     随表单），只读不落盘，落点按表单当前模板规划。 */
  const recRow=el('div','setting-row');
  recRow.innerHTML='<label for="at-recognize-name">识别测试文件名</label>';
  const recInput=el('input');recInput.id='at-recognize-name';
  recInput.placeholder='如 示例剧 S01E05 1080p.mkv';
  recRow.append(recInput);namingBox.append(recRow);
  const recOut=el('div','muted small');recOut.style.cssText='margin-top:8px;overflow-wrap:anywhere';
  const recBtn=opBtn('识别测试（只读）',async()=>{
   const filename=recInput.value.trim();
   if(!filename){toastError('请输入文件名');return}
   let categoryRules=[];try{categoryRules=JSON.parse(rules.value.trim()||'[]')}catch(_){}
   recOut.textContent='识别中…';
   try{
    const d=await api('/api/archive/recognize-preview',{method:'POST',timeout:120000,
     body:JSON.stringify({name:filename,task_id:t?t.id:0,
      use_ai:swAI.cb.checked,target_root:target.input.value.trim(),
      strm_root:strm.input.value.trim(),category_rules:categoryRules,
      fixed_tmdb_id:parseInt(fixedId.input.value,10)||0,
      fixed_media_type:fixedType.value,
      fixed_season:parseInt(fixedSeason.input.value,10)||0,
      templates:namingTemplates()})});
    const m=d.match||{};const plan=d.plan||{};
    recOut.innerHTML=d.matched
     ?'命中：<strong>'+esc(m.title||'')+'</strong> '+(m.year||'')+
      ' · TMDB '+m.tmdb_id+' · 置信度 '+Number(d.confidence||0).toFixed(2)+
      '<br>落点：'+esc(plan.target_path||plan.relpath||'')+
      (plan.strm_path?'<br>STRM：'+esc(plan.strm_path):'')+
      '<br>'+esc(d.note||'')
     :'未命中：'+esc(d.note||'无匹配')+
      ((d.naming_errors||[]).length?'<br>模板问题：'+esc(d.naming_errors.join('；')):'');
   }catch(e){recOut.textContent='识别失败：'+e.message}},'btn-primary');
  const recBar=el('div','btn-row');recBar.append(recBtn);namingBox.append(recBar,recOut);
  namingPreview();
  const swEnabled=switchRowEl('启用',t?t.enabled:false);
  const swAI=switchRowEl('AI 辅助识别（use_ai）',t?t.use_ai:true);
  const swDry=switchRowEl('预演（dry_run，不落盘）',t?t.dry_run:true);
  const swSkip=switchRowEl('跳过已存在（skip_existing）',t?t.skip_existing:false);
  const swDelEmpty=switchRowEl('删除空目录',t?t.delete_empty_dir:true);
  formCard.append(name.row,driveRow,watch.row,target.row,strm.row,
   interval.row,fixedId.row,fixedTypeRow,fixedSeason.row,rulesRow,
   namingBox,swEnabled.row,swAI.row,swDry.row,swSkip.row,swDelEmpty.row);
  const row=el('div','btn-row');
  const save=opBtn(t?'保存任务':'创建任务',async()=>{
   let categoryRules;
   try{categoryRules=JSON.parse(rules.value.trim()||'[]')}
   catch(_){toastError('分类规则不是有效 JSON');return}
   if(!Array.isArray(categoryRules)){toastError('分类规则需为 JSON 数组');return}
   const payload={
    name:name.input.value.trim(),drive:drive.value,
    watch_dir:watch.input.value.trim(),target_root:target.input.value.trim(),
    strm_root:strm.input.value.trim(),
    category_rules:categoryRules,
    naming_templates:atNamingNorm(namingTemplates()),
    enabled:swEnabled.cb.checked,use_ai:swAI.cb.checked,
    dry_run:swDry.cb.checked,delete_empty_dir:swDelEmpty.cb.checked,
    interval_minutes:parseInt(interval.input.value,10)||5,
    fixed_tmdb_id:parseInt(fixedId.input.value,10)||0,
    fixed_media_type:fixedType.value,
    fixed_season:parseInt(fixedSeason.input.value,10)||0,
    skip_existing:swSkip.cb.checked};
   if(!payload.watch_dir||!payload.target_root){
    toastError('监控目录与目标根目录必填');return}
   if(payload.fixed_tmdb_id>0&&!payload.fixed_media_type){
    toastError('固定映射需选电影或电视剧');return}
   if(payload.fixed_tmdb_id===0&&(payload.fixed_media_type||payload.fixed_season)){
    toastError('未填固定 TMDB ID 时类型/季须留空/0');return}
   const changes=atDiff(t,payload);
   if(editingId&&!changes.length){toast('无变更，未保存');return}
   if(!await atPreview(changes,!!editingId))return;
   payload.confirm=true;
   try{
    if(!await atSave(editingId,payload))return;
    toast(editingId?'任务已保存':'任务已创建');
    formCard.hidden=true;editingId=null;loadTasks();
   }catch(e){toastError(e.message)}},'btn-primary');
  const cancel=opBtn('取消',()=>{formCard.hidden=true;editingId=null});
  row.append(save,cancel);formCard.append(row);
  formCard.hidden=false;
  formCard.scrollIntoView({block:'nearest'});
 };
 newBtn.onclick=()=>buildForm(null);
 const loadTasks=async()=>{taskList.innerHTML=loadingState();
  let tasks;
  try{const d=await api('/api/archive/tasks');
   tasks=Array.isArray(d)?d:(d.tasks||[]);taskList.innerHTML=''}
  catch(e){taskList.innerHTML='';
   taskList.append(errorState(e.message,loadTasks));return}
  tasks.forEach(t=>taskList.append(recCard(t.name||'未命名任务',
   `${statusTag(t.enabled?'enabled':'disabled')}`+
   `<span>${esc(DRIVE_LABEL[t.drive]||t.drive||'')}</span>`+
   `<span>每 ${t.interval_minutes||'?'} 分钟</span>`+
   `${t.dry_run?'<span class="tag warn">预演</span>':''}`+
   `${t.use_ai?'<span>AI 辅助</span>':''}`+
   `${t.fixed_tmdb_id?`<span>固定 TMDB ${t.fixed_tmdb_id}${t.fixed_season?' S'+t.fixed_season:''}</span>`:''}`+
   `${t.skip_existing?'<span>跳过已存在</span>':''}`,
   [opBtn('立即运行',async()=>{
     if(!t.enabled){toastError('任务未启用，先启用再运行');return}
     try{const r=await api('/api/archive/tasks/'+t.id+'/run',
       {method:'POST',body:'{}',timeout:120000});
      toast(r.message||('已排队运行'+(t.dry_run?'（预演）':'')))}
     catch(e){toastError(e.message)}},'btn-primary'),
    opBtn(t.enabled?'停用':'启用',async()=>{
     if(!t.enabled&&!await confirmModal(
       '启用归档任务「'+(t.name||t.id)+'」？将每 '+(t.interval_minutes||'?')+
       ' 分钟监控 '+(t.watch_dir||'')+' → '+(t.target_root||'')+
       (t.dry_run?'（预演，不落盘）':'（真实移动/落盘）')+'。',
       {title:'启用归档任务',okLabel:'确认启用',danger:!t.dry_run}))return;
     try{await api('/api/archive/tasks/'+t.id,{method:'PUT',
       body:JSON.stringify({enabled:!t.enabled,confirm:true})});
      loadTasks()}catch(e){toastError(e.message)}}),
    opBtn('编辑',()=>buildForm(t)),
    opBtn('删除',async()=>{
     if(!await confirmModal('删除归档任务「'+(t.name||t.id)+'」？监控将停止，已归档文件不受影响。'))return;
     try{await api('/api/archive/tasks/'+t.id,{method:'DELETE'});
      toast('任务已删除');loadTasks()}catch(e){toastError(e.message)}},'btn-danger')],
   [t.watch_dir,t.target_root].filter(Boolean).join(' → '))));
  if(!tasks.length)taskList.innerHTML=emptyState('暂无归档任务，点「新建任务」添加',true)};
 loadTasks();
 /* 归档失败收件箱（B3）：记录/孤儿/节流/qB 聚合，按原因分组，
    每条精确键重试，不做全量重跑。 */
 const failCard=sectionCard('归档失败');body.append(failCard);
 const failBody=el('div');failCard.append(failBody);
 const loadFailures=async()=>{
  failBody.innerHTML=loadingState();
  let d;try{d=await api('/api/archive/failures')}
  catch(e){failBody.innerHTML='';failBody.append(errorState(e.message,loadFailures));return}
  failBody.innerHTML='';
  const groups=Object.entries(d.by_reason||{}).map(([k,v])=>k+' '+v).join(' · ');
  failBody.append(el('div','muted small',
   '共 '+(d.total||0)+' 条'+(d.truncated?'（仅显示最新 '+(d.shown||0)+' 条）':'')+
   (groups?' · '+groups:'')));
  const list=el('div','list');failBody.append(list);
  (d.items||[]).forEach(f=>{
   const ops=f.retryable?[opBtn('重试',async()=>{
     try{const r=await api('/api/archive/failures/retry',{method:'POST',
       body:JSON.stringify({key:f.key}),timeout:120000});
      toast(r.message||'已重试');loadFailures()}
     catch(e){toastError(e.message)}})]:[];
   list.append(recCard(f.title||'—',
    '<span class="tag warn">'+esc(f.reason||'')+'</span>'+
    '<span>'+esc({record:'记录',orphan:'孤儿',stability:'节流',qb:'qB'}[f.kind]||f.kind)+'</span>'+
    statusTag(f.status)+
    (f.attempts?'<span>尝试 '+f.attempts+'</span>':'')+
    '<span>'+fmtTime(f.updated_at)+'</span>'+
    (f.detail?'<span>'+esc(f.detail)+'</span>':'')+
    (f.retry_note?'<span>'+esc(f.retry_note)+'</span>':''),
    ops,f.source_path||f.target_path||''))});
  if(!(d.items||[]).length)list.innerHTML=emptyState('暂无归档失败',true)};
 const failBar=el('div','btn-row');
 failBar.append(opBtn('刷新失败列表',loadFailures));failCard.append(failBar);
 loadFailures();
 /* STRM 审计（C1）：三态计数+覆盖分母，unknown 不判死；
    修复仅隔离本地证据确凿的死 STRM，不删云。 */
 const auditCard=sectionCard('STRM 审计');body.append(auditCard);
 const auditBody=el('div','muted small',
  '扫描库内 STRM 指针：存活/死亡/未知三态。云挂载不可达、未探针 HTTP 记未知，不判定死链。');
 auditCard.append(auditBody);
 const auditList=el('div','list');auditCard.append(auditList);
 let auditFixable=[];
 const auditBar=el('div','btn-row');
 auditBar.append(opBtn('运行审计（500 条）',async()=>{
   auditBody.textContent='审计中…';auditList.innerHTML='';
   try{
    const d=await api('/api/strm/audit/run',{method:'POST',timeout:180000,
     body:JSON.stringify({limit:500,offset:0,probe_http:false})});
    auditFixable=(d.items||[]).filter(i=>i.fixable);
    auditBody.innerHTML='覆盖 <strong>'+d.scanned+' / '+d.total+'</strong>（'+
     Number(d.coverage_pct||0).toFixed(1)+'%）· 存活 '+d.alive+
     ' · 死亡 '+d.dead+' · 未知 '+d.unknown+' · 可隔离 '+d.fixable+
     '<br>'+esc(d.coverage_note||'');
    (d.items||[]).slice(0,100).forEach(i=>{
     auditList.append(recCard(i.name||'—',
      '<span class="tag '+(i.state==='dead'?'warn':'')+'">'+
      esc({dead:'死亡',unknown:'未知',alive:'存活'}[i.state]||i.state)+'</span>'+
      '<span>'+esc(i.reason||'')+'</span><span>'+esc(i.detail||'')+'</span>',
      null,i.source_path||i.path||''))});
    if(!(d.items||[]).length)auditList.innerHTML=emptyState('本批 STRM 全部存活',true);
   }catch(e){auditBody.textContent='审计失败：'+e.message}},'btn-primary'),
  opBtn('隔离可修复死 STRM',async()=>{
   if(!auditFixable.length){toastError('先运行审计，且本批无可隔离项');return}
   if(!await confirmModal('隔离 '+auditFixable.length+
     ' 条死 STRM？仅移动本地 .strm 指针到 .tesee-quarantine，云端文件不删除、不移动。',
     {title:'隔离死 STRM',okLabel:'确认隔离',danger:true}))return;
   try{
    const d=await api('/api/strm/audit/fix',{method:'POST',timeout:120000,
     body:JSON.stringify({items:auditFixable.map(i=>({
      item_id:i.item_id,path:i.path,source_path:i.source_path}))})});
    toast('已隔离 '+d.fixed+' / '+d.total+' 条（云端未动）');
    auditFixable=[];
   }catch(e){toastError(e.message)}}));
 auditCard.append(auditBar);
 const recCardEl=sectionCard('归档记录');body.append(recCardEl);
 const list=el('div','list');list.innerHTML=loadingState();recCardEl.append(list);
 let rows=[];try{rows=await api('/api/archive-tasks');list.innerHTML=''}
 catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()))}
 rows.forEach(r=>list.append(recCard(r.title||'—',
  `<span>${esc(r.kind==='transfer'?'待转存':kindLabel(r.kind))}</span>${statusTag(r.status)}<span>${fmtTime(r.created_at)}</span>`,
  null,r.detail||'')));
 if(!rows.length&&!list.querySelector('.empty-state'))list.innerHTML=emptyState('暂无归档记录',true);
}
async function subtitlesPage(){
 const body=await shell('字幕补全');if(!body)return;
 let st;try{st=await api('/api/subtitles/status')}catch(e){st={error:e.message}}
 const writeOff=!st.error&&st.cloud_write===false;
 const LANG_LABEL={zh:'中文','zh-cn':'中文','zh-tw':'繁体中文',en:'英文',ja:'日文',
  ko:'韩文',fr:'法文',de:'德文',es:'西班牙文',ru:'俄文'};
 const langLabel=l=>LANG_LABEL[String(l||'').toLowerCase()]||'其他语言';
 /* Status first (it used to sit below the scan list under a
    补全记录 title although no records were shown). */
 const card=el('div','card');card.innerHTML='<h2>字幕服务状态</h2>';
 const stBox=el('div');card.append(stBox);
 stBox.innerHTML=st.error
  ?`<div class="muted small">状态加载失败：${esc(st.error)}</div>`
  :`<div class="muted small">${st.configured?'字幕下载已配置（免费账号每日 20 次）':'搜索免登录可用；下载需在设置填写 OpenSubtitles 用户名/密码（免费账号每日 20 次）'}
    · 电影 ${st.movies||0} · 集 ${st.episodes||0}
    · 今日已补全 ${st.filled_today||0}/${st.daily_max||0}
    · ${st.records?'累计补全记录 '+st.records+' 条':'暂无补全记录'}</div>`+
   (writeOff?'<div class="muted small">写路径未开启：可以扫描和试搜，补全不可用。在设置中开启写路径后恢复。</div>':'');
 body.append(card);
 const bar=el('div','btn-row subnav');
 const subList=el('div','list');
 bar.append(opBtn('扫描缺字幕',async()=>{try{const d=await api('/api/subtitles/scan',{method:'POST'});
   toast(`缺字幕 ${d.missing} 条`);subList.innerHTML='';
   (d.items||[]).forEach(it=>subList.append(recCard(it.title||'—',
    `<span>${it.season?`S${it.season}E${it.episode}`:''}</span><span>缺 ${(it.missing_langs||[]).map(langLabel).join('/')}</span>`,
    [opBtn('试搜',async()=>{try{const r=await api('/api/subtitles/search-preview',{method:'POST',body:JSON.stringify({item_id:it.item_id})});
      toast(r.best?`命中 ${langLabel(r.best.language)} ${r.best.release||r.best.file_name||''}（共 ${r.total}，未下载）`:`未命中（共 ${r.total||0}）`)}catch(e){toastError(e.message)}}),
     (()=>{const b=opBtn('补全',async()=>{try{const r=await api('/api/subtitles/fill',{method:'POST',body:JSON.stringify({item_id:it.item_id}),timeout:120000});
      r.ok?toast('已补全'):toastError(friendlyErr(r.error)||STATUS_LABEL[r.status]||'补全失败')}catch(e){toastError(e.message)}});
      if(writeOff){b.disabled=true;b.title='写路径未开启'}return b})()])))
   if(!(d.items||[]).length)subList.innerHTML=emptyState('不缺字幕',true);
  }catch(e){toastError(e.message)}},'btn-primary'),
  (()=>{const b=opBtn('补全一批（最多 20 条）',async()=>{try{const r=await api('/api/subtitles/fill-batch',{method:'POST',body:'{}',timeout:180000});
   toast(`补全 ${r.filled}/${r.attempted}，失败 ${r.failed}`);setTimeout(()=>location.reload(),800)}catch(e){toastError(e.message)}});
   if(writeOff){b.disabled=true;b.title='写路径未开启'}return b})(),
  opBtn('去设置修改字幕配置',()=>location.href='/settings'));body.append(bar);body.append(subList);
}
async function recognizePage(){
 const body=await shell('识别测试');if(!body)return;
 const card=el('div','card');
 card.innerHTML=`<p class="muted small">规则解析文件名并查库内匹配；后端返回识别候选时在下方展示候选（含 AI 辅助候选，如有），无候选不冒充 AI 识别。</p>
  <div class="toolbar" style="margin:0">
  <input id="name" placeholder="文件名，如 金关.S01E01.2026.2160p.WEB-DL.mkv" style="flex:1;min-width:200px">
  <button class="btn btn-primary" id="go">开始识别</button></div>
  <div class="list" id="out" style="margin-top:10px"></div>`;
 body.append(card);
 const recSeq2=makeSeq();
 let recBusy=false;
 const run=async()=>{
  if(recBusy)return;
  const name=card.querySelector('#name').value.trim();if(!name)return;
  recBusy=true;card.querySelector('#go').disabled=true;
  const my=recSeq2.next();
  const out=card.querySelector('#out');out.innerHTML=loadingState('识别中…');
  try{const d=await api('/api/recognize',{method:'POST',body:JSON.stringify({name})});
   if(!recSeq2.current(my))return;
   const p=d.parsed||{};out.innerHTML='';
   out.append(el('h2','','一、规则解析结果'));
   out.append(recCard(p.title||'（未识别标题）',
    `<span>${p.year||''}${p.is_episode?` · S${p.season}E${p.episode}`:''}${p.tmdb_id?' · TMDB '+p.tmdb_id:''}</span>`));
   const candidates=d.candidates||d.ai_candidates||[];
   let step=2;
   if(candidates.length){
    const aiUsed=d.ai_used||d.used_ai||candidates.some(c=>c.source==='ai'||c.ai);
    out.append(el('h2','',`${['','一','二','三'][step]}、识别候选${aiUsed?'（含 AI 辅助）':''}`));
    candidates.forEach(c=>out.append(recCard(
     c.title||c.name||'（无标题候选）',
     `<span>${c.year||''}${(c.media_type||c.type)?' · '+esc(itemTypeLabel(c.media_type||c.type)):''}${(c.tmdb_id||c.id)?' · TMDB '+(c.tmdb_id||c.id):''}${c.confidence!=null?' · 置信度 '+Number(c.confidence).toFixed(2):c.score!=null?' · 评分 '+Number(c.score).toFixed(2):''}${c.source?' · 来源 '+esc(c.source==='ai'?'AI':c.source):''}</span>`)));
    step++;
   }
   out.append(el('h2','',`${['','一','二','三'][step]}、库内匹配结果`));
   (d.matches||[]).forEach(m=>out.append(recCard(m.name,
    `<span class="tag ok">库内匹配</span><span>${esc(itemTypeLabel(m.type))} · ${m.year||''}${m.tmdb_id?' · TMDB '+m.tmdb_id:''}</span>`,
    [opBtn('详情',()=>location.href='/item?id='+m.id)])));
   if(!(d.matches||[]).length)
    out.append(recCard('库内无匹配','<span>可到发现页添加</span>',
     [opBtn('去发现',()=>location.href='/subs?tab=discover')]));
  }catch(e){if(recSeq2.current(my)){out.innerHTML='';out.append(errorState(e.message))}}
  finally{recBusy=false;card.querySelector('#go').disabled=false}};
 card.querySelector('#go').onclick=run;
 card.querySelector('#name').addEventListener('keydown',e=>{
  if(e.key==='Enter'&&!e.isComposing)run()});
}
async function cachePage(){
 const body=await shell('永久缓存');if(!body)return;
 let d;try{d=await api('/api/playback/cache')}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const bar=el('div','btn-row subnav');
 bar.append(opBtn('清空缓存',async()=>{
  if(!await confirmModal(`确认清空全部 ${d.total||0} 条永久缓存？`))return;
  try{const r=await api('/api/playback/cache/clear',{method:'POST'});
   toast(`已清空 ${r.cleared} 条`);location.reload()}catch(e){toastError(e.message)}},'btn-danger'));body.append(bar);
 const card=el('div','card');
 card.innerHTML=`<div class="muted small">共 ${d.total||0} 条 · 有效 ${d.valid||0} 条</div>`;
 body.append(card);
 const list=el('div','list');body.append(list);
 (d.rows||[]).forEach(r=>{
  /* Key is drive|cloudPath|uaHash: show the file and drive,
     not the raw key with its hash suffix. */
  const parts=String(r.key||'').split('|');
  const drive=parts.length>1?parts[0]:'';
  const path=parts.length>2?parts.slice(1,-1).join('|'):(parts[1]||r.key||'');
  const name=path.split('/').filter(Boolean).pop()||'直链';
  const state=r.negative?'失败缓存':r.stale?'待刷新':r.valid?'有效':'已过期';
  list.append(recCard(name,
   `${statusTag(r.negative?'failed':r.valid?'ok':'failed')}<span>${esc(sourceLabel(drive))} · ${state}${r.prefetched?' · 预取':''} · 到期 ${fmtTime(r.expires_at)}</span>`,
   [opBtn('播放验收',async()=>{
     try{const a=await api('/api/playback/acceptance',{method:'POST',timeout:120000,
       body:JSON.stringify({cache_key:r.key})});
      toast(({alive:'验收通过',dead:'判定死链',unknown:'未能确认'}[a.state]||a.state)+
       '：'+(a.message||'')+(a.bytes_read?'（读 '+a.bytes_read+'B）':''),
       a.state==='alive'?'':'error')}
     catch(e){toastError(e.message)}})],path))});
 if(!(d.rows||[]).length)list.innerHTML=emptyState('暂无永久缓存',true);
}
async function rapidPage(){
 const tab=['tasks','account'].includes(qs.get('tab'))?qs.get('tab'):'tasks';
 const body=await shell({tasks:'115 秒传任务',account:'115 账号'}[tab]||'115 秒传任务');if(!body)return;
 subnav(body,RAPID_TABS,tab);
 let st,status;
 try{[st,status]=await Promise.all([api('/api/cloud/status'),
  loadStatus().then(s=>{if(!s)throw new Error('系统状态不可用');return s})])}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const present=st.login_state_present||{};
 const card=el('div','card');
 const PRESENT_LABEL={p115_cookie:'115 登录态',guangya_session:'光鸭登录态',hdhaven:'HDHaven 登录态',jying:'聚影登录态',qb:'qB 登录态',tg:'Telegram'};
 /* 115/光鸭按 drive_health（探活判定）显示，过期登录态不再亮绿点 */
 const health=st.drive_health||{};
 const HEALTH_DRIVE={p115_cookie:'p115',guangya_session:'guangya'};
 const HEALTH_LABEL={ok:'已登录',expired:'登录已过期',degraded:'状态待确认',unknown:'状态待确认',unconfigured:'未设置'};
 const rows=Object.keys(PRESENT_LABEL).map(k=>[k,present[k]]).map(([k,v])=>{
  const h=health[HEALTH_DRIVE[k]];
  const dot=h?(h.state==='ok'?'dot-ok':h.state==='unconfigured'?'dot-muted':'dot-warn')
   :(v?'dot-ok':'dot-warn');
  const suffix=h&&HEALTH_LABEL[h.state]?` · ${HEALTH_LABEL[h.state]}`:'';
  return `<div class="drawer-status-row" style="display:flex;justify-content:space-between;padding:3px 0">
   <span>${esc(PRESENT_LABEL[k]||'登录态')}${suffix}</span><span class="dot ${dot}"></span></div>`}).join('');
 card.innerHTML=`<h2>登录状态</h2>${rows||emptyState('暂无',true)}
  <div class="muted small" style="margin-top:8px">写路径${status.cloud_write?'开':'关'} · 今日解锁 ${st.unlocks_today??0}</div>`;
 if(tab==='account')body.append(card);
 const writeOff=!status.cloud_write;
 if(writeOff&&tab==='tasks'){const banner=el('div','card');
  banner.innerHTML='<h2>写路径未开启</h2>';
  banner.append(el('p','muted','秒传任务可以查看，但新建、运行与重试不可用。在设置中开启写路径后恢复。'));
  body.append(banner)}
 if(tab==='tasks'){const form=sectionCard('新建秒传任务');
  form.innerHTML+='<div class="toolbar" style="margin:0;flex-wrap:wrap"><input id="r-name" placeholder="名称" style="flex:1;min-width:120px"><input id="r-src" placeholder="源目录" style="flex:2;min-width:180px"><input id="r-dst" placeholder="目标路径 /" style="flex:1;min-width:120px"><label class="small"><input type="checkbox" id="r-dry" checked> 预演</label><button class="btn btn-primary" id="r-add">新建并运行</button></div>';
  body.append(form);
  if(writeOff){form.querySelector('#r-add').disabled=true;
   form.querySelector('#r-add').title='写路径未开启'}
  onBusy(form.querySelector('#r-add'),async()=>{
   const r=await api('/api/rapid/tasks',{method:'POST',body:JSON.stringify({
    name:form.querySelector('#r-name').value.trim()||'秒传任务',
    source_dir:form.querySelector('#r-src').value.trim(),
    target_path:form.querySelector('#r-dst').value.trim()||'/',
    dry_run:form.querySelector('#r-dry').checked,run_immediately:true})});
   toast('已创建并运行');setTimeout(()=>location.reload(),800)});
  const list=el('div','list');list.innerHTML=loadingState();body.append(list);
  let d={tasks:[]};try{d=await api('/api/rapid/tasks');list.innerHTML=''}
  catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()))}
  (d.tasks||[]).forEach(t=>{const lr=t.latest_run||{};
   const ops=[];
   if(!t.running){const b=opBtn('运行',async()=>{try{await api(`/api/rapid/tasks/${t.id}/run`,{method:'POST',body:'{}',timeout:120000});
     toast('已开始');setTimeout(()=>location.reload(),800)}catch(e){toastError(e.message)}});
    if(writeOff){b.disabled=true;b.title='写路径未开启'}ops.push(b)}
   if(lr.status==='failed'||lr.need_upload){const b=opBtn('重试',async()=>{try{
     await api(`/api/rapid/tasks/${t.id}/retry`,{method:'POST',body:JSON.stringify({dry_run:false,upload_fallback:true}),timeout:120000});
     toast('已重试');setTimeout(()=>location.reload(),800)}catch(e){toastError(e.message)}});
    if(writeOff){b.disabled=true;b.title='写路径未开启'}ops.push(b)}
   list.append(recCard(t.name||'秒传任务',
    `${statusTag(t.running?'running':(lr.status||'idle'))}<span>${esc(t.source_dir||'')} → ${esc(t.target_path||'/')}</span><span>成功 ${lr.rapid_ok||0} · 待上传 ${lr.need_upload||0} · 失败 ${lr.failed||0}</span>`,ops))});
  if(!(d.tasks||[]).length&&!list.querySelector('.empty-state'))list.innerHTML=emptyState('暂无秒传任务',true)}
}


/* ---------- Symedia parity pages (2026-12-18) ----------
   插件 = Tesea 内置工具目录（按 Sy 分类筛选）; 扩展状态
   已并入设置页顶部; 搜索 = TMDB + 库内; 权重洗版 = 候选评分权重与
   试算; 文件管理 = 库根内浏览。 */
/* 图标贴：brand = 截图同款文字标（5），其余用内置 SVG。 */
/* 插件以工具/功能页为主；115/光鸭登录卡 2026-12-20 按
   用户 要求恢复（深链设置网盘账号扫码区），其余配置类
   入口仍只在设置。EmbyServer 与链接同步合并为一卡。
   2026-12-26 A1 杂物间拆分：AI助手进总览导航、PT 进订阅
   导航（关闭时隐藏）、签到/备份进系统导航，不再占插件卡。
   A6:权重洗版/永久缓存降二级，进插件工具卡（另保留全局
   搜索与设置内入口），不再占归档一级导航。 */
const PLUGIN_TOOLS=[
 ['EmbyServer','链接同步生成 Strm｜归档后自动扫描入库','/libraries?mode=sync',['Emby','链接同步'],'play','green'],
 ['识别测试','文件名规则解析与库内匹配测试；后端返回候选时展示识别候选','/recognize',['AI工具','归档相关'],'sparkles','mint'],
 ['115网盘登录','扫码登录｜手机号登录｜粘贴令牌｜测试连接','/settings?pan=p115',['网盘助手','115'],'5','blue'],
 ['光鸭云盘登录','扫码登录｜手机号登录｜粘贴令牌｜测试连接','/settings?pan=guangya',['网盘助手'],'cloud','teal'],
 ['115秒传','用于将本地文件秒传到 115 网盘，如不能秒传，则转移到指定文件夹后进行重试','/rapid',['网盘助手','115'],'5','blue'],
 ['媒体库','海报墙与播放','/media',['Emby'],'film','amber'],
 ['播放记录','播放历史','/records?kind=play',['Emby'],'history','amber'],
 ['Emby缺集检查','全库缺集扫描与补全订阅','/subs?tab=scan',['Emby','归档相关'],'layers','teal'],
 ['转存监控','转存/解锁记录','/records',['链接同步'],'swap','teal'],
 ['归档刮削','归档任务','/tasks',['归档相关'],'box','amber'],
 ['字幕补全','缺字幕扫描与补全','/subtitles',['归档相关'],'subtitles','violet'],
 ['文件管理','库根内文件浏览','/files',['文件管理'],'file','amber'],
 ['qB归档记录','qB 下载与归档记录','/downloads',['其他工具'],'download','teal'],
 ['频道雷达','TG 频道监控','/subs?tab=radar',['其他工具'],'bell','red'],
 ['权重洗版','候选评分权重、配置方案与试算','/meta-weight',['归档相关'],'chart','violet'],
 ['永久缓存','播放永久缓存查看与清空','/cache',['归档相关','其他工具'],'db','teal'],
];
async function pluginsPage(){
 const body=await shell('插件');if(!body)return;
 /* 真状态：用现有 settings/status 数据判定，不写死已启用。
    加载失败显示状态未知，不冒充可用。 */
 let pluginSettings=null;
 try{pluginSettings=await loadSettings().catch(()=>null)}catch(_){}
 const pByKey={};(pluginSettings||[]).forEach(e=>pByKey[e.key]=e);
 const pVal=k=>(pByKey[k]&&pByKey[k].value)||'';
 const pHas=k=>!!(pByKey[k]&&pByKey[k].has_value);
 const aiConfigured=!!(pVal('ai_base_url')&&pVal('ai_model'));
 const pluginState=name=>{
  if(!pluginSettings)return['状态未知','badge-warn'];
  switch(name){
   case '识别测试':return aiConfigured?['规则可用 · AI 已配置','badge-ok']
     :['规则可用 · AI 未配置','badge-warn'];
   case '字幕补全':return pHas('opensubtitles_api_key')
     ?['已配置','badge-ok']:['未配置（试搜可用）','badge-muted'];
   case '115网盘登录':case '115秒传':
     return pHas('p115_cookie')?['已设置','badge-ok']:['未设置','badge-muted'];
   case '光鸭云盘登录':
     return(pHas('guangya_session')||pHas('guangya_access_token'))
      ?['已设置','badge-ok']:['未设置','badge-muted'];
   case 'qB归档记录':return pVal('qb_url')
     ?['已配置','badge-ok']:['未配置','badge-muted'];
   case '频道雷达':return pVal('radar_channels').trim()
     ?['已配置','badge-ok']:['未配置','badge-muted'];
   default:return['内置 · 可用','badge-ok']}};
 const cats=['全部','Emby','网盘助手','115','链接同步','归档相关','文件管理','AI工具','其他工具'];
 let cat='全部',manage=false;
 /* 截图版式：我的插件 / 插件管理 双页签；管理 = 看状态进配置，
    内置插件不可卸载/停用，不做假开关。 */
 const seg=el('div','plugin-seg');seg.setAttribute('role','tablist');
 const segBtns={};
 [['mine','我的插件'],['manage','插件管理']].forEach(([v,label])=>{
  const b=el('button','plugin-seg-btn',label);b.type='button';b.setAttribute('role','tab');
  b.onclick=()=>{manage=v==='manage';render()};
  segBtns[v]=b;seg.append(b)});
 body.append(seg);
 const bar=el('div','toolbar plugin-toolbar');
 bar.innerHTML='<input type="search" id="q" placeholder="搜索插件名称或描述…" aria-label="搜索插件">';
 body.append(bar);
 const catsBar=el('div','plugin-cats');body.append(catsBar);
 const catBtns={};
 cats.forEach(c=>{const b=el('button','btn btn-sm plugin-cat');b.type='button';
  b.onclick=()=>{cat=c;render()};catBtns[c]=b;catsBar.append(b)});
 const note=el('p','muted small plugin-note');body.append(note);
 const list=el('div','list plugin-list');body.append(list);
 const iconTile=(icon,tone)=>{
  const t=el('span','plugin-icon plugin-icon-'+tone);
  if(icon==='5'){t.classList.add('is-brand');t.textContent=icon}
  else t.innerHTML=ICON[icon]||ICON.box;
  return t};
 const render=()=>{const q=bar.querySelector('#q').value.trim().toLowerCase();
  segBtns.mine.classList.toggle('is-active',!manage);
  segBtns.manage.classList.toggle('is-active',manage);
  segBtns.mine.setAttribute('aria-selected',String(!manage));
  segBtns.manage.setAttribute('aria-selected',String(manage));
  cats.forEach(c=>{const b=catBtns[c];
   b.classList.toggle('is-active',c===cat);
   b.textContent=(c===cat?'✓ ':'')+c});
  note.hidden=!manage;
  note.textContent='内置插件随版本更新，不可卸载；点卡片进对应配置。';
  list.innerHTML='';let shown=0;
  PLUGIN_TOOLS.forEach(([name,desc,href,groups,icon,tone])=>{
   if(cat!=='全部'&&!groups.includes(cat))return;
   if(q&&!(name+desc).toLowerCase().includes(q))return;shown++;
   const card=el('a','plugin-card');card.href=href;
   card.setAttribute('aria-label',name+'：'+desc);
   const main=el('span','plugin-main');
   main.innerHTML=`<span class="plugin-name">${esc(name)}</span>`
    +`<span class="plugin-desc">${esc(desc)}</span>`
    +(manage?(()=>{const[st,cls]=pluginState(name);
       return `<span class="badge ${cls} plugin-state">${esc(st)}</span>`})():'');
   card.append(iconTile(icon,tone),main);
   list.append(card)});
  if(!shown){list.innerHTML=emptyState('没有匹配的插件，换个关键词或分类试试',true);
   const clear=el('button','btn btn-sm','清除搜索与分类');clear.type='button';
   clear.onclick=()=>{bar.querySelector('#q').value='';cat='全部';render()};
   list.querySelector('.empty-state').append(clear)}};
 bar.querySelector('#q').addEventListener('input',render);render();
}
/* A6:/extensions 死页已删（无导航入口、只做 JS 重定向的
   空壳 shell），旧链接由服务端 302 到设置「内置扩展」卡
   （web.go Register），不再下发页面脚本。 */
async function searchPage(){
 const body=await shell('搜索');if(!body)return;
 const card=el('div','card');
 /* Same sources as the 订阅页 merged search (TMDB+豆瓣, 全部
    type): this page used to be TMDB-only with 电视剧 preselected,
    so the same keyword gave different answers per entry point. */
 card.innerHTML=`<div class="toolbar" style="margin:0"><input type="search" id="q" placeholder="输入电影、电视剧名称" aria-label="搜索片名" style="flex:1;min-width:160px">
  <select id="mt" aria-label="类型"><option value="">全部</option><option value="tv">电视剧</option><option value="movie">电影</option></select>
  <button class="btn btn-primary" id="go">搜索</button></div>`;
 body.append(card);
 const libCard=sectionCard('库内结果');const libList=el('div','list');libCard.append(libList);body.append(libCard);
 const tmdbCard=sectionCard('TMDB 结果');const tmdbList=el('div','list');tmdbCard.append(tmdbList);body.append(tmdbCard);
 const doubanCard=sectionCard('豆瓣结果');const doubanList=el('div','list');doubanCard.append(doubanList);body.append(doubanCard);
 libList.innerHTML=emptyState('输入关键词搜索',true);tmdbList.innerHTML=emptyState('输入关键词搜索',true);doubanList.innerHTML=emptyState('输入关键词搜索',true);
 /* 连打竞态：只有最后一次搜索能落屏（此前慢的旧请求后到
    会盖掉新结果）；库内与 TMDB 并行，TMDB 不再等库内查完。 */
 const searchSeq=makeSeq();
 const run=async()=>{const q=card.querySelector('#q').value.trim();if(!q){toast('请输入关键词');return}
  const my=searchSeq.next();
  libList.innerHTML=loadingState('搜索中…');tmdbList.innerHTML=loadingState('搜索中…');doubanList.innerHTML=loadingState('搜索中…');
  const libP=(async()=>{
   try{const d=await api('/api/media/items?quick=1&limit=20&search='+encodeURIComponent(q));
    if(!searchSeq.current(my))return;
    libList.innerHTML='';
    (d.items||[]).forEach(it=>libList.append(recCard(it.name,
     `<span>${it.year||''}${it.episode_count?' · '+it.episode_count+' 集':''}</span>`,
     [opBtn('打开',()=>location.href='/item?id='+it.id)])));
    if(!(d.items||[]).length)libList.innerHTML=emptyState('库内无结果',true);
   }catch(e){if(searchSeq.current(my)){libList.innerHTML='';libList.append(errorState(e.message))}}})();
  const tmdbP=(async()=>{
   try{const rs=await api(`/api/subs/search?q=${encodeURIComponent(q)}&media_type=${card.querySelector('#mt').value}`);
    if(!searchSeq.current(my))return;
    if(!renderTmdbHits(tmdbList,rs))tmdbList.innerHTML=emptyState('TMDB 无结果，换个名称试试',true);
   }catch(e){if(searchSeq.current(my)){tmdbList.innerHTML='';tmdbList.append(errorState(e.message))}}})();
  const doubanP=(async()=>{
   try{const rs=await api(`/api/discover/douban/search?q=${encodeURIComponent(q)}&type=${card.querySelector('#mt').value}`);
    if(!searchSeq.current(my))return;
    if(!renderDoubanHits(doubanList,rs&&rs.items,null,rs&&rs.total))doubanList.innerHTML=emptyState('豆瓣无结果，换个名称试试',true);
   }catch(e){if(searchSeq.current(my)){doubanList.innerHTML='';doubanList.append(errorState(e.message))}}})();
  await Promise.allSettled([libP,tmdbP,doubanP])};
 card.querySelector('#go').onclick=run;
 card.querySelector('#q').addEventListener('keydown',e=>{if(e.key==='Enter'&&!e.isComposing)run()});
}
/* 权重洗版（Sy 截图版式 2026-12-18；A6 2026-12-26 核心四项=分辨率/字幕/体积/来源，恒1的资源类型/杜比/动态/编码降高级视图）：配置方案（默认/新建/
   复制/重命名/删除/导入导出）+ 官方预设 + 精简/高级视图。
   滑杆 1.0 = 当前选片标尺；保存后写入候选评分设置并立即
   影响订阅候选排序（不自动洗版、不花积分）。 */
const WASH_ATTRS=[
 {id:'resolution',label:'分辨率权重',key:'candidate_score_weight_resolution',scale:40,core:1,
  scores:[['2160p / 4K','100%'],['1080p','75%'],['720p','50%'],['480p / 360p','25%']]},
 {id:'releaseType',label:'资源类型权重',key:'candidate_score_weight_release_type',scale:1,
  scores:[['REMUX','+1.5'],['BluRay','+1.2'],['WEB-DL','+1.0'],['WEBRip','+0.6'],['HDTV','+0.3'],['枪版 / CAM','-3（不随权重缩放）']]},
 {id:'dolbyVision',label:'杜比视界权重',key:'candidate_score_weight_dolby_vision',scale:1,
  scores:[['杜比视界 / DV','+2.0']]},
 {id:'dynamicRange',label:'动态范围权重',key:'candidate_score_weight_dynamic_range',scale:1,
  scores:[['HDR10+','+1.7'],['HDR10 / HDR','+1.4'],['HLG','+0.8']]},
 {id:'subtitle',label:'字幕权重',key:'candidate_score_weight_subtitle',scale:20,core:1,
  scores:[['中字 / 双语 / 国语','100%'],['字幕 / 内封 / 外挂','70%'],['未知','30%'],['无字幕 / 生肉','0%']]},
 {id:'size',label:'体积权重',key:'candidate_score_weight_size',scale:15,core:1,
  scores:[['每集约 2GB 及以上','100%'],['按每集体积对数折算','0–100%']]},
 {id:'codec',label:'视频编码权重',key:'candidate_score_weight_codec',scale:1,
  scores:[['AV1','+0.5'],['HEVC / H.265','+0.4'],['AVC / H.264','+0.1']]},
 {id:'source',label:'来源权重',key:'candidate_score_weight_source',scale:25,core:1,
  scores:[['按下方来源优先级顺序','越靠前越高']]},
];
const WASH_PRESETS=[
 ['均衡默认','全部权重 1.0，当前选片标尺',{}],
 ['画质优先','分辨率 / 资源类型 / 杜比视界加倍',
  {resolution:2,releaseType:2,dolbyVision:2,dynamicRange:1.5,size:1.5,codec:1.5}],
 ['REMUX 收藏','资源类型与体积拉满，偏好原盘大文件',
  {releaseType:3,dolbyVision:2,size:2,resolution:1.5}],
 ['字幕优先','中字权重拉满，无字幕资源靠后',{subtitle:3}],
 ['大体积优先','体积权重拉满，偏好高码率版本',{size:3,resolution:1.5}],
 ['来源优先','来源权重加倍，按优先级顺序取优',{source:2}],
];
const WASH_SOURCES=['hdhaven','jying','radar'];
/* Stored priorities/profiles may still name removed sources;
   keep only live ones (order preserved), append any missing. */
const cleanWashPriority=v=>{const kept=String(v||'').split(',')
  .map(x=>x.trim()).filter(x=>WASH_SOURCES.includes(x));
 return [...new Set([...kept,...WASH_SOURCES])].join(',')};
const washFactory=()=>({weights:Object.fromEntries(WASH_ATTRS.map(a=>[a.id,1])),
 multi:true,priority:WASH_SOURCES.join(',')});
async function metaWeightPage(){
 const body=await shell('权重洗版',{head:false});if(!body)return;
 let entries;try{entries=await loadSettings()}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const byKey={};entries.forEach(e=>byKey[e.key]=e);
 const num=(k,d)=>{const v=parseFloat(byKey[k]&&byKey[k].value);return isNaN(v)?d:v};
 const live={weights:{},multi:parseBoolSetting('candidate_wash_multi_version',
   byKey.candidate_wash_multi_version?byKey.candidate_wash_multi_version.value:''),
  priority:cleanWashPriority(byKey.candidate_source_priority&&byKey.candidate_source_priority.value)};
 WASH_ATTRS.forEach(a=>live.weights[a.id]=Math.min(5,Math.max(0,num(a.key,a.scale)/a.scale)));
 let profiles=[];try{profiles=JSON.parse((byKey.candidate_wash_profiles||{}).value||'[]')}catch(_){profiles=[]}
 if(!Array.isArray(profiles))profiles=[];
 profiles=profiles.filter(p=>p&&p.name&&p.weights);
 let active=(byKey.candidate_wash_active||{}).value||'默认配置';
 if(active!=='默认配置'&&!profiles.some(p=>p.name===active))active='默认配置';
 let draft=JSON.parse(JSON.stringify(live));
 let view=localStorage.getItem('mw-view')==='advanced'?'advanced':'simple';
 let attrTab='resolution';
 const dirty=()=>JSON.stringify(draft)!==JSON.stringify(live);
 const put=async(k,v)=>{invalidateSettings();
  await api('/api/settings/'+encodeURIComponent(k),
   {method:'PUT',body:JSON.stringify({value:String(v)})})};
 const persistProfiles=async()=>{await put('candidate_wash_profiles',JSON.stringify(profiles))};
 const snapshot=()=>JSON.parse(JSON.stringify(draft));
 const upsertProfile=name=>{const i=profiles.findIndex(p=>p.name===name);
  const rec={name,...snapshot()};
  if(i>=0)profiles[i]=rec;else profiles.push(rec)};

 const card=el('div','card mw-card');body.append(card);
 card.innerHTML=`<div class="mw-head"><span class="mw-head-icon">${ICON.sliders}</span>
  <div><h1 class="mw-title">权重洗版</h1>
  <p class="mw-sub">配置不同媒体属性的权重和评分，优化媒体选择策略</p></div></div>`;
 const cfgRow=el('div','mw-cfg-row');
 const sel=el('select','mw-select');sel.setAttribute('aria-label','选择配置方案');
 const renameBtn=el('button','mw-rename','✎');renameBtn.type='button';
 renameBtn.title='编辑配置名称';renameBtn.setAttribute('aria-label','编辑配置名称');
 const dirtyBadge=el('span','badge badge-warn','未保存');dirtyBadge.hidden=true;
 cfgRow.append(sel,renameBtn,dirtyBadge);card.append(cfgRow);
 const refreshSel=()=>{sel.innerHTML='';
  ['默认配置',...profiles.map(p=>p.name).filter(n=>n!=='默认配置')]
   .forEach(n=>{const o=el('option','',esc(n));o.value=n;sel.append(o)});
  sel.value=active;dirtyBadge.hidden=!dirty();
  delBtn.disabled=active==='默认配置'};
 sel.onchange=()=>{const name=sel.value;
  if(name===active)return;
  active=name;
  const p=profiles.find(x=>x.name===name);
  draft=p?JSON.parse(JSON.stringify({weights:{...washFactory().weights,...p.weights},
    multi:p.multi!==false,priority:cleanWashPriority(p.priority)}))
   :washFactory();
  render();toast('已载入「'+name+'」，点保存配置生效')};
 renameBtn.onclick=async()=>{const name=(await promptModal('配置名称',active)||'').trim();
  if(!name||name===active)return;
  if(name.length<2){toastError('配置名称至少需要2个字符');return}
  if(name==='默认配置'||profiles.some(p=>p.name===name)){toastError('配置名称已存在，请使用其他名称');return}
  const old=active;active=name;upsertProfile(name);
  profiles=profiles.filter(p=>p.name!==old);
  try{await persistProfiles();await put('candidate_wash_active',active);
   toast('配置名称已更新')}catch(e){toastError(e.message)}
  render()};

 const grid=el('div','mw-btn-grid');card.append(grid);
 const menuBtn=(label,items,cls)=>{const wrap=el('div','mw-menu-wrap');
  const b=el('button','btn mw-btn'+(cls?' '+cls:''),label);b.type='button';
  const menu=el('div','mw-menu');menu.hidden=true;
  items.forEach(([text,fn,danger])=>{const it=el('button','mw-menu-item'+(danger?' is-danger':''),esc(text));
   it.type='button';it.onclick=()=>{menu.hidden=true;fn()};menu.append(it)});
  b.onclick=e=>{e.stopPropagation();
   document.querySelectorAll('.mw-menu').forEach(m=>{if(m!==menu)m.hidden=true});
   menu.hidden=!menu.hidden};
  menu.onclick=e=>e.stopPropagation();
  wrap.append(b,menu);return wrap};
 document.addEventListener('click',()=>document.querySelectorAll('.mw-menu')
  .forEach(m=>m.hidden=true));
 const plainBtn=(label,fn,cls)=>{const b=el('button','btn mw-btn'+(cls?' '+cls:''),label);
  b.type='button';b.onclick=async()=>{if(b.disabled)return;b.disabled=true;
   try{await fn()}catch(e){toastError(e.message)}finally{b.disabled=false;refreshSel()}};
  return b};
 const loadPreset=([name,,weights])=>{draft={...washFactory(),
   weights:{...washFactory().weights,...weights}};
  render();toast('已载入预设「'+name+'」，可微调后点击保存配置')};
 const newProfile=async(blank)=>{const name=(await promptModal('配置名称',
   blank?'':active+'-copy')||'').trim();
  if(!name)return;
  if(name.length<2){toastError('配置名称至少需要2个字符');return}
  if(name==='默认配置'||profiles.some(p=>p.name===name)){toastError('配置名称已存在，请使用其他名称');return}
  if(blank)draft=washFactory();
  active=name;upsertProfile(name);
  try{await persistProfiles();toast('已创建配置「'+name+'」，点保存配置生效')}
  catch(e){toastError(e.message)}
  render()};
 const save=async()=>{for(const a of WASH_ATTRS)
   await put(a.key,+(draft.weights[a.id]*a.scale).toFixed(2));
  await put('candidate_wash_multi_version',draft.multi?'1':'0');
  draft.priority=cleanWashPriority(draft.priority);
  await put('candidate_source_priority',draft.priority);
  upsertProfile(active);await persistProfiles();
  await put('candidate_wash_active',active);
  Object.assign(live,JSON.parse(JSON.stringify(draft)));
  toast('配置保存成功');render()};
 const delBtn=plainBtn('删除配置',async()=>{
   if(active==='默认配置')return;
   if(!await confirmModal('确定要删除配置「'+active+'」？删除后配置将永久丢失，此操作无法撤销。',
     {title:'删除配置确认',okLabel:'确认删除',danger:true}))return;
   profiles=profiles.filter(p=>p.name!==active);
   const gone=active;active='默认配置';
   const p=profiles.find(x=>x.name==='默认配置');
   draft=p?JSON.parse(JSON.stringify({...p,priority:cleanWashPriority(p.priority)})):washFactory();
   await persistProfiles();await put('candidate_wash_active',active);
   toast('已删除「'+gone+'」');render()},'mw-btn-danger');
 const exportJSON=()=>JSON.stringify({name:active,...snapshot()},null,2);
 const importJSON=async text=>{let obj;try{obj=JSON.parse(text)}catch(_){
   toastError('解析失败，请检查格式是否正确');return}
  if(!obj||typeof obj!=='object'||!obj.weights){toastError('格式不正确或缺少必要字段，请确保是完整的权重洗版配置');return}
  let name=String(obj.name||'导入的配置').trim()||'导入的配置';
  if(name==='默认配置'||profiles.some(p=>p.name===name))name=name+'-导入';
  const f=washFactory();
  draft={weights:{...f.weights},multi:obj.multi!==false,
   priority:cleanWashPriority(obj.priority)};
  WASH_ATTRS.forEach(a=>{const v=parseFloat(obj.weights[a.id]);
   if(!isNaN(v))draft.weights[a.id]=Math.min(5,Math.max(0,v))});
  active=name;upsertProfile(name);
  await persistProfiles();toast('导入成功，已创建新配置「'+name+'」，点保存配置生效');
  render()};
 const fileInput=el('input');fileInput.type='file';fileInput.accept='.json,application/json';
 fileInput.hidden=true;card.append(fileInput);
 fileInput.onchange=async()=>{const f=fileInput.files[0];if(!f)return;
  importJSON(await f.text());fileInput.value=''};
 const statsCard=el('div','mw-core');statsCard.hidden=true;
 const showStats=()=>{statsCard.hidden=false;statsCard.innerHTML='<h3 class="mw-core-title">权重分布统计</h3>';
  const total=WASH_ATTRS.reduce((s,a)=>s+draft.weights[a.id],0);
  WASH_ATTRS.forEach(a=>{const v=draft.weights[a.id];
   const pct=total?Math.round(v/total*100):0;
   const row=el('div','mw-stat-row',
    `<span>${esc(a.label)}</span><span class="mw-stat-bar"><i style="width:${pct}%"></i></span><strong>${v.toFixed(1)} · ${pct}%</strong>`);
   statsCard.append(row)});
  statsCard.append(el('p','muted small','总权重 '+total.toFixed(1)+'（滑杆值合计，仅作分布参考）'));
  statsCard.scrollIntoView({behavior:'smooth',block:'nearest'})};
 grid.append(
  menuBtn('✦ 从官方预设创建',WASH_PRESETS.map(p=>[p[0]+' — '+p[1],()=>loadPreset(p)])),
  menuBtn('+ 新建配置 ⌄',[['新建空白配置',()=>newProfile(true)],
   ['复制配置',()=>newProfile(false)]]),
  plainBtn('保存配置',save,'mw-btn-primary'),
  menuBtn('↻ 重置配置 ⌄',[
   ['重置所有配置',()=>{draft=washFactory();render();toast('已重置为默认，点保存配置生效')}],
   ['重置当前属性的配置',()=>{if(view==='advanced')draft.weights[attrTab]=1;
     else WASH_ATTRS.filter(a=>a.core).forEach(a=>draft.weights[a.id]=1);
     render();toast('已重置，点保存配置生效')}],
   ['权重清零',()=>{WASH_ATTRS.forEach(a=>draft.weights[a.id]=0);
     render();toast('所有权重已清0，点保存配置生效')}]]),
  delBtn,
  menuBtn('⚒ 快捷工具 ⌄',[
   ['统计图表',showStats],
   ['权重测试',()=>testCard.scrollIntoView({behavior:'smooth'})]]),
  menuBtn('⇪ 导入/导出 ⌄',[
   ['复制到剪贴板',async()=>{try{await navigator.clipboard.writeText(exportJSON());
     toast('已复制到剪贴板')}catch(_){toastError('复制失败')}}],
   ['下载为 JSON 文件',()=>{const a=document.createElement('a');
     a.href=URL.createObjectURL(new Blob([exportJSON()],{type:'application/json'}));
     a.download='tesea-wash-'+active+'.json';a.click();
     setTimeout(()=>URL.revokeObjectURL(a.href),2000);toast('已下载 JSON 文件')}],
   ['从文件导入',()=>fileInput.click()],
   ['粘贴 JSON 导入',async()=>{const t=await promptModal('粘贴完整 JSON 配置');
     if(t)importJSON(t)}]]));

 const viewSeg=el('div','mw-view-seg');card.append(viewSeg);
 const coreCard=el('div','mw-core');card.append(coreCard,statsCard);
 const sliderRow=a=>{const row=el('div','mw-slider-row');
  const head=el('div','mw-slider-head',
   `<span>${esc(a.label)}</span><strong>${draft.weights[a.id].toFixed(1)}</strong>`);
  const input=el('input','mw-slider');input.type='range';
  input.min='0';input.max='5';input.step='0.1';input.value=draft.weights[a.id];
  input.setAttribute('aria-label',a.label);
  const paint=()=>input.style.setProperty('--p',(input.value/5*100)+'%');
  paint();
  input.oninput=()=>{draft.weights[a.id]=parseFloat(input.value);
   head.querySelector('strong').textContent=draft.weights[a.id].toFixed(1);
   paint();dirtyBadge.hidden=!dirty()};
  row.append(head,input);return row};
 function render(){
  refreshSel();
  viewSeg.innerHTML='';
  [['simple','▦ 精简视图'],['advanced','▥ 高级视图']].forEach(([v,label])=>{
   const b=el('button','mw-view-btn'+(view===v?' is-active':''),label);b.type='button';
   b.onclick=()=>{view=v;localStorage.setItem('mw-view',v);render()};
   viewSeg.append(b)});
  coreCard.innerHTML='';
  if(view==='simple'){
   const head=el('div','mw-core-head');
   head.append(el('h3','mw-core-title','核心洗版参数速调'));
   const sw=el('label','mw-switch');
   const cb=el('input');cb.type='checkbox';cb.checked=draft.multi;
   cb.onchange=()=>{draft.multi=cb.checked;dirtyBadge.hidden=!dirty()};
   sw.style.cssText='display:flex;align-items:center;justify-content:space-between;gap:14px;margin-left:auto';
   sw.append(el('span','','启用多版本共存'),cb,el('span','mw-switch-track'));
   head.append(sw);coreCard.append(head);
   WASH_ATTRS.filter(a=>a.core).forEach(a=>coreCard.append(sliderRow(a)));
  }else{
   const tabsRow=el('div','mw-attr-tabs');
   WASH_ATTRS.forEach(a=>{const b=el('button','mw-attr-tab'+(attrTab===a.id?' is-active':''),
     esc(a.label.replace(/权重$/,'')));b.type='button';
    b.onclick=()=>{attrTab=a.id;render()};tabsRow.append(b)});
   coreCard.append(tabsRow);
   const a=WASH_ATTRS.find(x=>x.id===attrTab);
   coreCard.append(el('p','muted small','配置该类别的权重和属性评分；权重影响该类别在总评分中的占比，1.0 为当前标尺。'));
   coreCard.append(sliderRow(a));
   const table=el('div','mw-score-table');
   a.scores.forEach(([k,v])=>table.append(el('div','mw-score-row',
    `<span>${esc(k)}</span><strong>${esc(v)}</strong>`)));
   coreCard.append(table);
   if(a.id==='source'){const row=el('div','mw-priority-row');
    row.append(el('label','','来源优先级（逗号分隔，越靠前越优先）'));
    const input=el('input');input.value=draft.priority;
    input.oninput=()=>{draft.priority=input.value.trim();dirtyBadge.hidden=!dirty()};
    row.append(input);coreCard.append(row)}
   const swRow=el('div','mw-core-head');
   swRow.append(el('h3','mw-core-title','版本控制'));
   const sw=el('label','mw-switch');
   const cb=el('input');cb.type='checkbox';cb.checked=draft.multi;
   cb.onchange=()=>{draft.multi=cb.checked;dirtyBadge.hidden=!dirty()};
   sw.style.cssText='display:flex;align-items:center;justify-content:space-between;gap:14px;margin-left:auto';
   sw.append(el('span','','启用多版本共存'),cb,el('span','mw-switch-track'));
   swRow.append(sw);coreCard.append(swRow);
   coreCard.append(el('p','muted small',
    '开启后候选可覆盖已入库集数做版本升级；关闭后主要重复覆盖已入库集数的候选会被扣分，优先补缺集。'));
  }
 }
 const testCard=sectionCard('权重测试');body.append(testCard);
 testCard.innerHTML+='<div class="toolbar" style="margin:0"><input id="title" placeholder="粘贴候选标题试算" style="flex:1;min-width:180px"><button class="btn btn-primary" id="go">试算</button></div><div class="list" id="out" style="margin-top:10px"></div>';
 testCard.querySelector('#go').onclick=()=>{
  const t=testCard.querySelector('#title').value.toLowerCase();
  const w=id=>draft.weights[id];
  const res=/2160|4k|uhd/.test(t)?1:/1080/.test(t)?0.75:/720/.test(t)?0.5:0;
  const sub=/无字幕|生肉|raw/.test(t)?0:/中字|中文|国语|双语|简中|繁中|中英/.test(t)?1:/字幕|外挂|内封|内嵌/.test(t)?0.7:0.3;
  const tier=(/dolby vision|dovi|杜比视界/.test(t)?2*w('dolbyVision')
     :/hdr10\+|hdr10plus/.test(t)?1.7*w('dynamicRange')
     :/hdr/.test(t)?1.4*w('dynamicRange'):0)
   +(/remux/.test(t)?1.5:/bluray|blu-ray|bdrip/.test(t)?1.2:/web-dl|webdl/.test(t)?1:/webrip/.test(t)?0.6:/hdtv/.test(t)?0.3:0)*w('releaseType')+(/hdcam|枪版/.test(t)?-3:0)
   +(/av1/.test(t)?0.5:/hevc|h265|x265/.test(t)?0.4:/avc|h264|x264/.test(t)?0.1:0)*w('codec');
  const score=res*4*w('resolution')+sub*2*w('subtitle')+tier;
  const out=testCard.querySelector('#out');out.innerHTML='';
  out.append(recCard('试算分 '+score.toFixed(2),
   `<span>分辨率 ${(res*100).toFixed(0)}% · 字幕 ${(sub*100).toFixed(0)}% · 标尺 ${tier>=0?'+':''}${tier.toFixed(1)}（按当前滑杆，未保存也生效于试算）</span>`))};
 render();
}
/* 归档配置（C1:8220 叫归档配置，8320 叫通用设置）：搜索
   设置字段真接线（分词 AND/相似度阈值
   archive_confidence_threshold/TMDB 持久化缓存/规则 Cron），
   编辑入口 2026-12-26 B1 收进设置中心「归档配置」组，
   本页只留页签 + 快捷跳锚点。路由 /archive-settings 不变。 */
async function archiveSettingsPage(){
 const body=await shell('归档配置',{head:false});if(!body)return;
 const tabs=el('nav','cal-tabs');
 [['识别测试','/recognize'],['搜索设置',''],['历史记录','/records?kind=archive']]
 .forEach(([label,href])=>{
  if(!href){const sp=el('span','cal-tab is-active',esc(label));tabs.append(sp)}
  else{const a=el('a','cal-tab',esc(label));a.href=href;tabs.append(a)}});
 body.append(tabs);
 /* B1 设置中心：搜索设置（分词/相似度/阈值/TMDB 持久化/
    缓存/Cron）只在 8220 设置页「归档配置」组编辑，功能页
    只留快捷跳锚点（一个编辑入口）。 */
 const card=el('div','card gc-card');body.append(card);
 card.append(el('h2','gc-title',ICON.recognize+' 搜索设置'));
 card.append(el('p','muted','分词搜索、相似度匹配与阈值、TMDB 信息持久化、缓存有效期与规则 Cron 已收进设置中心「归档配置」组统一编辑。'));
 const row=el('div','btn-row');
 const go=el('a','btn btn-primary','打开设置 · 归档配置组');
 go.href='/settings#settings-group-general-config';
 row.append(go);card.append(row);
}
const fmtFileSize=n=>{if(!n)return '—';const u=['B','KB','MB','GB','TB'];let i=0;
 while(n>=1024&&i<u.length-1){n/=1024;i++}return n.toFixed(i?1:0)+' '+u[i]};
async function filesPage(){
 const body=await shell('文件管理');if(!body)return;
 let cur=qs.get('path')||'',sortBy='name';
 const bar=el('div','toolbar');
 bar.innerHTML=`<button class="btn" id="up">返回上级</button><button class="btn" id="home">主目录</button>
  <input type="search" id="q" placeholder="搜索文件" style="flex:1;min-width:120px">
  <select id="sort"><option value="name">按名称排序</option><option value="size">按大小排序</option>
  <option value="time">按时间排序</option><option value="type">按类型排序</option></select>
  <button class="btn" id="mkdir">新建文件夹</button><button class="btn" id="refresh">刷新</button>`;
 body.append(bar);
 const pathCard=el('div','card');body.append(pathCard);
 const list=el('div','list');body.append(list);
 let parent='';
 const load=async()=>{list.innerHTML=loadingState();
  let d;try{d=await api('/api/files?path='+encodeURIComponent(cur)+
    '&q='+encodeURIComponent(bar.querySelector('#q').value.trim()))}
  catch(e){list.innerHTML='';list.append(errorState(e.message,load));return}
  cur=d.path||'';parent=d.parent||'';
  pathCard.innerHTML=`<div class="muted small">${esc(cur||'媒体库根目录')}</div>`;
  bar.querySelector('#up').disabled=!cur;
  bar.querySelector('#mkdir').disabled=!cur;
  let rows=[...(d.entries||[])];
  rows.sort((a,b)=>sortBy==='size'?(b.size||0)-(a.size||0)
   :sortBy==='time'?String(b.mod_time).localeCompare(String(a.mod_time))
   :sortBy==='type'?String(a.ext||'').localeCompare(String(b.ext||''))||a.name.localeCompare(b.name)
   :(a.is_dir===b.is_dir?a.name.localeCompare(b.name):a.is_dir?-1:1));
  list.innerHTML='';
  rows.forEach(e=>{const ops=[];
   if(e.is_dir)ops.push(opBtn('打开',()=>{cur=e.path;load()},'btn-primary'));
   ops.push(opBtn('复制路径',async()=>{await navigator.clipboard.writeText(e.path);toast('路径已复制')}));
   if(cur){
    const moveCopy=op=>async()=>{
     const dest=(await promptModal(
       (op==='move'?'移动到目标目录':'复制到目标目录')+'（库根内路径）',cur)||'').trim();
     if(!dest)return;
     try{await api('/api/files/'+op,{method:'POST',
       body:JSON.stringify({path:e.path,dest,target:dest,destination:dest,target_dir:dest})});
      toast(op==='move'?'已移动':'已复制');load()}
     catch(err){toastError(err.message)}};
    ops.push(opBtn('移动',moveCopy('move')),opBtn('复制',moveCopy('copy')));
    ops.push(opBtn('重命名',async()=>{const name=await promptModal('新名称',e.name);
     if(!name||name===e.name)return;
     await api('/api/files/rename',{method:'POST',body:JSON.stringify({path:e.path,name})});
     toast('已重命名');load()}));
    ops.push(opBtn('删除',async()=>{
     if(!await confirmModal(`删除「${e.name}」？${e.is_dir?'目录内文件一并删除。':''}此操作不可恢复。`))return;
     await api('/api/files/delete',{method:'POST',body:JSON.stringify({path:e.path})});
     toast('已删除');load()},'btn-danger'))}
   list.append(recCard(e.name,
    `<span>${e.is_dir?'文件夹':esc((e.ext||'文件').toUpperCase())+' · '+fmtFileSize(e.size)}</span><span>${fmtTime(e.mod_time)}</span>`,
    ops,e.path))});
  if(!rows.length)list.innerHTML=emptyState('当前目录为空',true)};
 bar.querySelector('#up').onclick=()=>{cur=parent;load()};
 bar.querySelector('#home').onclick=()=>{cur='';load()};
 bar.querySelector('#refresh').onclick=load;
 bar.querySelector('#sort').onchange=e=>{sortBy=e.target.value;load()};
 let deb;bar.querySelector('#q').addEventListener('input',()=>{clearTimeout(deb);deb=setTimeout(load,300)});
 bar.querySelector('#mkdir').onclick=async()=>{const name=await promptModal('文件夹名称');if(!name)return;
  try{await api('/api/files/mkdir',{method:'POST',body:JSON.stringify({path:cur,name})});
   toast('已创建');load()}catch(e){toastError(e.message)}};
 load();
}
