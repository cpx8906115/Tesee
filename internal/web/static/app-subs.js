'use strict';
/* Tesea Web UI — 订阅/PT/签到页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- subs ---------- */
async function subsPage(){
 const tab=qs.get('tab')||'subs';
 const titles={subs:'追更订阅',rules:'订阅规则',scan:'全库缺集扫描',radar:'频道雷达',settings:'追更设置'};
 const body=await shell(titles[tab]||'追更订阅');if(!body)return;
 subnav(body,SUBS_TABS,tab);
 if(tab==='rules'){const c=sectionCard('订阅规则');
  const l=el('div','list');
  [['年份硬否决','候选年份与订阅不一致直接淘汰'],['季号硬否决','季号不一致直接淘汰'],
   ['续作序号硬否决','续作序号（含中文/罗马数字）不一致直接淘汰'],
   ['评分','相似度 · 覆盖集数 · 来源权重 · 积分惩罚'],['退避','失败 30 分钟起指数退避，上限 24 小时']]
   .forEach(([t,m])=>l.append(recCard(t,`<span>${esc(m)}</span>`)));
  c.append(l);body.append(c);
  return}
 if(tab==='scan'){const bar=el('div','toolbar');
  bar.innerHTML='<button class="btn btn-primary" id="refresh">刷新 TMDB 总集数</button><button class="btn" id="subscribe">订阅补全缺集</button><button class="btn" id="subscribe-whole">整季未入库也订</button><button class="btn" id="only">只看缺集</button><button class="btn" id="all">显示全部异常</button>';
  body.append(bar);
  const sum=el('div','card');body.append(sum);
  const list=el('div','list');body.append(list);
  let onlyMissing=true,rows=[];
  const epList=a=>{if(!a||!a.length)return'';const out=[];let s=a[0],p=a[0];
   for(let i=1;i<=a.length;i++){if(a[i]===p+1){p=a[i];continue}
    out.push(s===p?'E'+s:'E'+s+'–E'+p);s=p=a[i]}return out.join('、')};
  const render=()=>{list.innerHTML='';let shown=0;
   rows.forEach(r=>{if(onlyMissing&&r.kind!=='missing')return;shown++;
    const kind=r.kind==='missing'?'缺集':r.kind==='anomaly'?'集号异常':'总集数未知';
    list.append(recCard(`${r.title} S${r.season}`,
     `<span>${kind} · 入库 ${r.have_count}/${r.total||'?'} 集${r.missing_count?' · 缺 '+r.missing_count+' 集':''}${r.missing&&r.missing.length?'（'+epList(r.missing)+'）':''}</span><span>${esc(r.status||'')}${r.subscribed?' · 已订阅补全':''}${r.reason?' · '+esc(r.reason):''}</span>`))});
   if(!shown)list.innerHTML=emptyState(onlyMissing?'无缺集剧集':'暂无异常',true)};
  const loadScan=async()=>{list.innerHTML=emptyState('扫描中…',true);
   const d=await api('/api/subs/gaps').catch(e=>({summary:{},rows:[],error:e.message}));
   const s=d.summary||{};rows=d.rows||[];
   sum.innerHTML=`<span>剧集 ${s.series||0} 部 · ${s.seasons||0} 季 · 完整 ${s.complete_seasons||0} 季 · 缺集 ${s.missing_seasons||0} 季/${s.missing_episodes||0} 集（已订阅 ${s.subscribed||0} 季，可自动补全 ${s.eligible_seasons||0} 季/${s.eligible_episodes||0} 集，整季未入库 ${s.whole_season_seasons||0} 季/${s.whole_season_episodes||0} 集，低覆盖残片 ${s.low_coverage_seasons||0} 季不自动订）· 集号异常 ${s.anomaly_seasons||0} 季 · 总集数待刷新 ${s.stale_series||0} 部</span>`;
   render()};
  bar.querySelector('#refresh').onclick=async ev=>{const btn=ev.currentTarget;btn.disabled=true;
   try{for(;;){const r=await api('/api/subs/gaps/refresh',{method:'POST',body:JSON.stringify({limit:200})});
     toast(`已刷新 ${r.fetched} 部，剩余 ${r.remaining} 部`);
     if(!r.remaining||!r.fetched)break}
    await loadScan()}catch(e){toastError(e.message)}finally{btn.disabled=false}};
  const doSubscribe=async(ev,whole)=>{const btn=ev.currentTarget;
   if(whole&&!confirm('整季未入库的季也全部订阅补全？将分批检查（20季/12小时，排在现有队列后），解锁仍走门控，低覆盖残片不订。'))return;
   btn.disabled=true;
   try{const r=await api('/api/subs/gaps/subscribe',{method:'POST',body:JSON.stringify({include_whole_season:!!whole})});
    toast(`已新建 ${r.created} 个补全订阅（分批检查，解锁走门控）`);await loadScan()}
   catch(e){toastError(e.message)}finally{btn.disabled=false}};
  bar.querySelector('#subscribe').onclick=ev=>doSubscribe(ev,false);
  bar.querySelector('#subscribe-whole').onclick=ev=>doSubscribe(ev,true);
  bar.querySelector('#only').onclick=()=>{onlyMissing=true;render()};
  bar.querySelector('#all').onclick=()=>{onlyMissing=false;render()};
  loadScan();return}
 if(tab==='radar'){const add=sectionCard('添加频道');
  add.innerHTML+='<div class="toolbar" style="margin:0"><input id="ch" placeholder="TG 频道名（需公开预览 t.me/s/）" style="flex:1;min-width:180px"><button class="btn btn-primary" id="add">添加</button><button class="btn" id="scan">立即扫描</button></div>';
  body.append(add);
  const c=sectionCard('频道列表');const list=el('div','list');c.append(list);body.append(c);
  const loadRadar=async()=>{const d=await api('/api/radar').catch(()=>({channels:[]}));
   list.innerHTML='';
   (d.channels||[]).forEach(ch=>list.append(recCard(ch.label&&ch.label!==ch.name?`${ch.label}（@${ch.name}）`:'@'+ch.name,
    `${statusTag(ch.status)}${ch.reason?`<span>${esc(ch.reason)}</span>`:''}<span>上次 ${fmtTime(ch.checked_at)} · 新帖 ${ch.last_posts||0} · 最新帖 ${ch.last_id||0}</span>`,
    [opBtn('删除',async()=>{if(!confirm('删除频道 @'+ch.name+'？'))return;
      try{await api('/api/radar/channels/'+encodeURIComponent(ch.name),{method:'DELETE'});loadRadar()}
      catch(e){toastError(e.message)}},'btn-danger')])));
   if(!(d.channels||[]).length)list.innerHTML=emptyState('暂无频道（radar_channels=[]，雷达未运行）',true)};
  add.querySelector('#add').onclick=async()=>{const name=add.querySelector('#ch').value.trim();
   if(!name){toast('请输入频道名');return}
   try{await api('/api/radar/channels',{method:'POST',body:JSON.stringify({name})});
    add.querySelector('#ch').value='';toast('已添加，点立即扫描验证公开预览');loadRadar()}
   catch(e){toastError(e.message)}};
  add.querySelector('#scan').onclick=async ev=>{const btn=ev.currentTarget;btn.disabled=true;
   try{const r=await api('/api/radar/run',{method:'POST'});
    if(r.note)toast(r.note);
    else toast(`雷达扫描完成：新帖 ${r.posts||0} · 命中订阅 ${r.matched||0} · 候选 ${r.candidates||0} · 未匹配 ${r.unmatched||0}`+
     ((r.errors||[]).length?' · '+r.errors.join('；'):''));
    loadRadar()}catch(e){toastError(e.message)}finally{btn.disabled=false}};
  loadRadar();return}
 if(tab==='settings'){const entries=await loadSettings();
  const byKey={};entries.forEach(e=>byKey[e.key]=e);
  const sections=[['解锁门控',['auto_unlock','unlock_daily_max','unlock_max_per_run',
    'unlock_max_points_per_item','unlock_min_balance_reserve']],
   ['每日简报',['tg_notify_daily_briefing','daily_briefing_time']],
   ['调度与签到',['subs_poll_interval_sec','radar_poll_interval_sec','checkin_enabled',
    'p115_checkin_enabled','re0_checkin_enabled','checkin_time','pt_checkin_time']],
   ['转存目标目录',['guangya_target_dir','p115_target_dir','p123_target_dir']],
   ['候选评分（同集多候选按评分取优）',['candidate_score_weight_resolution',
    'candidate_score_weight_subtitle','candidate_score_weight_size','candidate_score_weight_source',
    'candidate_source_priority']]];
  for(const[name,keys]of sections){const c=sectionCard(name);
   keys.forEach(k=>c.append(settingRow(k,byKey[k])));
   const sr=el('div','btn-row');
   sr.append(opBtn('保存'+name+'设置',()=>saveSettingsIn(c).catch(e=>toastError(e.message)),'btn-primary'));
   c.append(sr);body.append(c)}
  return}
 const search=el('div','card');
 search.innerHTML=`<div class="toolbar" style="margin:0"><input type="search" id="q" placeholder="TMDB 搜索添加" style="flex:1">
  <select id="mt"><option value="tv">剧集</option><option value="movie">电影</option></select>
  <button class="btn btn-primary" id="go">搜索</button><button class="btn" id="run">立即检查</button></div><div class="list" id="hits" style="margin-top:10px"></div>`;
 body.append(search);
 search.querySelector('#run').onclick=async()=>{try{await api('/api/subs/run',{method:'POST'});toast('检查完成');load()}
  catch(e){toastError(e.message)}};
 search.querySelector('#go').onclick=async()=>{
  const hits=search.querySelector('#hits');hits.innerHTML=emptyState('搜索中…',true);
  try{const rs=await api(`/api/subs/search?q=${encodeURIComponent(search.querySelector('#q').value)}&media_type=${search.querySelector('#mt').value}`);
   hits.innerHTML='';
   rs.forEach(r=>hits.append(recCard(r.title||r.name||'',
    `<span>${r.year||''} · TMDB ${r.tmdb_id||r.id||''}</span>`,
    [opBtn('订阅',async()=>{try{await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(r)});
      toast('已订阅');load()}catch(e){toastError(e.message)}},'btn-primary')])));
   if(!rs.length)hits.innerHTML=emptyState('无结果',true);
  }catch(e){hits.innerHTML=emptyState(e.message,true)}};
 const list=el('div','list');body.append(list);
 const load=async()=>{const subs=await api('/api/subs').catch(()=>[]);list.innerHTML='';
  for(const s of subs){
   list.append(recCard(s.title,
    `${statusTag(s.status)}<span>${s.media_type==='tv'?`S${s.season} · 共 ${s.total_episodes||'?'} 集`:'电影'} · ${s.year||''}</span><span>下次 ${fmtTime(s.next_check_at)}</span>`,[
    opBtn(s.status==='paused'?'恢复':'暂停',async()=>{
     await api(`/api/subs/${s.id}/status`,{method:'POST',
      body:JSON.stringify({status:s.status==='paused'?'following':'paused'})});load()}),
    opBtn('立即检查',async()=>{try{const r=await api(`/api/subs/${s.id}/check`,{method:'POST'});
      toast(`检查完成 · 连续失败 ${r.fail_streak||0} · 下次 ${fmtTime(r.next_check_at)}`);load()}
     catch(e){toastError(e.message)}}),
    opBtn('删除',async()=>{if(!confirm('删除订阅？'))return;
     await api('/api/subs/'+s.id,{method:'DELETE'});load()},'btn-danger')]))}
  if(!subs.length)list.innerHTML=emptyState('暂无订阅')};
 load();
}

/* ---------- PT ---------- */
async function ptPage(){
 const tab=qs.get('tab')||'search';
 const body=await shell({search:'PT 搜索',subs:'PT 订阅',settings:'PT 站点设置'}[tab]||'PT 搜索');if(!body)return;
 subnav(body,PT_TABS,tab);
 const search=el('div','card');search.innerHTML='<h2>站点搜索</h2>';
 const searchBar=el('div');search.append(searchBar);
 searchBar.innerHTML=`<div class="toolbar" style="margin:0"><input type="search" id="q" placeholder="搜索种子" style="flex:1">
  <button class="btn btn-primary" id="go">搜索</button></div><div class="list" id="hits" style="margin-top:10px"></div>`;
 if(tab==='search')body.append(search);
 search.querySelector('#go').onclick=async()=>{
  const hits=search.querySelector('#hits');hits.innerHTML='';
  const q=encodeURIComponent(search.querySelector('#q').value);
  try{const r=await fetch('/api/pt/search/stream?q='+q);
   if(!r.ok)throw new Error('HTTP '+r.status);
   const reader=r.body.getReader(),dec=new TextDecoder();let buf='';
   const render=t=>hits.append(recCard(t.title,
    `<span>${esc(t.site_name)} · ${fmtSize(t.size_bytes)} · 做种 ${t.seeders}</span>${t.free?'<span class="tag ok">免费</span>':''}<span>${fmtTime(t.added_at)}</span>`,
    [opBtn('推送 qB',async()=>{try{await api('/api/pt/push',{method:'POST',
      body:JSON.stringify({site_id:t.site_id,torrent_id:t.id,download_url:t.download_url,title:t.title})});
      toast('已推送')}catch(e){toastError(e.message)}})]));
   for(;;){const{done,value}=await reader.read();if(done)break;
    buf+=dec.decode(value,{stream:true});
    let i;while((i=buf.indexOf('\n'))>=0){const line=buf.slice(0,i);buf=buf.slice(i+1);
     if(!line.trim())continue;try{const d=JSON.parse(line);
      (d.torrents||d.results||[]).forEach(render)}catch(e){}}}
   if(!hits.children.length)hits.innerHTML=emptyState('无结果',true);
  }catch(e){hits.innerHTML=emptyState(e.message,true)}};
 const sitesCard=el('div','card');sitesCard.innerHTML='<h2>站点</h2>';if(tab==='settings')body.append(sitesCard);
 const sites=await api('/api/pt/sites').catch(()=>[]);
 const sl=el('div','list');
 sites.forEach(s=>sl.append(recCard(s.name,
  `<span>${s.enabled?'启用':'停用'} · cookie ${s.has_cookie?'已设':'未设'}</span>`,[
  opBtn('删除',async()=>{if(!confirm('删除站点？'))return;
   await api('/api/pt/sites/'+s.id,{method:'DELETE'});location.reload()},'btn-danger')],
  s.base_url)));
 if(!sites.length)sl.innerHTML=emptyState('暂无站点',true);
 sitesCard.append(sl);
 const form=el('div','toolbar');form.style.marginTop='10px';
 form.innerHTML=`<input id="n" placeholder="名称"><input id="u" placeholder="地址" style="flex:1;min-width:140px">
  <input id="c" placeholder="cookie" type="password" style="flex:1;min-width:140px"><button class="btn btn-primary">添加</button>`;
 form.querySelector('button').onclick=async()=>{try{
  await api('/api/pt/sites',{method:'POST',body:JSON.stringify({
   name:form.querySelector('#n').value,base_url:form.querySelector('#u').value,
   cookie:form.querySelector('#c').value})});location.reload()}catch(e){toastError(e.message)}};
 sitesCard.append(form);
 const subsCard=el('div','card');subsCard.innerHTML='<h2>新建 PT 订阅</h2><div class="toolbar" style="margin:0"><input id="pt-title" placeholder="标题" style="flex:1;min-width:160px"><button class="btn btn-primary" id="pt-add">添加订阅</button><button class="btn" id="pt-poll">立即轮询全部</button></div><h2 style="margin-top:14px">订阅列表</h2>';
 if(tab==='subs')body.append(subsCard);
 subsCard.querySelector('#pt-add').onclick=async()=>{try{
  await api('/api/pt/subs',{method:'POST',body:JSON.stringify({title:subsCard.querySelector('#pt-title').value})});
  toast('已添加');location.reload()}catch(e){toastError(e.message)}};
 subsCard.querySelector('#pt-poll').onclick=async()=>{try{
  await api('/api/pt/subs/run',{method:'POST'});toast('轮询完成')}catch(e){toastError(e.message)}};
 const psubs=await api('/api/pt/subs').catch(()=>[]);
 const pl=el('div','list');
 psubs.forEach(s=>pl.append(recCard(s.title||'',
  `${statusTag(s.status)}<span>S${s.season||0} · 共 ${s.total_episodes||'?'} 集</span><span>下次 ${fmtTime(s.next_check_at)}</span>`)));
 if(!psubs.length)pl.innerHTML=emptyState('暂无 PT 订阅',true);
 subsCard.append(pl);
}

/* ---------- checkin ---------- */
async function checkinPage(){
 const body=await shell('签到状态');if(!body)return;
 const head=sectionCard('今日');
 const times=await loadSettings();
 const byKey={};(times||[]).forEach(e=>byKey[e.key]=e);
 head.append(settingRow('checkin_time',byKey.checkin_time));
 head.append(settingRow('pt_checkin_time',byKey.pt_checkin_time));
 const saveTimes=el('div','btn-row');saveTimes.append(opBtn('保存',()=>saveSettingsIn(head).catch(e=>toastError(e.message)),'btn-primary'));head.append(saveTimes);
 const runRow=el('div','btn-row');
 const runCheckin=async scope=>{try{const r=await api('/api/checkin/run',{method:'POST',body:JSON.stringify({scope})});
   toast(r.message||'签到完成');setTimeout(()=>location.reload(),600)}catch(e){toastError(e.message)}};
 runRow.append(opBtn('立即签到',()=>runCheckin('cloud'),'btn-primary'),
  opBtn('全部签到',()=>runCheckin('all')));
 head.append(runRow);body.append(head);
 const recs=await api('/api/checkin/records').catch(()=>[]);
 const list=el('div','list');body.append(list);
 (recs||[]).forEach(r=>{const src=r.Source||r.source,ok=r.Success??r.success;
  list.append(recCard(src,`${statusTag(ok?'ok':'failed')}<span>${esc(r.Detail||r.detail||'')}</span><span>${fmtTime(r.UpdatedAt||r.updated_at)}</span>`))});
 if(!recs||!recs.length)list.innerHTML=emptyState('今日暂无签到记录');
 const pt=await api('/api/pt/checkins').catch(()=>[]);
 {const card=el('div','card');card.innerHTML='<h2>PT 站点签到</h2>';
  const l=el('div','list');
  pt.forEach(r=>l.append(recCard(r.site_name||r.SiteName||'',
   `${statusTag((r.success??r.Success)?'ok':'failed')}<span>${esc(r.detail||r.Detail||'')}</span><span>${fmtTime(r.created_at||r.CreatedAt)}</span>`)));
  card.append(l);body.append(card)}
}

