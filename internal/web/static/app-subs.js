'use strict';
/* Tesea Web UI — 订阅/PT/签到页。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- subs ---------- */
/* 订阅日历按 Symedia 截图（2026-12-18）：顶部 电影订阅/电视剧订阅/
   订阅日历/规则 页签，hero 卡（今天·M.DD + 窗口命中说明 + 今日），
   视图（按月/单日更新）、类型（全部/电视剧/电影）筛选，图例
   已入库/待补/今天/将更，周条选日，下方单日卡。
   A3 后：播出日取 TMDB 逐集 airdate 缓存（无缓存时下一集
   播出日兜底），与下次检查/已完成分开标注，不编造播出日。 */

/* ---------- P0 A1/A3/A4: 源健康 / 流式检查 / 选集预览 ---------- */
const SRC_STATUS_TEXT={ok:'正常',empty:'暂无候选',cooldown:'风控冷却',budget:'预算已满',
 not_configured:'未配置',auth_expired:'登录失效',restricted:'风控受限',
 rate_limited:'限流',error:'搜索失败',unknown:'未检查'};
const SRC_DOT={ok:'#3fb96f',empty:'#3fb96f',cooldown:'#e8a33d',budget:'#e8a33d',
 not_configured:'#8a8f98',auth_expired:'#e5534b',restricted:'#e5534b',
 rate_limited:'#e8a33d',error:'#e5534b',unknown:'#8a8f98'};
function subsPanel(title){
 const overlay=el('div','modal-overlay');
 const box=el('div','modal-card');
 box.style.width='min(640px,100%)';
 box.innerHTML=`<h2 class="modal-title">${esc(title)}</h2>`;
 const content=el('div');box.append(content);
 const actions=el('div','btn-row modal-actions');actions.style.marginTop='14px';
 const closeBtn=el('button','btn','关闭');closeBtn.type='button';
 const close=()=>{overlay.remove();document.body.classList.remove('modal-open')};
 closeBtn.onclick=close;actions.append(closeBtn);box.append(actions);
 overlay.append(box);
 overlay.onclick=e=>{if(e.target===overlay)close()};
 document.body.append(overlay);document.body.classList.add('modal-open');
 return {overlay,box,content,actions,close};
}
/* 流式检查面板：NDJSON 逐源事件实时渲染，失败源可只重试此源
   （冷却/预算/门控后端不变）。source='' 全源。 */
async function streamSubCheck(sub,source,onDone){
 const panel=subsPanel(`搜索资源 · ${sub.title}${source?'（只重试 '+(source==='jying'?'聚影':'HDHaven')+'）':''}`);
 const status=el('div','muted','检查中…');panel.content.append(status);
 const rows=el('div','list');rows.style.marginTop='10px';panel.content.append(rows);
 const rowFor=r=>{
  const row=el('div','rec');
  row.innerHTML=`<div><span style="display:inline-block;width:8px;height:8px;border-radius:50%;background:${SRC_DOT[r.status]||'#8a8f98'};margin-right:6px"></span><strong>${esc(r.label||r.source)}</strong> <span>${esc(SRC_STATUS_TEXT[r.status]||r.status)}</span></div>
   <div class="muted" style="margin-top:4px">${esc(r.message||'')}${r.duration_ms?' · '+(r.duration_ms/1000).toFixed(1)+'s':''}</div>`;
  if(!['ok','empty'].includes(r.status)&&r.source){
   const ops=el('div','ops');ops.style.marginTop='6px';
   const retry=el('button','btn btn-sm','只重试此源');retry.type='button';
   retry.onclick=()=>{panel.close();streamSubCheck(sub,r.source,onDone)};
   ops.append(retry);row.append(ops);
  }
  rows.append(row);
 };
 try{
  const resp=await fetch(`/api/subs/${sub.id}/check/stream${source?'?source='+encodeURIComponent(source):''}`,
   {method:'POST',headers:{'Content-Type':'application/json','X-Tesea-Request':'1'},body:'{}'});
  if(!resp.ok){const d=await resp.json().catch(()=>null);
   throw new Error((d&&d.error)||('HTTP '+resp.status))}
  const reader=resp.body.getReader(),decoder=new TextDecoder();
  let buf='';
  const handle=line=>{
   if(!line.trim())return;
   let ev;try{ev=JSON.parse(line)}catch(_){return}
   if(ev.type==='source'&&ev.result)rowFor(ev.result);
   else if(ev.type==='done'){
    status.textContent=`检查完成：${ev.outcome_label||''}${ev.detail?' · '+ev.detail:''}`;
    if(onDone)onDone();
   }else if(ev.type==='error'){
    status.textContent=`检查未完成：${ev.outcome_label||''}${ev.detail?' · '+ev.detail:''}${ev.error?'（'+ev.error+'）':''}`;
    if(onDone)onDone();
   }};
  for(;;){const{done,value}=await reader.read();
   if(done)break;
   buf+=decoder.decode(value,{stream:true});
   let idx;while((idx=buf.indexOf('\n'))>=0){handle(buf.slice(0,idx));buf=buf.slice(idx+1)}}
  if(buf.trim())handle(buf);
 }catch(e){status.textContent='检查失败：'+e.message}
}
/* 候选选集预览：树形勾选（缺集默认勾选、已有/未知/字幕标注），
   转存所选走 selection-hash 幂等。付费待解锁后端 409 明示。 */
async function previewCandidate(cand,sub,onDone){
 const panel=subsPanel(`选集预览 · ${cand.title||sub.title}`);
 panel.content.innerHTML=loadingState('读取分享目录…');
 let data;
 try{data=await api(`/api/subs/candidates/${cand.candidate_id||cand.id}/preview`,
  {method:'POST',timeout:120000})}
 catch(e){panel.content.innerHTML='';
  panel.content.append(errorState(e.message,null));return}
 panel.content.innerHTML='';
 const plan=data.auto_plan||{};
 const head=el('div','muted',
  `${data.pan==='115'?'115':'光鸭'}分享 · 共 ${data.tree.total_files||0} 个文件`+
  `${data.tree.nested?'（含嵌套目录）':''} · 缺集 ${(data.missing||[]).join('、')||'无'}`+
  `${plan.note?' · 自动计划：'+plan.note:''}${data.warning?' · '+data.warning:''}`);
 panel.content.append(head);
 const STATE_TEXT={missing:'缺集',have:'已有',unknown:'集号不明',subtitle:'字幕',other:'其他',dir:'目录'};
 const STATE_COLOR={missing:'#e8a33d',have:'#3fb96f',unknown:'#8a8f98',subtitle:'#6ea8fe',other:'#8a8f98'};
 const checks=[];
 const treeBox=el('div');treeBox.style.cssText='margin-top:10px;max-height:50dvh;overflow:auto';
 const renderNodes=(nodes,depth)=>{
  (nodes||[]).forEach(n=>{
   const row=el('label');
   row.style.cssText=`display:flex;gap:8px;align-items:flex-start;padding:5px 0 5px ${depth*18}px;cursor:${n.is_dir?'default':'pointer'}`;
   if(n.is_dir){
    row.innerHTML=`<span aria-hidden="true">▸</span><strong>${esc(n.name)}</strong><span class="muted">目录</span>`;
    treeBox.append(row);renderNodes(n.children,depth+1);return;
   }
   const cb=document.createElement('input');cb.type='checkbox';
   cb.checked=!!n.selected;cb.value=n.id;cb.style.marginTop='3px';
   checks.push(cb);
   const ep=n.episode?'E'+n.episode:(n.episodes&&n.episodes.length?
    'E'+n.episodes[0]+'–E'+n.episodes[n.episodes.length-1]:'');
   const info=el('span');
   info.innerHTML=`<span style="word-break:break-all">${esc(n.name)}</span>
    <span style="color:${STATE_COLOR[n.state]||'#8a8f98'};margin-left:6px">${esc(STATE_TEXT[n.state]||n.state||'')}${ep?' '+ep:''}</span>
    ${n.size?`<span class="muted" style="margin-left:6px">${(n.size/1073741824).toFixed(2)} GB</span>`:''}`;
   row.append(cb,info);treeBox.append(row);
  })};
 renderNodes(data.tree.root,0);
 if(!checks.length)treeBox.innerHTML=emptyState('分享内没有文件',true);
 panel.content.append(treeBox);
 const bar=el('div','btn-row');bar.style.marginTop='12px';
 const pickMissing=el('button','btn btn-sm','只选缺集');pickMissing.type='button';
 pickMissing.onclick=()=>{const sel=new Set(plan.selected_ids||[]);
  checks.forEach(cb=>cb.checked=sel.has(cb.value))};
 const pickNone=el('button','btn btn-sm','清空');pickNone.type='button';
 pickNone.onclick=()=>checks.forEach(cb=>cb.checked=false);
 const go=el('button','btn btn-primary','转存所选');go.type='button';
 go.onclick=async()=>{
  const ids=checks.filter(cb=>cb.checked).map(cb=>cb.value);
  if(!ids.length){toast('请先勾选要转存的文件');return}
  if(!await confirmModal(`转存所选 ${ids.length} 个文件到云盘？已有文件会跳过，重复提交不会重复转存。`))return;
  go.disabled=true;
  try{const r=await api(`/api/subs/candidates/${data.candidate_id}/transfer-selected`,
    {method:'POST',body:JSON.stringify({selected_ids:ids}),timeout:180000});
   toast((r.result&&r.result.message)||'选集转存完成');
   panel.close();if(onDone)onDone();
  }catch(e){toastError(e.message)}finally{go.disabled=false}};
 bar.append(pickMissing,pickNone,go);
 panel.content.append(bar);
}

async function renderSubsCalendar(body){
 body.append(el('h1','page-title','订阅日历'));
 const tabsBar=el('div','cal-tabs');
 [['电影订阅','/subs?mtype=movie'],['电视剧订阅','/subs?mtype=tv'],
  ['订阅日历','/subs?tab=calendar'],['规则','/subs?tab=rules']]
  .forEach(([label,href])=>{const a=el('a','cal-tab'+(label==='订阅日历'?' is-active':''),label);
   a.href=href;tabsBar.append(a)});
 body.append(tabsBar);
 const wrap=el('div','cal-wrap');wrap.innerHTML=loadingState();body.append(wrap);
 /* A3: 真实播出事件（逐集 airdate 缓存）/ 下次检查 / 已完成
    三类区分，不再拿下次检查日冒充播出日。 */
 const dayKey=d=>{const x=new Date(d);return isNaN(x)?'':
  x.getFullYear()+'-'+String(x.getMonth()+1).padStart(2,'0')+'-'+String(x.getDate()).padStart(2,'0')};
 const fromD=new Date();fromD.setDate(fromD.getDate()-62);
 const toD=new Date();toD.setDate(toD.getDate()+92);
 let cal;try{cal=await api(`/api/subs/calendar?from=${dayKey(fromD)}&to=${dayKey(toD)}`)}
 catch(e){wrap.innerHTML='';wrap.append(errorState(e.message,()=>location.reload()));return}
 const KIND_STATE={air:'upcoming',check:'missing',done:'in'};
 const items=(cal.events||[]).map(x=>({...x,day:x.date,
  state:KIND_STATE[x.kind]||'upcoming'})).filter(x=>x.day);
 const today=new Date();today.setHours(0,0,0,0);
 let selected=new Date(today),view='day',type='all';
 const WEEK=['周日','周一','周二','周三','周四','周五','周六'];
 const md=d=>String(d.getMonth()+1).padStart(2,'0')+'-'+String(d.getDate()).padStart(2,'0');
 const titleOf=d=>(dayKey(d)===dayKey(today)?'今天':WEEK[d.getDay()])+' · '+md(d);
 const visible=()=>items.filter(x=>type==='all'||x.media_type===type);
 const onDay=d=>visible().filter(x=>x.day===dayKey(d));
 const render=()=>{
  wrap.innerHTML='';
  const start=new Date(selected);start.setDate(start.getDate()-(view==='day'?3:0));
  const windowItems=visible().filter(x=>{
   const d=new Date(x.day+'T00:00:00');
   if(view==='day'){const end=new Date(start);end.setDate(end.getDate()+6);
    return d>=start&&d<=end}
   return d.getFullYear()===selected.getFullYear()&&d.getMonth()===selected.getMonth()});
  const hero=el('div','card cal-hero');
  hero.innerHTML=`<div class="cal-hero__kicker">订阅日历</div>
   <div class="cal-hero__title">${titleOf(selected)}</div>
   <div class="muted">${windowItems.length?
    `当前日期窗口共 ${windowItems.length} 项 · 播出 ${windowItems.filter(x=>x.kind==='air').length} · 下次检查 ${windowItems.filter(x=>x.kind==='check').length} · 已完成 ${windowItems.filter(x=>x.kind==='done').length}`
    :'当前日期窗口没有命中任何订阅日历项。'}</div>`;
  const todayBtn=el('button','btn cal-today-btn','▦ 今日');todayBtn.type='button';
  todayBtn.onclick=()=>{selected=new Date(today);render()};
  hero.append(todayBtn);wrap.append(hero);
  const chipGroup=(label,opts,cur,pick)=>{
   const g=el('div','cal-filter');g.append(el('div','cal-filter__label',label));
   const row=el('div','sy-chips');
   opts.forEach(([v,t])=>{const b=el('button','sy-chip cal-chip'+(cur===v?' is-active':''),t);
    b.type='button';b.onclick=()=>pick(v);row.append(b)});
   g.append(row);return g};
  wrap.append(chipGroup('视图',[['month','按月'],['day','单日更新']],view,v=>{view=v;render()}));
  wrap.append(chipGroup('类型',[['all','全部'],['tv','电视剧'],['movie','电影']],type,v=>{type=v;render()}));
  const legend=el('div','cal-legend');
  [['upcoming','播出'],['missing','下次检查'],['in','已完成'],['today','今天']]
   .forEach(([s,t])=>{const sEl=el('span','cal-legend__item');
    sEl.innerHTML=`<span class="cal-dot cal-dot--${s}"></span>${t}`;legend.append(sEl)});
  wrap.append(legend);
  const dotsFor=d=>{const states=[...new Set(onDay(d).map(x=>x.state))];
   return states.map(s=>`<span class="cal-dot cal-dot--${s}"></span>`).join('')};
  if(view==='day'){
   const strip=el('div','cal-strip');
   const shift=n=>{selected.setDate(selected.getDate()+n);render()};
   const prev=el('button','cal-nav','‹');prev.type='button';prev.setAttribute('aria-label','上一周');
   prev.onclick=()=>shift(-7);
   const next=el('button','cal-nav','›');next.type='button';next.setAttribute('aria-label','下一周');
   next.onclick=()=>shift(7);
   strip.append(prev);
   for(let i=0;i<7;i++){const d=new Date(start);d.setDate(d.getDate()+i);
    const b=el('button','cal-day'+(dayKey(d)===dayKey(selected)?' is-active':'')+
     (dayKey(d)===dayKey(today)?' is-today':''));b.type='button';
    b.innerHTML=`<span class="cal-day__week">${WEEK[d.getDay()]}</span>
     <span class="cal-day__num">${d.getDate()}</span>
     <span class="cal-day__dots">${dotsFor(d)}</span>`;
    b.onclick=()=>{selected=d;render()};strip.append(b)}
   strip.append(next);wrap.append(strip);
  }else{
   const grid=el('div','cal-month');
   const head=el('div','cal-month__head');
   const prev=el('button','cal-nav','‹');prev.type='button';prev.setAttribute('aria-label','上一月');
   prev.onclick=()=>{selected.setMonth(selected.getMonth()-1);render()};
   const next=el('button','cal-nav','›');next.type='button';next.setAttribute('aria-label','下一月');
   next.onclick=()=>{selected.setMonth(selected.getMonth()+1);render()};
   head.append(prev,el('span','cal-month__title',
    selected.getFullYear()+' 年 '+(selected.getMonth()+1)+' 月'),next);
   grid.append(head);
   const cells=el('div','cal-month__cells');
   ['一','二','三','四','五','六','日'].forEach(w=>
    cells.append(el('div','cal-month__week','周'+w)));
   const first=new Date(selected.getFullYear(),selected.getMonth(),1);
   const lead=(first.getDay()+6)%7,last=new Date(selected.getFullYear(),selected.getMonth()+1,0);
   for(let i=0;i<lead;i++)cells.append(el('div','cal-month__cell is-blank'));
   for(let n=1;n<=last.getDate();n++){
    const d=new Date(selected.getFullYear(),selected.getMonth(),n);
    const b=el('button','cal-month__cell'+(dayKey(d)===dayKey(selected)?' is-active':'')+
     (dayKey(d)===dayKey(today)?' is-today':''));b.type='button';
    b.innerHTML=`<span>${n}</span><span class="cal-day__dots">${dotsFor(d)}</span>`;
    b.onclick=()=>{selected=d;render()};cells.append(b)}
   grid.append(cells);wrap.append(grid);
  }
  const dayItems=onDay(selected);
  const card=el('div','card cal-day-card');
  card.innerHTML=`<div class="cal-day-card__title">${titleOf(selected)}</div>
   <div class="muted">${dayItems.length?`共 ${dayItems.length} 项订阅更新`
    :(dayKey(selected)===dayKey(today)?'今天暂无订阅更新。':'这一天暂无订阅更新。')}</div>`;
  if(dayItems.length){const list=el('div','list');
   dayItems.forEach(x=>list.append(recCard(x.title,
    `<span class="cal-dot cal-dot--${x.state}"></span><span>${esc(x.kind_label||x.kind)}${x.kind==='air'&&x.season?' S'+x.season+'E'+x.episode:''}${x.episode_name?' · '+esc(x.episode_name):''}</span><span>${x.media_type==='tv'?'电视剧'+(x.season?' S'+x.season:''):'电影'}${x.missing_count?' · 缺 '+x.missing_count+' 集':''}${x.next_season_no?' · 下一集 S'+x.next_season_no+'E'+x.next_episode_no+(x.next_air_date?'（'+x.next_air_date+'）':''):''}${x.detail?' · '+esc(x.detail):''}</span>`,
    [opBtn('查看订阅',()=>location.href='/subs')])));
   card.append(list);
  }else{
   const empty=el('div','cal-empty','当前日期窗口没有可展示的订阅日历项。');
   card.append(empty)}
  wrap.append(card);
 };
 render();
}
async function subsPage(){
 const tab=['discover','subs','calendar','rules','scan','radar','settings'].includes(qs.get('tab'))
  ?qs.get('tab'):'subs';
 const titles={discover:'发现',subs:'我的订阅',calendar:'订阅日历',rules:'订阅规则',scan:'全库缺集扫描',radar:'频道',settings:'追更设置'};
 const body=await shell(titles[tab]||'发现',['calendar','discover'].includes(tab)?{head:false}:{});if(!body)return;
 /* Sy 式：发现/订阅/日历是独立页，不挂七页签；规则/缺集/雷达/设置保留页签互达。 */
 if(['rules','scan','radar','settings'].includes(tab))subnav(body,SUBS_TABS,tab);
 if(tab==='discover'){renderDiscover(body);return}
 if(tab==='calendar'){renderSubsCalendar(body);return}
 if(tab==='rules'){
  const dc=sectionCard('正则规则与订阅调试');const dl=el('div','list');dc.append(dl);body.append(dc);
  const loadRules=async()=>{dl.innerHTML=loadingState();
   let subs;try{subs=await api('/api/subs')}catch(e){dl.innerHTML='';dl.append(errorState(e.message,loadRules));return}
   dl.innerHTML='';
   if(!subs.length){dl.innerHTML=emptyState('暂无订阅',true);return}
   subs.forEach(sub=>{const card=el('div','card');
    card.innerHTML=`<div><strong>${esc(sub.title)}</strong> <span>${sub.media_type==='movie'?'电影':'第'+(sub.season||1)+'季'} · ${esc(sub.status||'')}</span></div>
     <div class="toolbar" style="margin:8px 0 0;flex-wrap:wrap">
      <input class="inc" placeholder="包含正则（留空不限）" style="flex:1;min-width:150px" value="${esc(sub.include_regex||'')}">
      <input class="exc" placeholder="排除正则（留空不限）" style="flex:1;min-width:150px" value="${esc(sub.exclude_regex||'')}">
      <button class="btn btn-primary save">保存规则</button><button class="btn dbg">调试</button></div>
     <div class="dbg-out"></div>`;
    card.querySelector('.save').onclick=async ev=>{const btn=ev.currentTarget;btn.disabled=true;
     try{const r=await api('/api/subs/'+sub.id,{method:'PUT',body:JSON.stringify({...sub,
       include_regex:card.querySelector('.inc').value.trim(),
       exclude_regex:card.querySelector('.exc').value.trim()})});
      toast((r.warnings&&r.warnings.length)?r.warnings.join('；'):'规则已保存，下轮检查生效')}
     catch(e){toastError(e.message)}finally{btn.disabled=false}};
    card.querySelector('.dbg').onclick=async ev=>{const btn=ev.currentTarget,out=card.querySelector('.dbg-out');
     btn.disabled=true;out.innerHTML=loadingState('调试中…');
     try{const d=await api('/api/subs/'+sub.id+'/debug');
      const head=[d.complete?'已入库齐全':(d.missing_known?'缺集 '+(d.missing||[]).join('、'):'总集数未知'),
       ...(d.warnings||[]),...(d.gate_notes||[])].filter(Boolean).join(' · ');
      out.innerHTML=`<div style="margin-top:8px">${esc(head)}</div>`+
       ((d.candidates||[]).map(cd=>`<div style="margin-top:6px">${cd.selected?'★ ':''}<strong>${esc(cd.title)}</strong>
        <span>${esc(cd.source)} · ${cd.points}分 · 评分 ${Number(cd.score||0).toFixed(1)}</span><br>`+
        (cd.reasons||[]).map(r=>`<span style="color:${r.blocking?'var(--danger,#e5534b)':'inherit'}">${esc(r.message)}</span>`).join('；')+'</div>').join('')
        ||'<div>暂无候选</div>')}
     catch(e){out.innerHTML='';out.append(errorState(e.message,null))}
     finally{btn.disabled=false}};
    dl.append(card)})};
  loadRules();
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
     `<span>${kind} · 入库 ${r.have_count}/${r.total||'?'} 集${r.missing_count?' · 缺 '+r.missing_count+' 集':''}${r.missing&&r.missing.length?'（'+epList(r.missing)+'）':''}</span>${r.status?statusTag(r.status):''}<span>${r.subscribed?'已订阅补全':''}${r.reason?' · '+esc(r.reason):''}</span>`))});
   if(!shown)list.innerHTML=emptyState(onlyMissing?'无缺集剧集':'暂无异常',true)};
  const loadScan=async()=>{list.innerHTML=loadingState('扫描中…');
   let d;try{d=await api('/api/subs/gaps')}
   catch(e){sum.innerHTML='';list.innerHTML='';list.append(errorState(e.message,loadScan));return}
   const s=d.summary||{};rows=d.rows||[];
   sum.innerHTML=['剧集 '+(s.series||0)+' 部 · '+(s.seasons||0)+' 季','完整 '+(s.complete_seasons||0)+' 季','缺集 '+(s.missing_seasons||0)+' 季/'+(s.missing_episodes||0)+' 集','已订阅 '+(s.subscribed||0)+' 季','可自动补全 '+(s.eligible_seasons||0)+' 季/'+(s.eligible_episodes||0)+' 集','整季未入库 '+(s.whole_season_seasons||0)+' 季/'+(s.whole_season_episodes||0)+' 集','低覆盖残片 '+(s.low_coverage_seasons||0)+' 季不自动订','集号异常 '+(s.anomaly_seasons||0)+' 季','总集数待刷新 '+(s.stale_series||0)+' 部'].map(t=>'<span class="scan-sum-item">'+esc(t)+'</span>').join('');
   render()};
  bar.querySelector('#refresh').onclick=async ev=>{const btn=ev.currentTarget;btn.disabled=true;
   try{for(;;){const r=await api('/api/subs/gaps/refresh',{method:'POST',body:JSON.stringify({limit:200}),timeout:120000});
     toast(`已刷新 ${r.fetched} 部，剩余 ${r.remaining} 部`);
     if(!r.remaining||!r.fetched)break}
    await loadScan()}catch(e){toastError(e.message)}finally{btn.disabled=false}};
  const doSubscribe=async(ev,whole)=>{const btn=ev.currentTarget;
   if(whole&&!await confirmModal('整季未入库的季也全部订阅补全？将分批检查（20季/12小时，排在现有队列后），解锁仍走门控，低覆盖残片不订。'))return;
   btn.disabled=true;
   try{const r=await api('/api/subs/gaps/subscribe',{method:'POST',body:JSON.stringify({include_whole_season:!!whole})});
    toast(`已新建 ${r.created} 个补全订阅（分批检查，解锁走门控）`);await loadScan()}
   catch(e){toastError(e.message)}finally{btn.disabled=false}};
  bar.querySelector('#subscribe').onclick=ev=>doSubscribe(ev,false);
  bar.querySelector('#subscribe-whole').onclick=ev=>doSubscribe(ev,true);
  bar.querySelector('#only').onclick=()=>{onlyMissing=true;render()};
  bar.querySelector('#all').onclick=()=>{onlyMissing=false;render()};
  loadScan();return}
 if(tab==='radar'){
  /* Symedia 频道三页（2026-12-20 截图）：发现（影视聚合搜索）/
     频道（Telegram 频道设置）/频道库。分组只留多盘聚合/
     115网盘/光鸭云盘（只留真实分组）。 */
  const ctab=['find','channels','library'].includes(qs.get('ctab'))?qs.get('ctab'):'find';
  const ctabs=el('div','cal-tabs');
  [['find','发现'],['channels','频道'],['library','频道库']].forEach(([v,label])=>{
   const a=el('a','cal-tab'+(v===ctab?' is-active':''),label);
   a.href='/subs?tab=radar&ctab='+v;ctabs.append(a)});
  body.append(ctabs);
  const GROUPS=[['multi','多盘聚合'],['115','115网盘'],['guangya','光鸭云盘']];
  const wrap=el('div');wrap.innerHTML=loadingState();body.append(wrap);
  let channels=[];
  const loadChannels=async()=>{const d=await api('/api/radar');channels=d.channels||[];return channels};
  const scanBtn=(label)=>{const b=el('button','btn btn-primary',label||'更新资源');b.type='button';
   b.onclick=async()=>{b.disabled=true;
    try{const r=await api('/api/radar/run',{method:'POST',timeout:120000});
     toast(r.note||`更新完成：新帖 ${r.posts||0} · 命中订阅 ${r.matched||0} · 候选 ${r.candidates||0} · 未匹配 ${r.unmatched||0}`+
      ((r.errors||[]).length?' · '+r.errors.join('；'):''));
     render()}
    catch(e){toastError(e.message)}finally{b.disabled=false}};return b};
  const renderFind=()=>{
   wrap.innerHTML='';
   const c=sectionCard('影视聚合搜索');
   const last=channels.map(x=>x.checked_at).filter(Boolean).sort().pop();
   c.innerHTML+=`<div class="toolbar" style="margin:0 0 10px">
     <input id="cq" type="search" placeholder="搜索关键词请输入完整的影视名称" style="flex:1;min-width:180px">
     <button class="btn btn-primary" id="cgo">搜索</button></div>
    <div class="toolbar" style="margin:0 0 10px"><select id="cch" style="flex:1;min-width:180px">
     <option value="">所有频道</option>${channels.map(ch=>
      `<option value="${esc(ch.name)}">@${esc(ch.name)}</option>`).join('')}</select></div>
    <div class="muted" style="margin-bottom:10px">上次更新: ${last?fmtTime(last):'未更新'} | 下次更新: 自动轮询</div>`;
   const upd=scanBtn('更新资源');upd.style.width='100%';c.append(upd);
   const list=el('div','list');list.style.marginTop='12px';
   list.innerHTML=emptyState('暂无搜索结果',true);c.append(list);wrap.append(c);
   const doSearch=async()=>{const q=c.querySelector('#cq').value.trim();
    const ch=c.querySelector('#cch').value;
    list.innerHTML=loadingState('搜索频道帖子…');
    try{const d=await api('/api/radar/search?q='+encodeURIComponent(q)+
      (ch?'&channel='+encodeURIComponent(ch):''),{timeout:60000});
     list.innerHTML='';
     (d.hits||[]).forEach(h=>list.append(recCard(h.title||'(无标题)',
      `<span>@${esc(h.channel)} · ${esc((GROUPS.find(g=>g[0]===h.group)||[])[1]||'多盘聚合')}</span><span>${h.date?fmtTime(h.date):''} · 链接 ${h.links||0}</span>`,
      [opBtn('原帖',()=>{location.href=h.url})])));
     if(!(d.hits||[]).length)list.innerHTML=emptyState('暂无搜索结果',true);
     if((d.errors||[]).length)toast(d.errors.join('；'));
    }catch(e){list.innerHTML='';list.append(errorState(e.message,doSearch))}};
   c.querySelector('#cgo').onclick=doSearch;
   c.querySelector('#cq').onkeydown=e=>{if(e.key==='Enter')doSearch()};
  };
  const renderGroups=(library)=>{
   wrap.innerHTML='';
   const enabled=channels.filter(x=>x.enabled).length;
   const c=sectionCard((library?'Telegram 频道库':'Telegram 频道设置')+
    `　已启用 ${enabled} / ${channels.length}`);
   if(library){
    c.append(el('p','muted small','频道库为只读目录；导入、导出与增删频道在「频道」页。'));
   }else{
    const row=el('div','btn-row');
    const exp=el('button','btn','导出');exp.type='button';
    exp.onclick=()=>{
     const blob=new Blob([JSON.stringify(channels.map(x=>
      ({name:x.name,label:x.label,enabled:x.enabled,group:x.group})),null,2)],
      {type:'application/json'});
     const a=document.createElement('a');a.href=URL.createObjectURL(blob);
     a.download='tesea-channels.json';a.click();URL.revokeObjectURL(a.href);
     toast('已导出频道 JSON')};
    const impFile=el('input');impFile.type='file';
    impFile.accept='.json,application/json';impFile.hidden=true;
    impFile.onchange=async()=>{const f=impFile.files[0];impFile.value='';
     if(!f)return;
     let parsed;try{parsed=JSON.parse(await f.text())}
     catch(_){toastError('导入失败：文件不是有效 JSON');return}
     const list=Array.isArray(parsed)?parsed:(parsed&&parsed.channels);
     if(!Array.isArray(list)||!list.length){
      toastError('导入失败：JSON 需为频道数组或 {channels:[...]}');return}
     try{const r=await api('/api/radar/channels/import',{method:'POST',
       body:JSON.stringify({channels:list})});
      const n=r&&(r.imported??r.added??r.created??r.count);
      toast('频道导入完成'+(n!=null?'：新增 '+n+' 个':'')+
       (r&&r.skipped&&r.skipped.length?'，跳过 '+r.skipped.length+' 个':''));
      await loadChannels();render()}
     catch(e){toastError(e.message)}};
    const imp=el('button','btn','导入文件');imp.type='button';
    imp.onclick=()=>impFile.click();
    row.append(exp,imp,impFile,scanBtn('更新资源'));c.append(row);
   }
   GROUPS.forEach(([g,label])=>{
    const mine=channels.filter(x=>(x.group||'multi')===g);
    const card=el('div','card');
    card.innerHTML=`<div class="toolbar" style="margin:0;justify-content:space-between">
      <strong>${label}</strong><span class="muted">${mine.length}</span></div>`;
    const list=el('div','list');list.style.marginTop='8px';
    mine.forEach(ch=>list.append(recCard(
     ch.label&&ch.label!==ch.name?`${ch.label}（@${ch.name}）`:'@'+ch.name,
     `${statusTag(ch.status)}${ch.reason?`<span>${esc(ch.reason)}</span>`:''}<span>上次 ${fmtTime(ch.checked_at)} · 新帖 ${ch.last_posts||0} · 最新帖 ${ch.last_id||0}</span>`,
     library?[opBtn('原频道',()=>{location.href='https://t.me/'+ch.name})]
      :[opBtn('删除',async()=>{if(!await confirmModal('删除频道 @'+ch.name+'？'))return;
        try{await api('/api/radar/channels/'+encodeURIComponent(ch.name),{method:'DELETE'});
         await loadChannels();render()}
        catch(e){toastError(e.message)}},'btn-danger')])));
    if(!mine.length)list.innerHTML=emptyState('暂无频道',true);
    card.append(list);
    if(!library){
     const bar=el('div','toolbar');bar.style.marginTop='10px';
     bar.innerHTML=`<input placeholder="TG 频道名（需公开预览 t.me/s/）" style="flex:1;min-width:160px">
      <button class="btn">+ 添加频道</button>`;
     const input=bar.querySelector('input');
     onBusy(bar.querySelector('button'),async()=>{const name=input.value.trim();
      if(!name){toast('请输入频道名');return}
      await api('/api/radar/channels',{method:'POST',
       body:JSON.stringify({name,group:g})});
      toast('已添加到'+label);await loadChannels();render()});
     card.append(bar);
    }
    c.append(card);
   });
   wrap.append(c);
  };
  const render=()=>{if(ctab==='find')renderFind();
   else renderGroups(ctab==='library')};
  (async()=>{try{await loadChannels();render()}
   catch(e){wrap.innerHTML='';wrap.append(errorState(e.message,()=>location.reload()))}})();
  return}
 if(tab==='settings'){
  /* B1 设置中心：追更设置只在 8220 设置页「追更」组编辑，
     功能页只留快捷跳锚点（一个编辑入口）。 */
  const c=sectionCard('追更设置');
  c.append(el('p','muted','解锁门控、调度、转存目标与热播评分已收进设置中心「追更」组统一编辑。'));
  const row=el('div','btn-row');
  const go=el('a','btn btn-primary','打开设置 · 追更组');
  go.href='/settings#settings-group-subs';row.append(go);c.append(row);
  body.append(c);return}
 /* Sy 订阅页：筛选栏（类型/状态/更新）+ 合并搜索（筛选已有
    订阅 / TMDB+豆瓣添加），海报墙按状态分组；一键删除/立即
    检查保留为次级操作。 */
 const filt={type:['tv','movie'].includes(qs.get('mtype'))?qs.get('mtype'):'all',
  status:'all',upd:'all',q:''};
 /* C1: 筛选存 sessionStorage，离开再返回（含进详情后返回）恢复。 */
 const saveSubsFilt=()=>{try{sessionStorage.setItem('tesea-subs-filt',
  JSON.stringify({...filt,at:Date.now()}))}catch(e){}};
 try{
  const saved=JSON.parse(sessionStorage.getItem('tesea-subs-filt')||'null');
  if(saved&&Date.now()-saved.at<30*60*1000&&!qs.get('mtype')){
   if(['all','tv','movie'].includes(saved.type))filt.type=saved.type;
   if(['all','following','paused','done'].includes(saved.status))filt.status=saved.status;
   if(['all','today','3d','week'].includes(saved.upd))filt.upd=saved.upd;
   if(typeof saved.q==='string')filt.q=saved.q;
  }
 }catch(e){}
 const filterCard=el('div','card sy-filter subs-panel');
 const summary=el('div','subs-summary');const stats=el('span','subs-stats');summary.append(stats);body.append(summary);
 /* A1 源健康 chips：HDHaven/聚影 配置/冷却/登录状态一眼可见，
    点 chip 看详情；只重试此源在卡片搜索面板里。 */
 const healthChips=el('div','sy-chips');healthChips.style.margin='0 0 10px';
 body.append(healthChips);
 const loadSources=async()=>{
  try{const d=await api('/api/subs/sources');healthChips.innerHTML='';
   (d.sources||[]).forEach(src=>{
    const chip=el('button','sy-chip');chip.type='button';
    chip.innerHTML=`<span style="display:inline-block;width:8px;height:8px;border-radius:50%;background:${SRC_DOT[src.status]||'#8a8f98'};margin-right:6px"></span>${esc(src.label)} · ${esc(SRC_STATUS_TEXT[src.status]||src.status)}${src.consecutive_failures?' · 连败 '+src.consecutive_failures:''}`;
    chip.title=src.message||'';
    chip.onclick=()=>toast(src.message||(src.label+' '+(SRC_STATUS_TEXT[src.status]||src.status)));
    healthChips.append(chip)});
  }catch(_){/* 源健康拉不到不挡订阅列表 */}};
 const chipRow=(label,opts,key)=>{const row=el('div','sy-filter-row');
  row.append(el('span','sy-filter-label',label));
  const chips=el('div','sy-chips');
  opts.forEach(([v,t])=>{const b=el('button','sy-chip'+(filt[key]===v?' is-active':''),t);b.type='button';
   b.onclick=()=>{filt[key]=v;[...chips.children].forEach(x=>x.classList.toggle('is-active',x===b));saveSubsFilt();renderSubs();if(typeof paintSubsMore==='function')paintSubsMore()};
   chips.append(b)});
  row.append(chips);return row};
 const filtRows=[chipRow('类型',[['all','全部'],['tv','电视剧'],['movie','电影']],'type'),
  chipRow('状态',[['all','全部'],['following','未完成'],['paused','已暂停'],['done','已完成']],'status'),
  chipRow('更新',[['all','全部'],['today','今日'],['3d','三日'],['week','本周']],'upd')];
 /* A4 筛选瘦身：默认一行（类型），状态/更新/来源折进
    「更多筛选」，非默认项计数徽标提示已生效筛选。 */
 let subsMore=false;
 const subsMoreBtn=el('button','filter-more-btn');
 subsMoreBtn.type='button';subsMoreBtn.setAttribute('aria-expanded','false');
 const subsMoreBox=el('div','filter-more-box');subsMoreBox.hidden=true;
 const paintSubsMore=()=>{
  const n=(filt.status!=='all'?1:0)+(filt.upd!=='all'?1:0)+
   (typeof searchSource!=='undefined'&&searchSource!=='all'?1:0);
  subsMoreBtn.innerHTML=`更多筛选 <span class="filter-count"${n?'':' hidden'}>${n}</span><span class="chev" aria-hidden="true">⌄</span>`;
  subsMoreBtn.setAttribute('aria-expanded',subsMore?'true':'false')};
 subsMoreBtn.onclick=()=>{subsMore=!subsMore;subsMoreBox.hidden=!subsMore;paintSubsMore()};
 /* 合并搜索（2026-12-23 用户：两个搜索框重复）：一个框
    输入即筛选已有订阅，回车/点搜索查 TMDB+豆瓣海报卡添加；
    来源可切换全部/TMDB/豆瓣，类型全部/剧集/电影。 */
 const toolRow=el('div','toolbar sy-tools');
 toolRow.innerHTML=`<span class="subs-search-icon" aria-hidden="true">${ICON.search}</span><input type="search" id="q" placeholder="搜索片名" aria-label="搜索片名">
  <select id="mt" aria-label="类型"><option value="">全部</option><option value="tv">剧集</option><option value="movie">电影</option></select>
  <button class="btn btn-primary" id="go">搜索</button>`;
 filterCard.append(toolRow,filtRows[0],subsMoreBtn,subsMoreBox);
 subsMoreBox.append(filtRows[1],filtRows[2]);
 const srcRow=el('div','sy-filter-row subs-src-row');
 srcRow.append(el('span','sy-filter-label','来源'));
 const srcChips=el('div','sy-chips');
 let searchSource='all';
 [['all','全部'],['tmdb','TMDB'],['douban','豆瓣']].forEach(([v,t])=>{
  const b=el('button','sy-chip'+(v==='all'?' is-active':''),t);b.type='button';
  b.onclick=()=>{searchSource=v;
   [...srcChips.children].forEach(x=>x.classList.toggle('is-active',x===b));
   paintSubsMore();
   if(lastSearchKey)invalidateSearch()};
  srcChips.append(b)});
 srcRow.append(srcChips);subsMoreBox.append(srcRow);paintSubsMore();
 const runBtn=el('button','btn btn-sm subs-run-btn');runBtn.id='run';runBtn.innerHTML=ICON.search+'<span>立即检查</span>';
 const clearBtn=el('button','btn btn-ghost btn-sm subs-clear-btn','清空');clearBtn.title='一键删除全部订阅';
 clearBtn.id='clear-all';clearBtn.hidden=true;
 summary.append(runBtn,clearBtn);
 body.append(filterCard);
 const search=el('div','subs-search-results');search.hidden=true;
 search.innerHTML=`<div class="list" id="hits"></div>`;
 body.append(search);
 const qInput=filterCard.querySelector('#q');
 let lastSearchKey='';
 const invalidateSearch=()=>{searchSeq.invalidate();search.hidden=true;lastSearchKey=''};
 if(filt.q)qInput.value=filt.q;
 qInput.oninput=e=>{filt.q=e.target.value.trim();saveSubsFilt();renderSubs();
  /* Editing the keyword/source/type after a search left the
     old TMDB+豆瓣 results on screen under the new filter —
     they no longer match what the box says. */
  if(lastSearchKey&&filt.q!==lastSearchKey.split('|')[0])invalidateSearch();
  if(!filt.q)search.hidden=true};
 onBusy(runBtn,async()=>{await api('/api/subs/run',{method:'POST',timeout:180000});toast('检查完成');load()});
 const searchSeq=makeSeq();
 const runSubSearch=async()=>{
  const q=qInput.value.trim();
  if(!q){toast('请输入关键词');return}
  const my=searchSeq.next();
  const mt=filterCard.querySelector('#mt').value;
  lastSearchKey=q+'|'+mt+'|'+searchSource;
  search.hidden=false;
  const hits=search.querySelector('#hits');hits.innerHTML='';
  const jobs=[];
  if(searchSource!=='douban')jobs.push({label:'TMDB',
   p:api(`/api/subs/search?q=${encodeURIComponent(q)}&media_type=${mt}`),
   render:(box,rs)=>renderTmdbHits(box,rs,load)});
  if(searchSource!=='tmdb')jobs.push({label:'豆瓣',
   p:api(`/api/discover/douban/search?q=${encodeURIComponent(q)}&type=${mt}`),
   render:(box,rs)=>renderDoubanHits(box,rs&&rs.items,load,rs&&rs.total)});
  /* Render each source as it settles: 豆瓣 is rate-limited and
     slow, and allSettled held the TMDB cards hostage to it. */
  await Promise.allSettled(jobs.map(async job=>{
   const head=el('h2','sub-group-title subs-hit-head');
   head.innerHTML=`<span class="subs-src-badge subs-src-${job.label==='TMDB'?'tmdb':'douban'}">${esc(job.label)}</span><span class="muted subs-hit-count"></span>`;hits.append(head);
   const box=el('div','list subs-hit-list');box.innerHTML=loadingState('搜索中…');hits.append(box);
   try{
    const value=await job.p;
    if(!searchSeq.current(my))return;
    const n=job.render(box,value);
    head.querySelector('.subs-hit-count').textContent=n?n+' 条':'';
    if(!n)box.innerHTML=emptyState(job.label+' 无结果，换个名称试试',true);
   }catch(e){
    if(!searchSeq.current(my))return;
    box.innerHTML='';box.append(errorState(e.message));
   }}))};
 onBusy(filterCard.querySelector('#go'),runSubSearch);
 filterCard.querySelector('#mt').onchange=()=>{if(lastSearchKey)invalidateSearch()};
 qInput.addEventListener('keydown',e=>{
  if(e.key==='Enter'&&!e.isComposing)filterCard.querySelector('#go').click()});
 const list=el('div','list');body.append(list);
 let allSubs=[],subCount=0;
 clearBtn.onclick=async ev=>{
  const btn=ev.currentTarget;
  if(!subCount){toast('暂无订阅');return}
  if(!await confirmModal(`一键删除全部 ${subCount} 条订阅？此操作不可恢复（媒体库文件不受影响）。`))return;
  btn.disabled=true;
  try{const r=await api('/api/subs',{method:'DELETE'});
   toast(`已删除 ${r.deleted||0} 条订阅`);load()}
  catch(e){toastError(e.message)}finally{btn.disabled=false}};
 /* 集级可观测（后端 episode_summary/episodes/next_reconcile_at，
    可能缺失、episodes 可能截断或为空）：计数以 episode_summary
    为准，episodes 只做来源/原因聚合与详情列表；字段全缺失时
    回落旧 have_count/missing_count/accepted_pack 显示。 */
 const epNum=v=>{const n=Number(v);return Number.isFinite(n)&&n>0?Math.floor(n):0};
 const epSummary=s=>{
  const raw=s.episode_summary;
  if(raw&&typeof raw==='object'){
   const sum={missing:epNum(raw.missing),inflight:epNum(raw.inflight),
    have:epNum(raw.have),abandoned:epNum(raw.abandoned),total:epNum(raw.total)};
   if(!sum.total)sum.total=sum.missing+sum.inflight+sum.have+sum.abandoned;
   if(sum.total)return sum;
  }
  const eps=Array.isArray(s.episodes)?s.episodes:[];
  if(!eps.length)return null;
  const sum={missing:0,inflight:0,have:0,abandoned:0,total:0};
  eps.forEach(e=>{if(e&&sum[e.state]!==undefined)sum[e.state]++});
  sum.total=sum.missing+sum.inflight+sum.have+sum.abandoned;
  return sum.total?sum:null};
 const epAgg=(s,states,key)=>{
  const m=new Map();
  (Array.isArray(s.episodes)?s.episodes:[]).forEach(e=>{
   if(!e||!states.includes(e.state))return;
   const v=String(e[key]||'').trim();if(!v)return;
   m.set(v,(m.get(v)||0)+1)});
  return [...m.entries()].sort((a,b)=>b[1]-a[1])};
 const epAggText=(pairs,limit)=>pairs.slice(0,limit)
  .map(([v,n])=>v+(n>1?'×'+n:'')).join(' · ')+
  (pairs.length>limit?' · 等'+pairs.length+'类':'');
 const epRanges=a=>{const out=[];let s=a[0],p=a[0];
  for(let i=1;i<=a.length;i++){if(a[i]===p+1){p=a[i];continue}
   out.push(s===p?'E'+s:'E'+s+'–E'+p);s=p=a[i]}return out.join('、')};
 const fmtShort=s=>{const t=fmtTime(s);return t==='—'?'':t.slice(0,11)};
 /* 订阅卡海报/标题点击进订阅详情（此前整卡无点击绑定，
    点海报没反应）。详情拉 TMDB 简介+订阅进度；无 tmdb_id
    只显订阅信息。图标按钮区不触发（绑定只挂海报与标题）。 */
 const openSubDetail=async s=>{
  const lines=[s.media_type==='tv'
    ?`电视剧 · 第 ${s.season||1} 季 · 已入库 ${s.have_count||0}/${s.total_episodes||'?'} 集${s.missing_count?' · 缺 '+s.missing_count+' 集':''}`
    :'电影'+(s.year?' · '+s.year:''),
   s.status==='done'?'状态：已完成':s.status==='paused'?'状态：已暂停'
    :'状态：追更中 · 下次检查 '+fmtTime(s.next_check_at)];
  if(s.media_type==='tv'&&(s.episode_from||s.episode_to))
   lines.push('集数范围：'+(s.episode_from?'E'+s.episode_from+' 起':'第1集起')+
    (s.episode_to?' 至 E'+s.episode_to:''));
  const sum=epSummary(s);
  if(sum){
   lines.push(`集级进度：已有 ${sum.have} · 在途 ${sum.inflight} · 缺 ${sum.missing}`+
    (sum.abandoned?` · 已放弃 ${sum.abandoned}`:'')+`（共 ${sum.total} 集）`);
   const src=epAgg(s,['inflight'],'source');
   if(sum.inflight)lines.push('在途来源：'+(src.length?epAggText(src,src.length):'未标注'));
   const reasons=epAgg(s,['missing','inflight','abandoned'],'reason');
   if(reasons.length)lines.push('卡住原因：'+epAggText(reasons,reasons.length));
   /* 集级列表：在途/缺/已放弃优先逐集列（上限 30），已有只计数
      （episodes 含已有集时压缩成区间）；列表截断时明示。 */
   const eps=(Array.isArray(s.episodes)?s.episodes:[])
    .filter(e=>e&&e.episode!=null&&e.state);
   const prio={inflight:0,missing:1,abandoned:2};
   const label={missing:'缺',inflight:'在途',abandoned:'已放弃'};
   const pending=eps.filter(e=>e.state!=='have')
    .sort((a,b)=>(prio[a.state]??3)-(prio[b.state]??3)||a.episode-b.episode);
   pending.slice(0,30).forEach(e=>lines.push(
    `E${e.episode} ${label[e.state]||e.state}`+
    (e.source?' · '+e.source:'')+
    (fmtShort(e.deadline)?' · 截止 '+fmtShort(e.deadline):'')+
    (e.reason?' · '+e.reason:'')));
   if(pending.length>30)lines.push(`…另有 ${pending.length-30} 集待处理未列出`);
   const haveEps=eps.filter(e=>e.state==='have').map(e=>+e.episode)
    .filter(Number.isFinite).sort((a,b)=>a-b);
   if(sum.have)lines.push('已有集：'+(haveEps.length?epRanges(haveEps):'共 '+sum.have+' 集'));
   if(eps.length&&eps.length<sum.total)
    lines.push('（集级列表未含全部集，计数以集级进度为准）');
  }
  if(s.next_season_no)lines.push(`下一集：S${s.next_season_no}E${s.next_episode_no}`+
   (s.next_air_date?' · '+s.next_air_date+' 播出':''));
  if(s.last_outcome_label)lines.push('上次检查：'+s.last_outcome_label+
   (s.last_outcome_detail?' · '+s.last_outcome_detail:'')+
   (fmtShort(s.last_outcome_at)?'（'+fmtTime(s.last_outcome_at)+'）':''));
  if(fmtShort(s.next_reconcile_at))
   lines.push((s.accepted_pack?'已接受整包 · ':'')+'下次对账：'+fmtTime(s.next_reconcile_at));
  else if(s.accepted_pack)
   lines.push('已接受整包 · 等待入库对账'+(s.reconcile_at?'（'+fmtTime(s.reconcile_at)+'）':''));
  if(s.tmdb_id){
   try{const d=await api(`/api/discover/detail?type=${s.media_type}&id=${s.tmdb_id}`);
    if(d&&d.configured){
     const meta=[d.rating?'★ '+Number(d.rating).toFixed(1):'',
      (d.genres||[]).join(' / '),
      d.runtime_min?d.runtime_min+' 分钟':''].filter(Boolean).join(' · ');
     if(meta)lines.push(meta);
     if(d.overview)lines.push(d.overview);
    }}catch(_){/* 详情拉不到只显订阅信息，不报错打扰 */}
  }
  const panel=subsPanel(s.title||'订阅详情');
  const msg=el('div','modal-msg',esc(lines.join('\n')));panel.content.append(msg);
  /* A4 候选选集：待处理候选可预览分享树、勾选转存；
     付费待解锁预览会被后端 409 明示，不泄链接。 */
  const candBox=el('div');candBox.innerHTML=loadingState('加载候选…');
  panel.content.append(candBox);
  try{
   const d=await api('/api/subs/'+s.id+'/debug');
   candBox.innerHTML='';
   const cands=(d.candidates||[]).filter(c=>c.candidate_id&&
    ['pending','accepted'].includes(c.status)&&!c.vetoed).slice(0,10);
   if(cands.length){
    candBox.append(el('div','muted','候选资源（可预览选集转存）：'));
    const list=el('div','list');list.style.marginTop='8px';
    cands.forEach(c=>{
     const row=el('div','rec');
     row.innerHTML=`<div><strong>${esc(c.title)}</strong></div>
      <div class="muted" style="margin-top:4px">${esc(c.source==='jying'?'聚影':c.source==='hdhaven'?'HDHaven':c.source)} · ${c.points} 积分 · 评分 ${Number(c.score||0).toFixed(1)}${c.episode_from?' · E'+c.episode_from+'–E'+c.episode_to:' · 整包'}${c.needs_confirm?' · 付费待确认':''}</div>`;
     const ops=el('div','ops');ops.style.marginTop='6px';
     const prev=el('button','btn btn-sm','预览选集');prev.type='button';
     prev.onclick=()=>previewCandidate(c,s,load);
     ops.append(prev);row.append(ops);list.append(row)});
    candBox.append(list);
   }else candBox.append(el('div','muted','暂无待处理候选'));
  }catch(_){candBox.innerHTML=''}
 };
 const subPosterCard=s=>{
  const c=el('div','rec sub-card is-'+s.status);
  /* 范围内口径：have/missing 都只算订阅范围内，分母同理 */
  const rangeTotal=s.media_type==='tv'&&(s.episode_from||s.episode_to)
   ?Math.max(0,(s.episode_to||s.total_episodes||0)-(s.episode_from||1)+1)
   :s.total_episodes;
  const sum=epSummary(s);
  const have=sum?sum.have:(s.have_count||0);
  const missing=sum?sum.missing:(s.missing_count||0);
  const inflight=sum?sum.inflight:0;
  const epTotal=sum&&sum.total?sum.total:rangeTotal;
  const badge=s.media_type==='movie'
   ?(have?'已入库':inflight?'在途':'未入库')
   :(epTotal?(missing?'缺 '+missing+' 集':inflight?'在途 '+inflight+' 集':'已入库 '+have+'/'+epTotal):'待补');
  const pct=(s.media_type==='tv'||sum)&&epTotal?Math.min(100,Math.round(have/epTotal*100)):null;
  /* 集级分段进度：已有（实色）+ 在途（斜纹）+ 已放弃（红），
     缺集为剩余轨道；无 summary 时保留旧单段进度条。 */
  const segW=n=>Math.min(100,n/epTotal*100).toFixed(1);
  const progress=sum&&epTotal
   ?`<span class="sub-progress is-seg" role="img" aria-label="已入库 ${sum.have} 集，在途 ${sum.inflight} 集，缺 ${sum.missing} 集${sum.abandoned?'，已放弃 '+sum.abandoned+' 集':''}，共 ${epTotal} 集"><i class="seg-have" style="width:${segW(sum.have)}%"></i><i class="seg-inflight" style="width:${segW(sum.inflight)}%"></i><i class="seg-missing" style="width:${segW(sum.missing)}%"></i><i class="seg-abandoned" style="width:${segW(sum.abandoned)}%"></i></span>`
   :pct!==null?`<span class="sub-progress" role="img" aria-label="已入库 ${pct}%"><i style="width:${pct}%"></i></span>`:'';
  const srcPairs=inflight?epAgg(s,['inflight'],'source'):[];
  const reasonPairs=sum?epAgg(s,['missing','inflight','abandoned'],'reason'):[];
  const recAt=fmtShort(s.next_reconcile_at);
  /* 订阅来源标记 (全自动追更): 手动订阅不显示。 */
  const originLabel=s.origin==='hot'?'热播自动':s.origin==='library'?'库内追更':'';
  const packLine=s.accepted_pack
   ?(recAt?'已接受整包 · 下次对账 '+recAt
     :'已接受整包 · 等待入库对账'+(s.reconcile_at?'（'+fmtTime(s.reconcile_at)+'）':''))
   :(recAt?'下次对账 '+recAt:'');
  c.innerHTML=`<span class="media-poster-wrap">
    <span class="media-poster-fallback" aria-hidden="true">${esc((s.title||'?').slice(0,1))}</span>
    ${s.poster?`<img class="media-poster" loading="lazy" decoding="async" src="${esc(s.poster)}" alt="${esc(s.title)} 海报" onload="this.parentElement.classList.add('is-loaded')" onerror="this.parentElement.classList.add('is-error');this.classList.add('is-broken')">`:''}
    <span class="badge ${missing||inflight?'badge-warn':'badge-ok'} media-played-badge">${badge}</span>
    ${progress}</span>
   <span class="media-card-body"><span class="media-card-title" title="${esc(s.title)}">${esc(s.title)}</span>
   <span class="media-card-meta sub-meta-1">${s.media_type==='tv'?`S${s.season} · 已入库 ${have}/${epTotal||'?'} 集`:'电影'+(s.year?' · '+s.year:'')}${s.status==='done'?' · 已完成':s.status==='paused'?' · 已暂停':''}${s.media_type==='tv'&&(s.episode_from||s.episode_to)?' · '+(s.episode_from?'E'+s.episode_from+' 起':'')+(s.episode_to?'至 E'+s.episode_to:''):''}${originLabel?' · '+originLabel:''}</span>
   <span class="media-card-meta sub-meta-2">${sum?`已入库 ${sum.have} · 在途 ${sum.inflight} · 缺 ${sum.missing}${sum.abandoned?' · 放弃 '+sum.abandoned:''}`:(missing?'缺 '+missing+' 集':inflight?'在途 '+inflight+' 集':'已入库')}${srcPairs.length?' · 在途来源 '+esc(epAggText(srcPairs,srcPairs.length)):''}${reasonPairs.length?' · '+esc(epAggText(reasonPairs,reasonPairs.length)):''}${packLine?' · '+esc(packLine):''}${s.next_season_no?' · 下一集 S'+s.next_season_no+'E'+s.next_episode_no+(s.next_air_date?' '+s.next_air_date.slice(5):''):''}${s.last_outcome_label?' · '+esc(s.last_outcome_label):''}${s.status==='following'&&fmtShort(s.next_check_at)?' · 下次 '+fmtShort(s.next_check_at):''}</span></span>`;
  const posterWrap=c.querySelector('.media-poster-wrap');
  posterWrap.setAttribute('role','button');posterWrap.tabIndex=0;
  posterWrap.setAttribute('aria-label',(s.title||'')+' 订阅详情');
  posterWrap.onclick=()=>openSubDetail(s);
  posterWrap.onkeydown=e=>{if(e.key==='Enter'||e.key===' '){
   e.preventDefault();openSubDetail(s)}};
  c.querySelector('.media-card-title').onclick=()=>openSubDetail(s);
  const row=el('div','ops sub-ops');
  /* done rows get 恢复 too: before, a completed subscription
     could not be resumed anywhere (search card blocked the
     season, wall had no button) short of delete+recreate. */
  row.append(
   iconBtn(s.status==='following'?ICON.pause:ICON.play,s.status==='following'?'暂停订阅':'恢复订阅',async()=>{
    await api(`/api/subs/${s.id}/status`,{method:'POST',
     body:JSON.stringify({status:s.status==='following'?'paused':'following'})});load()}));
  /* 暂停中点搜索后端必拒（先恢复）——不给必报错的按钮。 */
  if(s.status==='following')row.append(
   iconBtn(ICON.search,'搜索资源（逐源）',()=>streamSubCheck(s,'',load)));
  if(s.media_type==='tv')row.append(iconBtn(ICON.hash,'设置集数范围',async()=>{
    const from=await promptModal('从第几集开始订阅（留空=第1集）',s.episode_from||'');
    if(from===null)return;
    const to=await promptModal('订阅到第几集（留空=不限/跟播）',s.episode_to||'');
    if(to===null)return;
    const bad=v=>v.trim()!==''&&!/^\d+$/.test(v.trim());
    if(bad(from)||bad(to)){toastError('集数范围不对：请输入正整数或留空');return}
    const ef=parseInt(from,10)||0,et=parseInt(to,10)||0;
    if(ef<0||et<0||(ef&&et&&et<ef)){toastError('集数范围不对');return}
    try{await api('/api/subs/'+s.id,{method:'PUT',body:JSON.stringify({...s,episode_from:ef,episode_to:et})});
     toast('集数范围已保存，下轮检查生效');load()}
    catch(e){toastError(e.message)}}));
  row.append(iconBtn(ICON.x,'取消订阅',async()=>{if(!await confirmModal('确认取消订阅？'))return;
    await api('/api/subs/'+s.id,{method:'DELETE'});load()},'btn-danger'));
  c.append(row);return c};
 const renderSubs=()=>{list.innerHTML='';
  const now=Date.now(),day=864e5;
  const updOk=s=>{if(filt.upd==='all')return true;
   const t=Date.parse(s.updated_at||s.created_at||'');if(!t)return false;
   return now-t<({today:1,'3d':3,week:7}[filt.upd]||1)*day};
  const shown=allSubs.filter(s=>(filt.type==='all'||s.media_type===filt.type)
   &&(filt.status==='all'||s.status===filt.status)&&updOk(s)
   &&(!filt.q||String(s.title).includes(filt.q)));
  for(const[st,label]of[['following','未完成'],['paused','已暂停'],['done','已完成']]){
   const group=shown.filter(s=>s.status===st);
   if(!group.length)continue;
   const head=el('h2','sub-group-title');head.innerHTML=`<span class="sub-group-dot is-${st}"></span>${label}<span class="sub-group-count">${group.length}</span>`;list.append(head);
   const grid=el('div','poster-grid');
   group.forEach(s=>grid.append(subPosterCard(s)));
   list.append(grid)}
  if(!shown.length)list.innerHTML=emptyState(allSubs.length?'当前筛选下暂无订阅':'暂无订阅，在上方搜索片名添加，或去发现页订阅')};
 const load=async()=>{list.innerHTML=skeletonGrid(9);
  try{allSubs=await api('/api/subs')}
  catch(e){subCount=0;list.innerHTML='';list.append(errorState(e.message,load));return}
  subCount=allSubs.length;
  clearBtn.hidden=!subCount;
  const cnt=st=>allSubs.filter(x=>x.status===st).length;
  stats.innerHTML=allSubs.length?`<span class="subs-stat"><b>${cnt('following')}</b>未完成</span><span class="subs-stat"><b>${cnt('paused')}</b>已暂停</span><span class="subs-stat"><b>${cnt('done')}</b>已完成</span>`:'';
  renderSubs();loadSources()};
 load();
}

/* ---------- 发现 + 详情（Sy 截图版式，2026-12-18） ----------
   列表：TMDB/豆瓣/豆瓣榜单/豆瓣片单源页签、类型（电影/电视剧）、
   排序六项、更多筛选（状态/年份/搜索），两列大海报（类型角标+
   评分角标、标题/年份居中）。点海报进详情：背景图全幅、海报居中、
   星级、时长·类型、标语、简介展开，底部手动订阅（不自动订阅）。
   豆瓣三源走公开 rexxar 接口（后端缓存+限流，海报同源代理）：
   豆瓣=热门电影/近期热门剧集，豆瓣榜单=电影 Top250/华语口碑
   剧集榜，豆瓣片单=粘贴豆列链接或 ID 加载。豆瓣订阅先按标题+
   年份匹配 TMDB，匹配不到不订并明示。 */
/* 海报收藏/订阅按钮自动隐藏：滑动/触摸时显示，静止1.8秒淡出；
   已收藏/已订阅按钮淡出后保留半透明状态色（CSS .is-on）。 */
let discActsTimer=0;
function revealDiscActs(){
 document.body.classList.add('disc-acts-show');
 clearTimeout(discActsTimer);
 discActsTimer=setTimeout(()=>document.body.classList.remove('disc-acts-show'),1800);
}
if(!window.__discActsBound){window.__discActsBound=true;
 addEventListener('scroll',revealDiscActs,{passive:true});
 addEventListener('touchstart',revealDiscActs,{passive:true});
}
function discoverPosterCard(it,typeLabel,onOpen,actions){
 const c=el('div','disc-card');c.setAttribute('role','button');c.tabIndex=0;
 c.setAttribute('aria-label',(it.title||'')+' 详情');
 const state=it.subscribed?'已订阅':it.in_library?'已入库':'';
 c.innerHTML=`<span class="disc-poster">
   <span class="media-poster-fallback" aria-hidden="true">${esc((it.title||'?').slice(0,1))}</span>
   ${it.poster?`<img loading="lazy" decoding="async" src="${esc(it.poster)}" alt="${esc(it.title)} 海报" onload="this.parentElement.classList.add('is-loaded')" onerror="this.parentElement.classList.add('is-error');this.classList.add('is-broken')">`:''}
   <span class="disc-badge disc-badge-type">${typeLabel}</span>
   ${it.rating?`<span class="disc-badge disc-badge-rating">${Number(it.rating).toFixed(1)}</span>`:''}
   ${state?`<span class="disc-badge disc-badge-state">${state}</span>`:''}
   <span class="disc-card-actions">
    <button type="button" class="disc-act disc-act-fav${it.favorite?' is-on':''}" aria-pressed="${!!it.favorite}" aria-label="${it.favorite?'取消收藏':'收藏'} ${esc(it.title)}">${it.favorite?'♥ 已收藏':'♡ 收藏'}</button>
    <button type="button" class="disc-act disc-act-sub${it.subscribed?' is-on':''}" ${it.subscribed?'disabled':''} aria-label="${it.subscribed?'已订阅':'订阅'} ${esc(it.title)}">${it.subscribed?'✓ 已订阅':'＋ 订阅'}</button>
   </span></span>
  <span class="disc-title">${esc(it.title)}</span>`;
 c.onclick=onOpen;
 if(actions){
  const fav=c.querySelector('.disc-act-fav'),sub=c.querySelector('.disc-act-sub');
  fav.onclick=e=>{e.stopPropagation();actions.fav(it,fav)};
  if(sub)sub.onclick=e=>{e.stopPropagation();actions.sub(it,sub)};
 }
 c.onkeydown=e=>{if(e.key==='Enter'||e.key===' '){e.preventDefault();onOpen()}};
 revealDiscActs();
 return c;
}
function renderDiscover(body){
 body.append(el('h1','page-title','发现'));
 const filt={source:'tmdb',type:qs.get('dtab')==='tv'?'tv':'movie',list:qs.get('dlist')||'hot',
  sort:'hot-desc',state:'all',year:'all',q:'',more:false,
  doulist:localStorage.getItem('tesea-douban-doulist')||''};
 /* C1: 发现筛选 session 恢复（深链 dtab/dlist 优先）。 */
 const saveDiscFilt=()=>{try{sessionStorage.setItem('tesea-disc-filt',
  JSON.stringify({...filt,at:Date.now()}))}catch(e){}};
 try{
  const saved=JSON.parse(sessionStorage.getItem('tesea-disc-filt')||'null');
  if(saved&&Date.now()-saved.at<30*60*1000){
   if(['tmdb','douban','douban-chart','douban-list'].includes(saved.source))filt.source=saved.source;
   if(!qs.get('dtab')&&['movie','tv'].includes(saved.type))filt.type=saved.type;
   if(!qs.get('dlist')&&typeof saved.list==='string'&&saved.list)filt.list=saved.list;
   for(const k of ['sort','state','year','q'])
    if(typeof saved[k]==='string')filt[k]=saved[k];
   filt.more=!!saved.more;
  }
 }catch(e){}
 let items=[],seq=0,listTitle='',total=0,nextStart=0,stale=false;
 /* 上滑自动加载：哨兵进视口（含 600px 预取边距）即拉下一页，
    TMDB/豆瓣三源共用。loading 防并发、loadFailed 停自动重试
    （等手动点重试，不刷豆瓣限流）、autoChain 限无滚动连拉页数
    （筛选后列表很短时不把整榜拉完，滚动即重置）。 */
 let loading=false,loadFailed=false,autoChain=0,observer=null,sentinel=null;
 const isDouban=()=>filt.source!=='tmdb';
 const hasMore=()=>nextStart<total&&!(filt.source==='douban-list'&&!filt.doulist);
 function paintLoadMore(){
  if(!sentinel)return;
  const status=sentinel.querySelector('.disc-load-status');
  const btn=sentinel.querySelector('#dmore');
  if(status)status.textContent=loading&&items.length?'加载中…'
   :loadFailed?'加载失败':hasMore()?'上滑加载更多'
   :items.length?'已加载全部':'';
  if(btn){btn.hidden=!(hasMore()&&(loadFailed||autoChain>=4));
   btn.textContent=loadFailed?'点击重试':'加载更多'}
 }
 async function maybeAutoLoad(chained){
  if(loading||loadFailed||!sentinel||!sentinel.isConnected||!hasMore())return;
  if(sentinel.getBoundingClientRect().top>innerHeight+600)return;
  if(chained){if(autoChain>=4){paintLoadMore();return}autoChain++}
  if(await load(false,true))requestAnimationFrame(()=>maybeAutoLoad(true));
 }
 const root=el('div','disc-root');body.append(root);
 const chipRow=(label,opts,key,onChange)=>{const row=el('div','disc-filter');
  row.append(el('div','disc-filter-label',label));
  const chips=el('div','sy-chips');
  opts.forEach(([v,t])=>{const b=el('button','sy-chip disc-chip'+(filt[key]===v?' is-active':''));b.type='button';
   b.dataset.v=v;
   const paint=()=>{b.innerHTML=(filt[key]===v?'✓ ':'')+esc(t)};
   paint();b._paint=paint;
   b.onclick=()=>{filt[key]=v;[...chips.children].forEach(x=>{x.classList.toggle('is-active',x===b);x._paint()});
    saveDiscFilt();
    if(root._paintDiscMore)root._paintDiscMore();
    (onChange||renderList)()};
   chips.append(b)});
  row.append(chips);return row};
 async function cardFav(it,btn){
  if(btn.disabled)return;btn.disabled=true;
  try{const r=await api('/api/discover/favorite',{method:'POST',body:JSON.stringify(
    {tmdb_id:it.tmdb_id||0,douban_id:it.douban_id||'',title:it.title,year:it.year||0,
     media_type:it.media_type||filt.type,poster:it.poster||''})});
   it.favorite=!!r.favorite;btn.classList.toggle('is-on',it.favorite);
   btn.setAttribute('aria-pressed',String(it.favorite));
   btn.textContent=it.favorite?'♥ 已收藏':'♡ 收藏';
   toast(it.favorite?'已收藏《'+it.title+'》':'已取消收藏');
  }catch(e){toastError(e.message)}finally{btn.disabled=false}
 }
 async function cardSub(it,btn){
  if(btn.disabled||it.subscribed)return;btn.disabled=true;
  const mediaType=it.media_type||filt.type;
  /* 已入库电视剧海报快捷订阅先问集数范围：不问就整季订阅
     且立即到期检查，可能在改范围前就搜/解锁前面的集。
     取消任一步即不订阅。未入库保持一键订阅。 */
  let range={};
  if(mediaType==='tv'&&it.in_library){
   const from=await promptModal('从第几集开始订阅（留空=第1集）','');
   if(from===null){btn.disabled=false;return}
   const to=await promptModal('订阅到第几集（留空=不限/跟播）','');
   if(to===null){btn.disabled=false;return}
   const ef=parseInt(from,10)||0,et=parseInt(to,10)||0;
   if(ef<0||et<0||(ef&&et&&et<ef)){toastError('集数范围不对');btn.disabled=false;return}
   range={episode_from:ef,episode_to:et};
  }
  try{
   if(it.douban_id){
    const q=new URLSearchParams({type:mediaType,title:it.title,
     year:String(it.year||''),original_title:it.original_title||''});
    const m=await api('/api/discover/douban/resolve?'+q);
    if(!m.configured){toastError('未配置 TMDB，无法订阅');btn.disabled=false;return}
    if(!m.matched){toastError('未在 TMDB 匹配到《'+it.title+'》，未订阅');btn.disabled=false;return}
    await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(
     {id:m.tmdb_id,title:m.title,year:m.year,media_type:m.media_type,
      season:m.season||it.season||0,total_episodes:it.episodes_count||0,...range})});
   }else{
    await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(
     {id:it.tmdb_id,title:it.title,year:it.year,media_type:mediaType,
      season:it.season||0,total_episodes:it.episodes_count||0,...range})});
   }
   it.subscribed=true;btn.classList.add('is-on');btn.textContent='✓ 已订阅';
   toast('已订阅《'+it.title+'》，可在「订阅」查看');
  }catch(e){toastError(e.message);btn.disabled=false}
 }
 function renderList(){
  const list=root.querySelector('.disc-grid');if(!list)return;
  const count=root.querySelector('#dcount');
  const titleEl=root.querySelector('#dlist-title');
  if(titleEl)titleEl.textContent=listTitle?
   listTitle+(stale?'（暂时不可达，已显示缓存榜单）':''):'';
  paintLoadMore();
  if(filt.source==='douban-list'&&!filt.doulist){
   list.innerHTML=emptyState('粘贴豆瓣片单（豆列）链接或 ID 后点「加载片单」');
   if(count)count.textContent='';return}
  let shown=items.map((it,i)=>({...it,_i:i})).filter(it=>
   (filt.source!=='douban-list'||it.media_type===filt.type)
   &&(filt.state==='all'||(filt.state==='in'&&it.in_library)
     ||(filt.state==='out'&&!it.in_library&&!it.subscribed)
     ||(filt.state==='sub'&&it.subscribed))
   &&yearOk(it.year)&&(!filt.q||String(it.title).includes(filt.q)));
  const by={ 'hot-desc':(a,b)=>a._i-b._i,'hot-asc':(a,b)=>b._i-a._i,
   'year-desc':(a,b)=>(b.year||0)-(a.year||0)||a._i-b._i,
   'year-asc':(a,b)=>(a.year||9999)-(b.year||9999)||a._i-b._i,
   'rating-desc':(a,b)=>(b.rating||0)-(a.rating||0)||a._i-b._i,
   'rating-asc':(a,b)=>(a.rating||0)-(b.rating||0)||a._i-b._i};
  shown.sort(by[filt.sort]||by['hot-desc']);
  if(count)count.textContent='共 '+shown.length+' 部'+
   (total>items.length?'（已加载 '+items.length+'/'+total+'）':'');
  /* 重建网格前钉住高度：清空瞬间页面变矮会把滚动位置顶回去，
     上滑加载时就是一跳。填完再放开。 */
  list.style.minHeight=list.offsetHeight?list.offsetHeight+'px':'';
  list.innerHTML='';
  shown.forEach(it=>list.append(discoverPosterCard(it,
   (it.media_type||filt.type)==='tv'?'电视剧':'电影',()=>openDetail(it),
   {fav:cardFav,sub:cardSub})));
  if(!shown.length)list.innerHTML=emptyState(items.length?'当前筛选下暂无内容'
   :filt.source==='tmdb'?'暂无榜单数据（检查 TMDB 配置）':'豆瓣暂无数据，请稍后刷新重试',true);
  requestAnimationFrame(()=>{list.style.minHeight=''});
  paintLoadMore();
 }
 const yearOk=y=>{y=+y||0;switch(filt.year){case 'all':return true;
   case '2020s':return y>=2020&&y<2030;case '2010s':return y>=2010&&y<2020;
   case 'old':return y>0&&y<2010;default:return y===+filt.year}};
 const doubanSource=()=>({'douban':'hot','douban-chart':'chart',
  'douban-list':'list'}[filt.source]);
 async function load(refresh,append){
  const list=root.querySelector('.disc-grid');if(!list)return false;
  if(append&&loading)return false;
  if(filt.source==='douban-list'&&!filt.doulist){
   items=[];total=0;nextStart=0;listTitle='';stale=false;renderList();return false}
  const my=++seq,beforeStart=nextStart,beforeCount=items.length;
  loading=true;if(!append){loadFailed=false;autoChain=0}
  paintLoadMore();
  if(!append)list.innerHTML=skeletonGrid(8);
  try{
   if(!isDouban()){
    const page=append?Math.floor(nextStart/20)+1:1;
    const q=new URLSearchParams({type:filt.type,list:filt.list,page:String(page)});
    if(refresh)q.set('refresh','1');
    const d=await api('/api/discover?'+q);
    if(my!==seq)return false;
    if(!d.configured){items=[];total=0;nextStart=0;list.innerHTML=emptyState('未配置 TMDB：在设置里填写 TMDB 密钥');return false}
    const pageItems=d.items||[];
    if(append){const seen=new Set(items.map(it=>it.media_type+'/'+it.tmdb_id));
     pageItems.forEach(it=>{if(!seen.has(it.media_type+'/'+it.tmdb_id))items.push(it)})}
    else items=pageItems;
    listTitle=d.list_title||'';total=d.total||items.length;
    nextStart=page*20;stale=!!d.stale;
    if(stale)toast('TMDB 暂时不可达，已显示缓存榜单');
   }else{
    const start=append?nextStart:0;
    const q=new URLSearchParams({source:doubanSource(),type:filt.type,
     start:String(start)});
    if(filt.source==='douban-list')q.set('doulist',filt.doulist);
    if(refresh)q.set('refresh','1');
    const d=await api('/api/discover/douban?'+q);
    if(my!==seq)return false;
    const page=d.items||[];
    if(append){const seen=new Set(items.map(it=>it.media_type+'/'+it.douban_id));
     page.forEach(it=>{if(!seen.has(it.media_type+'/'+it.douban_id))items.push(it)})}
    else items=page;
    listTitle=d.list_title||'';total=d.total||items.length;
    nextStart=start+page.length+(d.skipped||0);stale=!!d.stale;
    if(stale)toast('豆瓣暂时不可达，已显示缓存榜单');
    /* 片单可能只有电视剧（或只有电影）：自动切到有内容的类型。 */
    if(filt.source==='douban-list'&&items.length&&
     !items.some(it=>it.media_type===filt.type)){
     filt.type=items[0].media_type;buildList()}
   }
   if(my!==seq)return false;
   /* 追加一页却毫无进展（空页/全重复）：视为到底，防自动连拉死循环。 */
   if(append&&nextStart<=beforeStart&&items.length<=beforeCount)total=nextStart;
   renderList();return true;
  }catch(e){if(my===seq&&append)loadFailed=true;
   if(my===seq&&!append){list.innerHTML='';
    list.append(errorState(e.message,()=>load(refresh)))}
   else if(my===seq)toastError(e.message);
   return false}
  finally{if(my===seq){loading=false;paintLoadMore()}}
 }
 function buildList(){
  root.innerHTML='';
  const srcTabs=el('div','disc-source-tabs');
  [['tmdb','TMDB'],['douban','豆瓣'],['douban-chart','豆瓣榜单'],['douban-list','豆瓣片单']]
   .forEach(([v,t])=>{const b=el('button','disc-source-tab'+(filt.source===v?' is-active':''),t);
    b.type='button';
    b.onclick=()=>{filt.source=v;saveDiscFilt();
     [...srcTabs.children].forEach(x=>x.classList.toggle('is-active',x===b));
     buildList();load()};
    srcTabs.append(b)});
  /* A4/C7 发现筛选：吸顶容器，两行横滑（榜单/类型），
     排序/状态/年份/搜索折进更多筛选 + 计数徽标。 */
  const filters=el('div','disc-filters');root.append(filters);
  filters.append(srcTabs);
  if(filt.source==='douban-list'){
   const row=el('div','toolbar sy-tools disc-doulist');
   row.innerHTML=`<input type="text" id="ddoulist" placeholder="粘贴豆瓣片单（豆列）链接或 ID" style="flex:1;min-width:180px">
    <button class="btn btn-primary" id="ddoulist-go">加载片单</button>`;
   const input=row.querySelector('#ddoulist');input.value=filt.doulist;
   const go=()=>{filt.doulist=input.value.trim();
    localStorage.setItem('tesea-douban-doulist',filt.doulist);load(true)};
   row.querySelector('#ddoulist-go').onclick=go;
   input.onkeydown=e=>{if(e.key==='Enter')go()};
   filters.append(row);
  }
  const titleEl=el('div','disc-list-title');titleEl.id='dlist-title';
  if(filt.source==='tmdb'){
   const tv=filt.type==='tv';
   filters.append(chipRow('榜单',[['hot','热播'],['trending-day','今日趋势'],
    ['trending-week','本周趋势'],['popular','热门'],['top-rated','高分榜'],
    ['now',tv?'热播中':'正在上映'],['upcoming',tv?'今日播出':'即将上映']],
    'list',()=>load()));
  }
  /* A2 页内类型 tab:切换同步 dtab 到地址栏（replaceState 不
     刷页），深链 /subs?tab=discover&dtab=movie|tv 进来即定位
     对应 tab，分享/刷新也保留。 */
  filters.append(chipRow('类型',[['movie','电影'],['tv','电视剧']],'type',
   ()=>{try{const u=new URL(location.href);
     u.searchParams.set('tab','discover');
     u.searchParams.set('dtab',filt.type);
     history.replaceState(null,'',u)}catch(e){}
    if(filt.source==='douban-list'){renderList();return}
    if(filt.source==='tmdb')buildList();load()}));
  const sortRow=chipRow('排序',[['hot-desc','热度降序'],['hot-asc','热度升序'],
   ['year-desc','上映时间降序'],['year-asc','上映时间升序'],
   ['rating-desc','评分最高'],['rating-asc','评分最低']],'sort');
  /* 豆瓣源无榜单行：排序占第二行；TMDB 源排序折叠。 */
  if(filt.source!=='tmdb')filters.append(sortRow);
  const moreBtn=el('button','filter-more-btn disc-more');
  moreBtn.type='button';moreBtn.setAttribute('aria-expanded',filt.more?'true':'false');
  const moreBox=el('div','filter-more-box disc-more-box');moreBox.hidden=!filt.more;
  if(filt.source==='tmdb')moreBox.append(sortRow);
  moreBox.append(
   chipRow('状态',[['all','全部'],['in','已入库'],['out','未入库'],['sub','已订阅']],'state'),
   chipRow('年份',[['all','全部'],['2026','2026'],['2025','2025'],['2020s','2020年代'],['2010s','2010年代'],['old','更早']],'year'));
  const paintDiscMore=()=>{
   const n=(filt.source==='tmdb'&&filt.sort!=='hot-desc'?1:0)+
    (filt.state!=='all'?1:0)+(filt.year!=='all'?1:0)+(filt.q?1:0);
   moreBtn.innerHTML=`更多筛选 <span class="filter-count"${n?'':' hidden'}>${n}</span><span class="chev" aria-hidden="true">⌄</span>`;
   moreBtn.setAttribute('aria-expanded',filt.more?'true':'false')};
  root._paintDiscMore=paintDiscMore;
  const toolRow=el('div','toolbar sy-tools');
  toolRow.innerHTML=`<input type="search" id="dq" placeholder="搜索标题..." style="flex:1;min-width:140px">
   <span class="muted" id="dcount"></span><button class="btn" id="drefresh">刷新榜单</button>`;
  toolRow.querySelector('#dq').value=filt.q;
  toolRow.querySelector('#dq').oninput=e=>{filt.q=e.target.value.trim();paintDiscMore();renderList()};
  toolRow.querySelector('#drefresh').onclick=()=>load(true);
  moreBox.append(toolRow);
  moreBtn.onclick=()=>{filt.more=!filt.more;moreBox.hidden=!filt.more;paintDiscMore()};
  paintDiscMore();
  filters.append(moreBtn,moreBox);
  root.append(titleEl);
  const list=el('div','disc-grid');root.append(list);
  /* 上滑自动加载哨兵：进视口前 600px 预取下一页；按钮只在
     加载失败或连拉到上限时出现作手动兜底。 */
  if(observer)observer.disconnect();
  sentinel=el('div','disc-load-more');
  sentinel.innerHTML='<span class="disc-load-status" aria-live="polite"></span>';
  const moreLoadBtn=el('button','btn','加载更多');moreLoadBtn.type='button';
  moreLoadBtn.id='dmore';moreLoadBtn.hidden=true;
  moreLoadBtn.onclick=async()=>{loadFailed=false;autoChain=0;paintLoadMore();
   if(await load(false,true))requestAnimationFrame(()=>maybeAutoLoad(true))};
  sentinel.append(moreLoadBtn);root.append(sentinel);
  paintLoadMore();
  if('IntersectionObserver' in window){
   observer=new IntersectionObserver(es=>{
    if(es.some(e=>e.isIntersecting))maybeAutoLoad(false)},
    {rootMargin:'600px 0px'});
   observer.observe(sentinel);
  }
 }
 let discScrollY=0;
 async function openDetail(it){
  discScrollY=window.scrollY;
  if(observer)observer.disconnect();
  const my=++seq;
  const douban=!!it.douban_id;
  const mediaType=it.media_type||filt.type;
  root.innerHTML=loadingState('加载详情…');
  window.scrollTo({top:0});
  let d=null,err='';
  try{d=await api(douban
    ?`/api/discover/douban/detail?type=${mediaType}&id=${encodeURIComponent(it.douban_id)}`
    :`/api/discover/detail?type=${mediaType}&id=${it.tmdb_id}`)}
  catch(e){err=e.message}
  if(my!==seq)return;
  if(!d||!d.configured)d={...it,media_type:mediaType,genres:[],runtime_min:0,
   tagline:'',backdrop:it.poster||'',total_seasons:0,total_episodes:0,
   directors:[],actors:[]};
  const rating=Number(d.rating||0);
  const filled=Math.max(0,Math.min(5,Math.round(rating/2)));
  const stars='★'.repeat(filled)+'☆'.repeat(5-filled);
  const meta=[d.runtime_min?d.runtime_min+' 分钟':'',
   (d.genres||[]).join(' / '),
   mediaType==='tv'&&d.total_seasons?d.total_seasons+' 季 · '+d.total_episodes+' 集':'',
   mediaType==='tv'&&d.episodes_count?'共 '+d.episodes_count+' 集':'',
   d.episodes_info||'']
   .filter(Boolean).join(' · ');
  const people=[(d.directors||[]).length?'导演 '+(d.directors||[]).slice(0,2).join(' / '):'',
   (d.actors||[]).length?'主演 '+(d.actors||[]).slice(0,4).join(' / '):'']
   .filter(Boolean).join(' · ');
  const state=d.subscribed?'已订阅':d.in_library?'已入库':'';
  const wrap=el('div','disc-detail');
  wrap.innerHTML=`
   ${d.backdrop?`<img class="disc-detail-bg" src="${esc(d.backdrop)}" alt="" aria-hidden="true">`:''}
   <div class="disc-detail-shade"></div>
   <button class="disc-detail-back" type="button" aria-label="返回发现">‹</button>
   <div class="disc-detail-body">
    <div class="disc-detail-poster">${d.poster
      ?`<img src="${esc(d.poster)}" alt="${esc(d.title||it.title)} 海报">`
      :`<span class="media-poster-fallback" aria-hidden="true">${esc((d.title||it.title||'?').slice(0,1))}</span>`}</div>
    <h2 class="disc-detail-title">${esc(d.title||it.title)}${d.year?` <span class="disc-detail-year">(${d.year})</span>`:''}</h2>
    ${rating?`<div class="disc-detail-stars"><span class="disc-stars">${stars}</span> <strong>${rating.toFixed(1)}</strong>${douban?' 豆瓣评分':''}${d.rating_count?' · '+Number(d.rating_count).toLocaleString()+' 人评价':''}</div>`:''}
    ${meta?`<div class="disc-detail-meta">${esc(meta)}</div>`:''}
    ${people?`<div class="disc-detail-meta">${esc(people)}</div>`:''}
    ${d.tagline?`<div class="disc-detail-tagline">${esc(d.tagline)}</div>`:''}
    ${state?`<div><span class="badge badge-ok">${state}</span></div>`:''}
    ${err?`<div class="disc-detail-err">详情加载失败：${esc(err)}，以下为榜单信息</div>`:''}
    <p class="disc-detail-overview is-clamped">${esc(d.overview||'暂无简介')}</p>
    <button class="disc-detail-expand" type="button">展开</button>
    ${mediaType==='tv'?`<div class="disc-ep-range">
      <label>从第 <input type="number" min="1" inputmode="numeric" id="dep-from" placeholder="1"> 集</label>
      <label>到第 <input type="number" min="1" inputmode="numeric" id="dep-to" placeholder="不限"> 集</label>
     </div>`:''}
    <div class="disc-detail-actions"></div>
    ${d.douban_url?`<a class="disc-detail-douban" href="${esc(d.douban_url)}">在豆瓣查看</a>`:''}
   </div>`;
  root.innerHTML='';root.append(wrap);
  wrap.querySelector('.disc-detail-back').onclick=()=>{
   buildList();renderList();
   /* C1: 返回发现列表恢复进详情前的滚动位置（筛选本就在闭包里保留）。 */
   requestAnimationFrame(()=>window.scrollTo(0,discScrollY));
   setTimeout(()=>window.scrollTo(0,discScrollY),120)};
  const ov=wrap.querySelector('.disc-detail-overview');
  const expand=wrap.querySelector('.disc-detail-expand');
  if((d.overview||'').length<=90){ov.classList.remove('is-clamped');expand.remove()}
  else expand.onclick=()=>{const clamped=ov.classList.toggle('is-clamped');
   expand.textContent=clamped?'展开':'收起'};
  const actions=wrap.querySelector('.disc-detail-actions');
  const epRange=()=>{const f=wrap.querySelector('#dep-from'),t=wrap.querySelector('#dep-to');
   return{episode_from:f?parseInt(f.value,10)||0:0,episode_to:t?parseInt(t.value,10)||0:0}};
  const sub=opBtn(d.subscribed?'已订阅':'订阅',async()=>{
   const range=epRange();
   if(range.episode_from&&range.episode_to&&range.episode_to<range.episode_from){
    toastError('集数范围不对：结束集小于起始集');return}
   if(douban){
    /* 豆瓣条目先匹配 TMDB（标题+年份），匹配不到不订、不假报。 */
    const q=new URLSearchParams({type:mediaType,title:d.title||it.title,
     year:String(d.year||it.year||''),
     original_title:d.original_title||it.original_title||''});
    const m=await api('/api/discover/douban/resolve?'+q);
    if(!m.configured){toastError('未配置 TMDB，无法订阅：在设置里填写 TMDB 密钥');return}
    if(!m.matched){toastError('未在 TMDB 匹配到《'+(d.title||it.title)+'》，未订阅');return}
    await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(
     {id:m.tmdb_id,title:m.title,year:m.year,media_type:m.media_type,
      season:m.season||d.season||it.season||0,
      total_episodes:d.episodes_count||0,...range})});
    it.subscribed=true;d.subscribed=true;
    sub.dataset.done='1';sub.textContent='已订阅';sub.classList.add('is-done');
    toast('已订阅《'+m.title+'》，可在「订阅」查看');return;
   }
   await api('/api/subs/from-tmdb',{method:'POST',body:JSON.stringify(
    {id:it.tmdb_id,title:d.title||it.title,year:d.year||it.year,media_type:mediaType,
     season:d.season||it.season||0,
     /* TMDB 详情 total_episodes 是全剧总集数：只有单季剧
        才能当本季总集数，否则留 0 等 totals 同步补。 */
     total_episodes:d.total_seasons===1?(d.total_episodes||0):0,...range})});
   it.subscribed=true;d.subscribed=true;
   sub.dataset.done='1';sub.textContent='已订阅';sub.classList.add('is-done');
   toast('已订阅，可在「订阅」查看')},'btn-primary disc-detail-sub');
  if(d.subscribed){sub.dataset.done='1';sub.disabled=true;sub.classList.add('is-done')}
  actions.append(sub);
 }
 /* 滚动即重置连拉计数并检查哨兵（IntersectionObserver 的兜底，
    旧 WebView 无 IO 时靠它）；离开发现页后自摘除。 */
 const onScroll=()=>{if(!root.isConnected){
   removeEventListener('scroll',onScroll);
   if(observer)observer.disconnect();return}
  autoChain=0;maybeAutoLoad(false)};
 addEventListener('scroll',onScroll,{passive:true});
 buildList();load();
}

/* ---------- PT ---------- */
async function ptPage(){
 const tab=['search','subs','settings'].includes(qs.get('tab'))?qs.get('tab'):'search';
 const body=await shell({search:'PT 搜索',subs:'PT 订阅',settings:'PT 站点设置'}[tab]||'PT 搜索');if(!body)return;
 subnav(body,PT_TABS,tab);
 let ptSettings;
 try{ptSettings=await loadSettings()}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const ptByKey={};(ptSettings||[]).forEach(e=>ptByKey[e.key]=e);
 const ptEnabled=parseBoolSetting('pt_enabled',ptByKey.pt_enabled&&ptByKey.pt_enabled.value);
 /* One merged gate card on every PT tab: switch + save, and when
    off the停用说明 lives inside the same card (no second
    「PT 已关闭」banner card repeating on 搜索/订阅/站点设置).
    Actions the backend would refuse stay disabled below;
    sites and subscriptions remain visible for reference. */
 const ptGate=sectionCard('PT 总开关');
 /* B1:pt_enabled 只在设置中心「签到与PT」组编辑，此处只留
    状态 + 快捷跳锚点。 */
 ptGate.append(el('p','muted',ptEnabled
  ?'PT 已开启：搜索、订阅轮询、站点签到与推送 qB 正常运行。开关在设置中心「签到与PT」组。'
  :'PT 已关闭：搜索、订阅轮询、站点签到与推送 qB 均已停用，站点与订阅数据保留。在设置中心「签到与PT」组开启后恢复。'));
 const ptGateRow=el('div','btn-row');
 const ptGo=el('a','btn btn-primary','打开设置 · 签到与PT组');
 ptGo.href='/settings#settings-group-checkin-pt';
 ptGateRow.append(ptGo);ptGate.append(ptGateRow);body.append(ptGate);
 const ptOffGuard=()=>{if(ptEnabled)return false;
  toastError('PT 已关闭，在设置中心「签到与PT」组开启后可用');return true};
 const search=el('div','card');search.innerHTML='<h2>站点搜索</h2>';
 const searchBar=el('div');search.append(searchBar);
 searchBar.innerHTML=`<div class="toolbar" style="margin:0"><input type="search" id="q" placeholder="搜索种子" style="flex:1">
  <button class="btn btn-primary" id="go">搜索</button></div><div class="list" id="hits" style="margin-top:10px"></div>`;
 if(tab==='search')body.append(search);
 if(!ptEnabled){search.querySelector('#q').disabled=true;
  search.querySelector('#go').disabled=true}
 const ptSeq=makeSeq();
 onBusy(search.querySelector('#go'),async()=>{
  if(ptOffGuard())return;
  const my=ptSeq.next();
  const hits=search.querySelector('#hits');hits.innerHTML=loadingState('搜索中…');
  const q=encodeURIComponent(search.querySelector('#q').value);
  const ctl=new AbortController();let idleTimer=null;
  const armIdle=()=>{clearTimeout(idleTimer);
   idleTimer=setTimeout(()=>ctl.abort(),45000)};
  try{armIdle();
   const r=await fetch('/api/pt/search/stream?q='+q,{signal:ctl.signal});
   if(r.status===401){location.href='/login';return}
   if(!r.ok){let msg='PT 搜索失败（'+r.status+'）';
    try{const d=await r.json();if(d&&d.error)msg=d.error}catch(_){}
    throw new Error(msg)}
   const reader=r.body.getReader(),dec=new TextDecoder();let buf='';hits.innerHTML='';
   const render=t=>hits.append(recCard(t.title,
    `<span>${esc(t.site_name)} · ${fmtSize(t.size_bytes)} · 做种 ${t.seeders}</span>${t.free?'<span class="tag ok">免费</span>':''}<span>${fmtTime(t.added_at)}</span>`,
    [opBtn('推送 qB',async()=>{try{await api('/api/pt/push',{method:'POST',
      body:JSON.stringify({site_id:t.site_id,torrent_id:t.id,download_url:t.download_url,title:t.title})});
      toast('已推送')}catch(e){toastError(e.message)}})]));
   for(;;){const{done,value}=await reader.read();if(done)break;armIdle();
    buf+=dec.decode(value,{stream:true});
    let i;while((i=buf.indexOf('\n'))>=0){const line=buf.slice(0,i);buf=buf.slice(i+1);
     if(!line.trim())continue;try{const d=JSON.parse(line);
      if(ptSeq.current(my))(d.torrents||d.results||[]).forEach(render)}catch(e){}}}
   if(ptSeq.current(my)&&!hits.children.length)hits.innerHTML=emptyState('无结果',true);
  }catch(e){if(ptSeq.current(my)){hits.innerHTML='';
    hits.append(errorState(e.name==='AbortError'?'PT 搜索超时，请重试':friendlyErr(e.message)))}}
  finally{clearTimeout(idleTimer)}});
 const sitesCard=el('div','card');sitesCard.innerHTML='<h2>站点</h2>';if(tab==='settings')body.append(sitesCard);
 const sl=el('div','list');sl.innerHTML=loadingState();
 let sites=[];try{sites=await api('/api/pt/sites');sl.innerHTML=''}
 catch(e){sl.innerHTML='';sl.append(errorState(e.message,()=>location.reload()))}
 sites.forEach(s=>sl.append(recCard(s.name,
  `<span>${s.enabled?'启用':'停用'} · 登录令牌${s.has_cookie?'已设':'未设'}</span>`,[
  opBtn('编辑',async()=>{
   const name=(await promptModal('站点名称',s.name)||'').trim();if(!name)return;
   const baseUrl=(await promptModal('站点地址',s.base_url||'')||'').trim();if(!baseUrl)return;
   const cookie=await promptModal('登录令牌（Cookie，留空不改）','');
   if(cookie===null)return;
   const body={name,base_url:baseUrl,enabled:s.enabled};
   if(cookie.trim())body.cookie=cookie.trim();
   try{await api('/api/pt/sites/'+s.id,{method:'PUT',body:JSON.stringify(body)});
    toast('站点已保存');location.reload()}catch(e){toastError(e.message)}}),
  opBtn(s.enabled?'停用':'启用',async()=>{
   try{await api('/api/pt/sites/'+s.id,{method:'PUT',
     body:JSON.stringify({name:s.name,base_url:s.base_url,enabled:!s.enabled})});
    location.reload()}catch(e){toastError(e.message)}}),
  opBtn('删除',async()=>{if(!await confirmModal('删除站点？'))return;
   await api('/api/pt/sites/'+s.id,{method:'DELETE'});location.reload()},'btn-danger')],
  s.base_url)));
 if(!sites.length&&!sl.querySelector('.empty-state'))sl.innerHTML=emptyState('暂无站点',true);
 sitesCard.append(sl);
 const form=el('div','toolbar');form.style.marginTop='10px';
 form.innerHTML=`<input id="n" placeholder="名称"><input id="u" placeholder="地址" style="flex:1;min-width:140px">
  <input id="c" placeholder="登录令牌（Cookie）" type="password" style="flex:1;min-width:140px"><button class="btn btn-primary">添加</button>`;
 if(!ptEnabled)form.querySelectorAll('input,button').forEach(x=>x.disabled=true);
 onBusy(form.querySelector('button'),async()=>{
  if(ptOffGuard())return;
  await api('/api/pt/sites',{method:'POST',body:JSON.stringify({
   name:form.querySelector('#n').value,base_url:form.querySelector('#u').value,
   cookie:form.querySelector('#c').value})});location.reload()});
 sitesCard.append(form);
 const subsCard=el('div','card');subsCard.innerHTML='<h2>新建 PT 订阅</h2><div class="toolbar" style="margin:0"><input id="pt-title" placeholder="标题" style="flex:1;min-width:160px"><button class="btn btn-primary" id="pt-add">添加订阅</button><button class="btn" id="pt-poll">立即轮询全部</button></div><h2 style="margin-top:14px">订阅列表</h2>';
 if(tab==='subs')body.append(subsCard);
 if(!ptEnabled)subsCard.querySelectorAll('#pt-title,#pt-add,#pt-poll')
  .forEach(x=>x.disabled=true);
 onBusy(subsCard.querySelector('#pt-add'),async()=>{
  if(ptOffGuard())return;
  await api('/api/pt/subs',{method:'POST',body:JSON.stringify({title:subsCard.querySelector('#pt-title').value})});
  toast('已添加');location.reload()});
 onBusy(subsCard.querySelector('#pt-poll'),async()=>{
  if(ptOffGuard())return;
  await api('/api/pt/subs/run',{method:'POST',timeout:180000});toast('轮询完成')});
 const pl=el('div','list');pl.innerHTML=loadingState();
 let psubs=[];try{psubs=await api('/api/pt/subs');pl.innerHTML=''}
 catch(e){pl.innerHTML='';pl.append(errorState(e.message,()=>location.reload()))}
 psubs.forEach(s=>pl.append(recCard(s.title||'',
  `${statusTag(s.status)}<span>S${s.season||0} · 共 ${s.total_episodes||'?'} 集</span><span>下次 ${fmtTime(s.next_check_at)}</span>`,[
  opBtn(s.status==='paused'?'恢复':'暂停',async()=>{
   try{await api('/api/pt/subs/'+s.id,{method:'PUT',body:JSON.stringify(
     {...s,status:s.status==='paused'?'following':'paused'})});
    location.reload()}catch(e){toastError(e.message)}}),
  opBtn('编辑',async()=>{
   const title=(await promptModal('订阅标题',s.title||'')||'').trim();if(!title)return;
   const seasonRaw=await promptModal('季（0=电影/不限）',String(s.season||0));
   if(seasonRaw===null)return;
   const totalRaw=await promptModal('总集数（0=未知）',String(s.total_episodes||0));
   if(totalRaw===null)return;
   const season=parseInt(seasonRaw,10),total=parseInt(totalRaw,10);
   if(isNaN(season)||season<0||isNaN(total)||total<0){
    toastError('季与总集数需为非负整数');return}
   try{await api('/api/pt/subs/'+s.id,{method:'PUT',body:JSON.stringify(
     {...s,title,season,total_episodes:total})});
    toast('PT 订阅已保存');location.reload()}catch(e){toastError(e.message)}}),
  opBtn('删除',async()=>{if(!await confirmModal('删除 PT 订阅「'+(s.title||'')+'」？'))return;
   try{await api('/api/pt/subs/'+s.id,{method:'DELETE'});location.reload()}
   catch(e){toastError(e.message)}},'btn-danger')])));
 if(!psubs.length&&!pl.querySelector('.empty-state'))pl.innerHTML=emptyState('暂无 PT 订阅',true);
 subsCard.append(pl);
}

/* ---------- checkin ---------- */
async function checkinPage(){
 const body=await shell('签到状态');if(!body)return;
 const head=sectionCard('今日');
 let times;try{times=await loadSettings()}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const byKey={};(times||[]).forEach(e=>byKey[e.key]=e);
 const ptEnabled=parseBoolSetting('pt_enabled',byKey.pt_enabled&&byKey.pt_enabled.value);
 /* B1:签到时刻/开关只在设置中心「签到与PT」组编辑，此处
    只留快捷跳锚点。 */
 const timeRow=el('div','btn-row');
 const timeGo=el('a','btn','签到时刻与开关（设置中心）');
 timeGo.href='/settings#settings-group-checkin-pt';
 timeRow.append(timeGo);
 if(!ptEnabled)timeRow.append(el('span','badge badge-muted pt-closed-badge','PT 已关闭'));
 head.append(timeRow);
 const runRow=el('div','btn-row');
 const runCheckin=async scope=>{try{const r=await api('/api/checkin/run',{method:'POST',body:JSON.stringify({scope}),timeout:180000});
   toast(r.message||'签到完成');setTimeout(()=>location.reload(),600)}catch(e){toastError(e.message)}};
 runRow.append(opBtn('立即签到',()=>runCheckin('cloud'),'btn-primary'));
 if(ptEnabled)runRow.append(opBtn('全部签到',()=>runCheckin('all')));
 head.append(runRow);body.append(head);
 const list=el('div','list');list.innerHTML=loadingState();body.append(list);
 let recs=[];try{recs=await api('/api/checkin/records')}
 catch(e){list.innerHTML='';list.append(errorState(e.message,()=>location.reload()))}
 if(recs.length)list.innerHTML='';
 (recs||[]).filter(r=>['p115','hdhaven','jying'].includes(r.Source||r.source))
  .forEach(r=>{const src=r.Source||r.source,ok=r.Success??r.success;
  const attempts=r.Attempts??r.attempts??0;
  /* Not yet attempted today is 待签到， not 失败 (and its zero
     UpdatedAt must not render as 01-01). */
  const tag=ok?'<span class="tag ok">已签到</span>':attempts>0?statusTag('failed')
   :'<span class="tag warn">待签到</span>';
  list.append(recCard(sourceLabel(src)||'签到',
   `${tag}${attempts>0&&!ok?`<span>已尝试 ${attempts} 次</span>`:''}<span>${esc(r.Detail||r.detail||'')}</span><span>${attempts>0||ok?fmtTime(r.UpdatedAt||r.updated_at):'—'}</span>`))});
 if((!recs||!recs.length)&&!list.querySelector('.empty-state'))list.innerHTML=emptyState('今日暂无签到记录');
 if(!ptEnabled){const card=el('div','card');
  card.innerHTML='<h2>PT 站点签到（PT 已关闭）</h2>';
  card.append(el('p','muted','PT 已关闭，站点签到已停用，不再产生新的签到记录。在设置中心「签到与PT」组开启后恢复。'));
  body.append(card)}
 else{let pt=[];try{pt=await api('/api/pt/checkins')}catch(e){pt=null}
  const card=el('div','card');card.innerHTML='<h2>PT 站点签到</h2>';
  const l=el('div','list');
  if(pt===null)l.append(errorState('PT 签到记录加载失败',()=>location.reload()));
  (pt||[]).forEach(r=>{const ok=r.success??r.Success;
   const attempts=r.Attempts??r.attempts;
   const tag=ok?statusTag('ok'):(attempts===0?'<span class="tag warn">待签到</span>':statusTag('failed'));
   l.append(recCard(r.site_name||r.SiteName||'PT 站点',
    `${tag}<span>${esc(r.detail||r.Detail||'')}</span><span>${attempts===0&&!ok?'—':fmtTime(r.created_at||r.CreatedAt)}</span>`))});
  if(pt&&!pt.length)l.innerHTML=emptyState('今日暂无 PT 签到记录',true);
  card.append(l);body.append(card)}
}

