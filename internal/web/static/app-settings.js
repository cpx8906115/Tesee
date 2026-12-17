'use strict';
/* Tesea Web UI — 设置页（字段标签/分组/网盘账号）。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- settings ---------- */
const FIELD_LABELS={
 tmdb_api_key:'TMDB API Key',tmdb_base_url:'TMDB 反代地址',tmdb_language:'TMDB 语言',
 tmdb_rate_ms:'TMDB 请求间隔（毫秒）',cloud_write_enabled:'启用写路径（归档/解锁/转存）',
 auto_unlock:'自动解锁（关掉后只发通知，不花积分）',unlock_daily_max:'每日解锁上限（0 暂停）',
 unlock_max_per_run:'单轮解锁上限（0 暂停）',hdhaven_direct_max_points:'HDHaven 直达解锁积分上限',
 re0_direct_max_points:'影巢直达解锁积分上限',checkin_time:'每日签到时刻',
 pt_checkin_time:'PT 签到时刻',tg_bot_token:'Bot Token',tg_admin_id:'机器人管理员 ID（逗号分隔）',
 tg_poll_enabled:'启用收链接转存机器人',ai_base_url:'AI 接口地址（Base URL）',ai_model:'AI 模型',
 ai_api_key:'AI API Key',p115_cookie:'115 登录令牌（Cookie）',
 guangya_session:'光鸭登录令牌',p123_token:'123 登录令牌',
 opensubtitles_api_key:'OpenSubtitles API Key',qb_url:'qB 地址',qb_username:'qB 用户名',
 qb_password:'qB 密码',media_auto_scan_hours:'自动扫描间隔（小时，0 关闭）',
 scan_warm_guangya_cache:'扫描后预热光鸭路径缓存（首播免冷列目录）',
 scan_warm_115_cache:'扫描后预热 115 路径缓存（每轮至多 50 目录，只解析不取直链）',
 server_name:'服务器名称',log_retention_days:'日志保留天数',
 media_missing_min_interval_minutes:'缺失删除两轮最小间隔（分钟，0 关闭）',media_missing_delete_paused:'暂停缺失计数/删除（排查 mass-missing 时开）',qb_archive_enabled:'下载完成自动归档（先上云 115 再归档）',backup_keep:'备份保留份数',media_url:'媒体库（Tesea）地址（留空=同主机 8320）',
 checkin_enabled:'每日自动签到',p115_checkin_enabled:'115 自动签到（枫叶）',
 re0_checkin_enabled:'影巢自动签到',pt_free_first:'PT 搜索免费优先',
 prefetch_next_episode:'播放预热：播放成功后后台预取同剧下一集直链',archive_api_115:'115 归档走 115 API',
 archive_api_guangya:'光鸭归档走光鸭 API',
 candidate_score_weight_resolution:'分辨率权重',candidate_score_weight_size:'大小权重',
 candidate_score_weight_source:'来源权重',candidate_score_weight_subtitle:'字幕权重',
 candidate_source_priority:'来源优先级（逗号分隔，越靠前越优先）',subs_poll_interval_sec:'订阅轮询间隔（秒）',radar_channels:'雷达频道',
 radar_poll_interval_sec:'雷达轮询间隔（秒）',unlock_max_points_per_item:'单条积分上限（0 不限）',
 unlock_min_balance_reserve:'积分保留下限',daily_briefing_time:'每日简报时刻（HH:MM）',tg_chat_id:'Chat ID',tg_allowed_user_ids:'允许的命令用户（逗号分隔）',
 tg_notify_enabled:'启用 Telegram 通知（总开关）',tg_notify_daily_briefing:'每日追更简报',
 drive_min_interval_sec:'网盘请求最小间隔（秒，下限 0.3）',
 p115_target_dir:'115 目标目录',
 guangya_target_dir:'光鸭目标目录',p123_target_dir:'123 目标目录',p123_username:'123 用户名',
 hdhaven_api_base:'HDHaven API 基址',jying_host:'聚影接口地址',re0_api_base:'影巢接口地址',re0_username:'影巢用户名',url_cache_expire:'直链缓存时长（秒，默认 259200=3 天，到期前自动提前刷新）',ua_strategy:'UA 策略',
 guangya_access_token:'光鸭访问令牌',
 guangya_refresh_token:'光鸭刷新令牌',hdhaven_access_token:'HDHaven 访问令牌',
 hdhaven_app_key:'HDHaven 应用密钥',
 jying_token:'聚影令牌',
 re0_password:'影巢密码',re0_session:'影巢登录会话'};
const FIELD_DEFAULTS={candidate_score_weight_resolution:'40',candidate_score_weight_subtitle:'20',
 candidate_score_weight_size:'15',candidate_score_weight_source:'25',
 candidate_source_priority:'hdhaven,re0,jying,radar',daily_briefing_time:'09:00',
 checkin_time:'06:30',pt_checkin_time:'07:30',guangya_target_dir:'来自：分享',
 p115_target_dir:'sylink',p123_target_dir:'MyHaven',unlock_max_per_run:'3',media_auto_scan_hours:'24',subs_poll_interval_sec:'1800',drive_min_interval_sec:'0.35',media_missing_min_interval_minutes:'60'};
function fieldLabel(key){const m=/^pt_site_cookie_(\d+)$/.exec(key);
 return m?'PT 站点 '+m[1]+' 登录 Cookie':(FIELD_LABELS[key]||'其他设置')}
const BOOL_KEYS=new Set(['cloud_write_enabled','auto_unlock','tg_poll_enabled',
 'scan_warm_guangya_cache','scan_warm_115_cache','qb_archive_enabled','checkin_enabled',
 'p115_checkin_enabled','re0_checkin_enabled','pt_free_first',
 'prefetch_next_episode','archive_api_115','archive_api_guangya',
 'tg_notify_enabled','tg_notify_daily_briefing','media_missing_delete_paused']);
/* Bool settings whose backend default is ON: unset shows 开. */
const BOOL_DEFAULT_ON=new Set(['scan_warm_guangya_cache','scan_warm_115_cache','checkin_enabled','tg_notify_daily_briefing',
 'p115_checkin_enabled','re0_checkin_enabled','pt_free_first',
 'prefetch_next_episode','archive_api_115','archive_api_guangya']);
/* Mirror backend boolx.Parse: 1/true/yes/y/on/t vs 0/false/no/n/off/f,
   anything else falls back to the setting's default. */
function parseBoolSetting(key,value){
 const v=String(value??'').trim().toLowerCase();
 if(['1','true','yes','y','on','t'].includes(v))return true;
 if(['0','false','no','n','off','f'].includes(v))return false;
 return BOOL_DEFAULT_ON.has(key)}
const SECRET_KEYS=new Set(['tmdb_api_key','tg_bot_token','ai_api_key','p115_cookie',
 'guangya_session','p123_token','opensubtitles_api_key','qb_password']);
const SETTING_GROUPS=[
 ['常用',[['网盘账号',[]],
  ['媒体服务端（自建）',['server_name','media_auto_scan_hours','media_missing_min_interval_minutes','media_missing_delete_paused','scan_warm_guangya_cache','scan_warm_115_cache']]]],
 ['通知',[['通知',['tg_bot_token','tg_chat_id','tg_allowed_user_ids','tg_poll_enabled','tg_admin_id','tg_notify_enabled','tg_notify_daily_briefing']]]],
 ['媒体服务端',[['媒体服务',['tmdb_api_key','tmdb_base_url','tmdb_language','tmdb_rate_ms','ai_base_url','ai_model','ai_api_key','opensubtitles_api_key']],
  ['播放',['ua_strategy','url_cache_expire','drive_min_interval_sec','prefetch_next_episode','hdhaven_direct_max_points','re0_direct_max_points']]]],
 ['网盘与转存',[['归档触发（轮询）',['cloud_write_enabled','archive_api_guangya','archive_api_115']],
  ['下载器',['qb_url','qb_username','qb_password','qb_archive_enabled']]]],
 ['系统与维护',[['账户与安全',[]],['授权',[]],
  ['系统',['backup_keep','media_url']]]]];
function settingRow(key,entry){
 const secret=SECRET_KEYS.has(key)||(entry&&entry.secret);
 const row=el('div','setting-row');
 const label=el('label','',esc(fieldLabel(key)));label.htmlFor='set-'+key;
 let input;
 if(BOOL_KEYS.has(key)){input=el('select');input.innerHTML='<option value="1">开</option><option value="0">关</option>';
  input.value=parseBoolSetting(key,entry?entry.value:'')?'1':'0'}
 else{input=el('input');input.type=secret?'password':'text';
  input.value=secret?'':((entry&&entry.value)||FIELD_DEFAULTS[key]||'');
  input.placeholder=secret?(entry&&entry.has_value?'已设置，留空不改':'未设置'):''}
 input.id='set-'+key;input.dataset.settingKey=key;input.dataset.secret=secret?'1':'';
 input.dataset.original=secret?'':input.value;
 const badge=secret?el('span','badge '+(entry&&entry.has_value?'badge-ok':'badge-muted'),
  entry&&entry.has_value?'已设置':'未设置'):null;
 row.append(label,input);if(badge)row.append(badge);return row;
}
async function saveSettingsIn(root){
 const inputs=[...root.querySelectorAll('[data-setting-key]')];
 let saved=0;
 for(const input of inputs){
  if(input.dataset.secret&&!input.value)continue;
  if(!input.dataset.secret&&input.value===input.dataset.original)continue;
  invalidateSettings();
  await api('/api/settings/'+encodeURIComponent(input.dataset.settingKey),
   {method:'PUT',body:JSON.stringify({value:input.value,secret:!!input.dataset.secret})});
  saved++;if(input.dataset.secret)input.value='';else input.dataset.original=input.value}
 toast(saved?'已保存 '+saved+' 项':'未修改');
}
function panBlock(name,key,entry,drive,state){
 const logged=state?state.logged:(entry&&entry.has_value);
 const c=el('div','pan-block');
 c.innerHTML=`<div class="pan-head"><h3>${esc(name)}</h3>
  <span class="badge ${logged?'badge-ok':'badge-muted'}">${state?state.label:(logged?'已登录':'未设置')}</span></div>`;
 const row=el('div','btn-row');
 const test=opBtn('测试连接',async()=>{test.disabled=true;test.textContent='测试中…';
  try{const r=await api('/api/cloud/test',{method:'POST',body:JSON.stringify({drive})});
   toast(r.message||(r.ok?name+' 连接正常':name+' 连接异常'))}
  catch(e){toastError(e.message)}test.disabled=false;test.textContent='测试连接'});
 row.append(test);
 c.append(row);
 const paste=el('div','pan-paste');paste.innerHTML='<h4>粘贴令牌</h4>';
 paste.append(settingRow(key,entry));c.append(paste);return c;
}
async function settingsPage(){
 const body=await shell('设置');if(!body)return;
 const tools=el('div','card settings-tools');
 tools.innerHTML=`<div class="toolbar" style="margin:0"><input type="search" id="settings-search"
  placeholder="按名称、说明或键名搜索，如 tmdb / 解锁 / 通知" style="flex:1;min-width:200px" aria-label="搜索设置">
  <span class="muted small" id="settings-search-count" role="status"></span></div>`;
 body.append(tools);
 const anchor=el('nav','settings-anchor-bar');anchor.setAttribute('aria-label','设置分组导航');
 SETTING_GROUPS.forEach(([gname],i)=>{const a=el('a','',gname);a.href='#settings-group-'+i;anchor.append(a)});
 body.append(anchor);
 const entries=await loadSettings();
 const me=await api('/api/auth/me').catch(()=>({username:''}));
 const byKey={};entries.forEach(e=>byKey[e.key]=e);
 const known=new Set();
 SETTING_GROUPS.forEach(([gname,sections],gi)=>{
  const group=el('div','settings-group');group.id='settings-group-'+gi;
  group.append(el('h2','settings-group-title',gname));
  for(const[sname,keys]of sections){
   const card=el('div','card settings-section');card.innerHTML=`<h2>${esc(sname)}</h2>`;
   if(sname==='网盘账号'){
    card.append(panBlock('115 网盘','p115_cookie',byKey.p115_cookie,'p115'));
    const gyLogged=!!(byKey.guangya_session?.has_value||byKey.guangya_access_token?.has_value||byKey.guangya_refresh_token?.has_value);
    card.append(panBlock('光鸭云盘','guangya_session',byKey.guangya_session,'guangya',
     {logged:gyLogged,label:gyLogged?'已登录':'未设置'}));
    const p123Logged=!!byKey.p123_token?.has_value;
    const p123Account=!!byKey.p123_username?.value;
    card.append(panBlock('123 云盘','p123_token',byKey.p123_token,'p123',
     {logged:p123Logged,label:p123Logged?'已登录':p123Account?'已保存账号':'未设置'}));
    ['p115_cookie','guangya_session','guangya_access_token','guangya_refresh_token',
     'p123_token','p123_username'].forEach(k=>known.add(k));
   }else if(sname==='授权'){
    card.append(recCard('授权','<span class="badge badge-ok">内置社区授权</span><span>永久全功能</span>'));
   }else if(sname==='账户与安全'){
    const form=el('div','account-form');
    form.innerHTML=`
     <div class="setting-row"><label for="acct-username">管理员用户名</label>
      <input id="acct-username" type="text" autocomplete="username" value="${esc(me.username||'')}"></div>
     <div class="setting-row"><label for="acct-current">当前密码</label>
      <input id="acct-current" type="password" autocomplete="current-password"></div>
     <div class="setting-row"><label for="acct-new">新密码（至少 8 位，留空不改）</label>
      <input id="acct-new" type="password" autocomplete="new-password"></div>
     <div class="setting-row"><label for="acct-confirm">确认新密码</label>
      <input id="acct-confirm" type="password" autocomplete="new-password"></div>`;
    const row=el('div','btn-row');
    const save=opBtn('保存账户设置',async()=>{
     const username=form.querySelector('#acct-username').value.trim();
     const cur=form.querySelector('#acct-current').value;
     const nw=form.querySelector('#acct-new').value;
     const cf=form.querySelector('#acct-confirm').value;
     if(!cur){toast('请输入当前密码');return}
     if(nw&&nw.length<8){toast('新密码至少 8 位');return}
     if(nw!==cf){toast('两次新密码不一致');return}
     save.disabled=true;
     try{const r=await api('/api/auth/credentials',{method:'POST',body:JSON.stringify({
       username,current_password:cur,new_password:nw,confirm_password:cf})});
      localStorage.setItem('username',r.username||username);
      form.querySelector('#acct-current').value='';
      form.querySelector('#acct-new').value='';
      form.querySelector('#acct-confirm').value='';
      toast('已保存，其他会话已退出')}
     catch(e){toastError(e.message)}save.disabled=false},'btn-primary');
    row.append(save);form.append(row);card.append(form);
   }
   for(const k of keys){known.add(k);card.append(settingRow(k,byKey[k]))}
   if(sname==='系统'){const row=el('div','btn-row');
    row.append(opBtn('备份与恢复',()=>location.href='/backup'),
     opBtn('立即备份',()=>location.href='/backup'));card.append(row)}
   if(card.querySelector('[data-setting-key]')){
    const saveRow=el('div','btn-row');
    const save=opBtn('保存'+sname+'设置',async()=>{save.disabled=true;
     try{await saveSettingsIn(card)}catch(e){toastError(e.message)}save.disabled=false},'btn-primary');
    saveRow.append(save);card.append(saveRow)}
   group.append(card)}
  body.append(group)});
 const INTERNAL_KEY=/^(emby_url|emby_api_key|tg_notify_fail_302|tg_notify_proxy_start|transfer_|p115_offline|guangya_offline_dir|p123_offline_dir|hdhaven_app_id|jying_username|log_level|subs_interval_sec|sched_|media_auto_scan_(last|next)|checkin_brief_sent|daily_briefing_sent|image_stats_cache|maintenance_|license_|p115_(check_|login_at)|staging_|tg_link_bot_(last|recent)|jying_login_cooldown|hdhaven_oauth_(state|verifier)|guangya_(device_id|smid|token_expires)|server_id|media_server_id|last_backup_at|checkin_(hour|minute)|unlock_per_run_max|web_username|ui_theme|default_pan|offline_pan|tg_allowed_users|tg_link_bot_enabled|radar_(channels|channel_names|dead_channels|interval_sec|state)|p115_(app_slot|userid|min_interval_sec)|hdhaven_oauth_redirect|re0_bound_user)/;
 const SUBS_KEYS=new Set(['auto_unlock','unlock_daily_max','unlock_max_per_run','unlock_max_points_per_item','unlock_min_balance_reserve','daily_briefing_time','subs_poll_interval_sec','radar_poll_interval_sec','checkin_enabled','p115_checkin_enabled','re0_checkin_enabled','checkin_time','pt_checkin_time','guangya_target_dir','p115_target_dir','p123_target_dir','candidate_score_weight_resolution','candidate_score_weight_subtitle','candidate_score_weight_size','candidate_score_weight_source','candidate_source_priority','hdhaven_api_base','jying_host','re0_api_base','re0_username','p123_username']);
 const rest=entries.filter(e=>!known.has(e.key)&&!SUBS_KEYS.has(e.key)&&!e.secret&&!INTERNAL_KEY.test(e.key));
 if(rest.length){const card=el('div','card settings-section');card.innerHTML='<h2>其他</h2>';
  rest.forEach(e=>card.append(settingRow(e.key,e)));
  const saveRow=el('div','btn-row');
  saveRow.append(opBtn('保存其他设置',()=>saveSettingsIn(card).catch(e=>toastError(e.message)),'btn-primary'));
  card.append(saveRow);body.append(card)}
 const secrets=entries.filter(e=>e.secret&&!known.has(e.key)&&!INTERNAL_KEY.test(e.key));
 if(secrets.length){const card=el('div','card settings-section');card.innerHTML='<h2>登录态</h2>';
  const list=el('div','list');
  secrets.forEach(e=>list.append(recCard(fieldLabel(e.key),
   `<span class="badge ${e.has_value?'badge-ok':'badge-muted'}">${e.has_value?'已登录':'未设置'}</span>`)));
  card.append(list);body.append(card)}
 const searchInput=tools.querySelector('#settings-search');
 searchInput.addEventListener('input',()=>{
  const q=searchInput.value.trim().toLowerCase();let shown=0;
  document.querySelectorAll('.setting-row').forEach(row=>{
   const hit=!q||row.textContent.toLowerCase().includes(q);
   row.style.display=hit?'':'none';if(hit)shown++});
  tools.querySelector('#settings-search-count').textContent=q?shown+' 项':''});
}

