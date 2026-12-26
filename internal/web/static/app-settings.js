'use strict';
/* Tesea Web UI — 设置页（字段标签/分组/网盘账号）。
   Split from app.js (2026-12-15): classic scripts loaded in
   order (core first, router last), sharing one global scope;
   concatenation in load order equals the old app.js. */
/* ---------- settings ---------- */
const FIELD_LABELS={
 tmdb_api_key:'TMDB API Key',tmdb_base_url:'TMDB 域名（反代地址，留空官方）',tmdb_language:'TMDB 语言',
 tmdb_rate_ms:'TMDB 请求间隔（毫秒）',cloud_write_enabled:'启用写路径（归档/解锁/转存）',
 auto_unlock:'自动解锁（关掉后只发通知，不花积分）',unlock_daily_max:'每日解锁上限（0 暂停）',
 unlock_max_per_run:'单轮解锁上限（0 暂停）',hdhaven_direct_max_points:'HDHaven 直达解锁积分上限',
 checkin_time:'每日签到时刻',
 pt_checkin_time:'PT 签到时刻',tg_bot_token:'Bot Token',tg_admin_id:'机器人管理员 ID（逗号分隔）',
 tg_poll_enabled:'启用收链接转存机器人',ai_base_url:'AI 接口地址（Base URL）',ai_model:'AI 模型',
 ai_api_key:'AI API Key',p115_cookie:'115 登录令牌（Cookie）',
 guangya_session:'光鸭登录令牌',
 opensubtitles_api_key:'OpenSubtitles API Key',qb_url:'qB 地址',qb_username:'qB 用户名',
 qb_password:'qB 密码',media_auto_scan_hours:'自动扫描间隔（小时，0 关闭）',
 scan_warm_guangya_cache:'扫描后预热光鸭路径缓存（首播免冷列目录）',
 scan_warm_115_cache:'扫描后预热 115 路径缓存（每轮至多 50 目录，只解析不取直链）',
 server_name:'服务器名称',log_retention_days:'日志保留天数',
 media_missing_min_interval_minutes:'缺失删除两轮最小间隔（分钟，0 关闭）',media_missing_delete_paused:'暂停缺失计数/删除（排查 mass-missing 时开）',media_missing_integrity_gate:'缺失删除完整性闸（复枚举指纹一致才计数/删除）',qb_archive_enabled:'下载完成自动归档（先上云 115 再归档）',backup_keep:'备份保留份数',media_url:'媒体库（Tesea）地址（留空=同主机 8320）',
 checkin_enabled:'每日自动签到',p115_checkin_enabled:'115 自动签到（枫叶）',
 pt_enabled:'启用 PT（搜索/订阅轮询/签到/推送）',pt_free_first:'PT 搜索免费优先',
 prefetch_next_episode:'播放预热：播放成功后后台预取同剧下一集直链',archive_api_115:'115 归档走 115 API',
 archive_api_guangya:'光鸭归档走光鸭 API',
 candidate_score_weight_resolution:'分辨率权重',candidate_score_weight_size:'体积权重',
 candidate_score_weight_release_type:'资源类型权重',candidate_score_weight_dolby_vision:'杜比视界权重',
 candidate_score_weight_dynamic_range:'动态范围权重',candidate_score_weight_codec:'视频编码权重',
 candidate_wash_multi_version:'启用多版本共存',candidate_wash_profiles:'权重洗版配置方案',
 candidate_wash_active:'当前权重洗版配置',
 candidate_score_weight_source:'来源权重',candidate_score_weight_subtitle:'字幕权重',
 candidate_source_priority:'来源优先级（逗号分隔，越靠前越优先）',subs_poll_interval_sec:'订阅轮询间隔（秒）',hot_auto_subscribe_min_rating:'热播榜单最低评分（投票≥20时）',radar_channels:'雷达频道',
 radar_poll_interval_sec:'雷达轮询间隔（秒）',unlock_max_points_per_item:'单条积分上限（0 不限）',
 unlock_min_balance_reserve:'积分保留下限',daily_briefing_time:'每日简报时刻（HH:MM）',tg_chat_id:'Chat ID',tg_allowed_user_ids:'允许的命令用户（逗号分隔）',
 tg_notify_enabled:'启用 Telegram 通知（总开关）',tg_notify_daily_briefing:'每日追更简报',
 tg_watch_enabled:'启用 TG 账号监听转发',tg_watch_api_id:'TG 监听 api_id（my.telegram.org）',
 tg_watch_api_hash:'TG 监听 api_hash',tg_watch_rate_per_min:'TG 监听每分钟最多处理链接数',
 drive_min_interval_sec:'网盘请求最小间隔（秒，下限 0.3）',
 p115_target_dir:'115 转存落点（最近接收）',p115_recycle_password:'115 回收站安全密钥（6 位，12 小时清空用）',
 guangya_target_dir:'光鸭目标目录',
 hdhaven_api_base:'HDHaven API 基址',jying_host:'聚影接口地址',url_cache_expire:'直链缓存时长（秒，默认 259200=3 天，到期前自动提前刷新）',ua_strategy:'UA 策略',
 guangya_access_token:'光鸭访问令牌',
 guangya_refresh_token:'光鸭刷新令牌',hdhaven_access_token:'HDHaven 访问令牌',
 hdhaven_app_key:'HDHaven 应用密钥',
 jying_token:'聚影令牌（解锁用）',jying_api_key:'聚影个人 API Key（查询/签到）',
 archive_confidence_threshold:'归档匹配置信度阈值（0-1）',collection_auto_backfill:'合集自动补全成员',media_runtime_backfill_enabled:'时长回填（自动补齐未知时长）',media_people_backfill_enabled:'演员表回填（自动补齐演员表与海报）',emby_hide_music_library:'Emby 隐藏音乐库（音乐走 8360）',
 mappings_json:'目录映射（JSON 数组）',media_guangya_api_bases:'光鸭 API 基址（逗号分隔）',
 media_guangya_mount_prefix:'光鸭挂载路径前缀',media_p115_api_bases:'115 API 基址（逗号分隔）',
 media_p115_mount_prefix:'115 挂载路径前缀',opensubtitles_password:'OpenSubtitles 密码',
 opensubtitles_username:'OpenSubtitles 用户名',pt_min_seeders:'PT 最少做种数',
 qb_archive_retry_max:'qB 归档重试上限',qb_archive_task_id:'qB 归档任务 ID',
 qb_download_dir:'qB 下载目录',qb_poll_interval_sec:'qB 轮询间隔（秒）',
 subtitle_daily_max:'字幕每日补全上限',subtitle_interval_sec:'字幕补全间隔（秒）',
 subtitle_languages:'字幕语言（逗号分隔）',subtitle_provider:'字幕来源',ua_fixed:'固定 UA（UA 策略为固定时）',media_missing_settle_hours:'缺失删除延迟结算（小时，默认24）',login_alert_enabled:'网盘掉登录 TG 告警',notify_batch_enabled:'通知 5 秒聚批防刷屏',notify_template:'通知模板（{title} {count} {time}）',archive_subtitle_only:'仅归档字幕模式（不动视频）',open_api_key:'API Token（Open API 密钥，留空关闭）',
 startup_delay_sec:'延时启动（秒，后台任务延时，0 不延时）',file_manager_root:'文件管理根目录（留空=媒体库根，须在库根内）',
 http_proxy_url:'HTTP 代理（留空用环境变量，内网地址不走代理）',public_url:'公网地址（通知链接用，如 https://nas.example:8220）',
 tmdb_image_base_url:'TMDB 图片域名（留空 https://image.tmdb.org）',
 wechat_notify_enabled:'启用微信通知（企业微信群机器人）',wechat_webhook_url:'企业微信 Webhook 地址',
 onepush_notify_enabled:'启用 OnePush 通知',onepush_provider:'OnePush 渠道（custom/bark/serverchan/pushplus）',
 onepush_url:'OnePush 地址（custom 模板含 {title} {content}；bark 填基址）',onepush_token:'OnePush Token / SendKey',
 notify_event_archive:'归档通知',notify_event_subs:'订阅通知',notify_event_sync:'同步任务完成通知',
 ui_theme:'主题外观',ui_dark_style:'暗色主题风格',ui_color_style:'全站色彩风格',
 guest_enabled:'开启访客用户',guest_username:'访客用户名',
 search_tokenized:'启用分词搜索',search_similarity_enabled:'启用相似度匹配',
 search_tmdb_persist:'启用 TMDB 信息持久化',search_cache_hours:'搜索缓存有效期（小时）',
 search_rules_cron:'规则自动更新 Cron 表达式',
 media_auto_classify_enabled:'自动归类（按元数据把影视分到对应库）',
 media_music_scrape_enabled:'音乐刮削总开关',music_scrape_batch:'音乐刮削每分钟批次（10-200）',
 music_scrape_domestic_enabled:'音乐刮削国内源',music_scrape_foreign_enabled:'音乐刮削国外源',
 music_lyrics_prefetch_enabled:'歌词预取',music_avatar_enabled:'歌手头像刮削',
 music_source_priority:'音乐刮削来源优先级（domestic_first/foreign_first）',
 music_lyrics_source:'歌词来源（domestic_first/lrclib_first/domestic_only/lrclib_only）',
 music_compilation_scrape_enabled:'合辑刮削',music_src_netease_enabled:'音乐源：网易云',
 music_src_qq_enabled:'音乐源：QQ音乐',music_src_kugou_enabled:'音乐源：酷狗',
 music_src_itunes_enabled:'音乐源：iTunes',music_src_deezer_enabled:'音乐源：Deezer',
 music_src_musicbrainz_enabled:'音乐源：MusicBrainz',navidrome_enabled:'Navidrome/Subsonic 接口（8360）',
 };
const FIELD_DEFAULTS={candidate_score_weight_resolution:'40',candidate_score_weight_subtitle:'20',
 candidate_score_weight_size:'15',candidate_score_weight_source:'25',
 candidate_score_weight_release_type:'1',candidate_score_weight_dolby_vision:'1',
 candidate_score_weight_dynamic_range:'1',candidate_score_weight_codec:'1',candidate_wash_active:'默认配置',
 candidate_source_priority:'hdhaven,jying,radar',daily_briefing_time:'09:00',
 checkin_time:'06:30',pt_checkin_time:'07:30',guangya_target_dir:'来自：分享',
 p115_target_dir:'最近接收',unlock_max_per_run:'3',media_auto_scan_hours:'24',subs_poll_interval_sec:'1800',drive_min_interval_sec:'0.35',media_missing_min_interval_minutes:'60',tg_watch_rate_per_min:'10'};
function fieldLabel(key){const m=/^pt_site_cookie_(\d+)$/.exec(key);
 return m?'PT 站点 '+m[1]+' 登录 Cookie':(FIELD_LABELS[key]||'未命名设置')}
const BOOL_KEYS=new Set(['cloud_write_enabled','auto_unlock','tg_poll_enabled','tg_watch_enabled',
 'scan_warm_guangya_cache','scan_warm_115_cache','qb_archive_enabled','checkin_enabled',
 'p115_checkin_enabled','pt_enabled','pt_free_first',
 'prefetch_next_episode','archive_api_115','archive_api_guangya',
 'tg_notify_enabled','tg_notify_daily_briefing','wechat_notify_enabled','onepush_notify_enabled','notify_event_archive','notify_event_subs','notify_event_sync','guest_enabled','media_missing_delete_paused','media_missing_integrity_gate','collection_auto_backfill','media_runtime_backfill_enabled','media_people_backfill_enabled','emby_hide_music_library','candidate_wash_multi_version','login_alert_enabled','notify_batch_enabled','archive_subtitle_only','media_auto_classify_enabled','media_music_scrape_enabled','music_scrape_domestic_enabled','music_scrape_foreign_enabled','music_lyrics_prefetch_enabled','music_avatar_enabled','music_compilation_scrape_enabled','music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled','music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled','navidrome_enabled']);
/* Bool settings whose backend default is ON: unset shows 开. */
const BOOL_DEFAULT_ON=new Set(['notify_event_archive','notify_event_subs','scan_warm_guangya_cache','scan_warm_115_cache','tg_notify_enabled','tg_notify_daily_briefing','tg_watch_enabled',
 'pt_free_first',
 'prefetch_next_episode','archive_api_115','archive_api_guangya','collection_auto_backfill','media_runtime_backfill_enabled','media_people_backfill_enabled','emby_hide_music_library','media_missing_integrity_gate','candidate_wash_multi_version','login_alert_enabled','notify_batch_enabled','search_similarity_enabled','media_auto_classify_enabled','media_music_scrape_enabled','music_scrape_domestic_enabled','music_scrape_foreign_enabled','music_lyrics_prefetch_enabled','music_avatar_enabled','music_compilation_scrape_enabled','music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled','music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled','navidrome_enabled']);
/* Mirror backend boolx.Parse: 1/true/yes/y/on/t vs 0/false/no/n/off/f,
   anything else falls back to the setting's default. */
function parseBoolSetting(key,value){
 const v=String(value??'').trim().toLowerCase();
 if(['1','true','yes','y','on','t'].includes(v))return true;
 if(['0','false','no','n','off','f'].includes(v))return false;
 /* Garbage stored value: PT fails closed (never show/save ON
    from an unparsable value); others keep backend default. */
 if(v&&key==='pt_enabled')return false;
 return BOOL_DEFAULT_ON.has(key)}
const SECRET_KEYS=new Set(['tmdb_api_key','tg_bot_token','ai_api_key','p115_cookie',
 'p115_recycle_password','guangya_session','guangya_access_token','guangya_refresh_token',
 'opensubtitles_api_key','opensubtitles_password','qb_password','hdhaven_app_key',
 'hdhaven_access_token','jying_token','jying_api_key','http_proxy_url','wechat_webhook_url','onepush_token','open_api_key','tg_watch_api_hash']);
const SETTING_GROUPS=[
 ['常规设置',[['常用设置',['startup_delay_sec','file_manager_root','http_proxy_url','public_url','tmdb_base_url','tmdb_image_base_url','open_api_key']],
  ['网盘账号',['p115_recycle_password','guangya_access_token','guangya_refresh_token']],
  ['媒体服务端（自建）',['server_name','media_auto_scan_hours','media_missing_min_interval_minutes','media_missing_delete_paused','media_missing_integrity_gate','media_missing_settle_hours','scan_warm_guangya_cache','scan_warm_115_cache','collection_auto_backfill','media_runtime_backfill_enabled','media_people_backfill_enabled','emby_hide_music_library','media_auto_classify_enabled','mappings_json']]]],
 ['通知',[['Telegram设置',['tg_notify_enabled','tg_bot_token','tg_chat_id','tg_allowed_user_ids','tg_poll_enabled','tg_admin_id','tg_watch_enabled','tg_watch_api_id','tg_watch_api_hash','tg_watch_rate_per_min']],
  ['微信设置',['wechat_notify_enabled','wechat_webhook_url']],
  ['OnePush设置',['onepush_notify_enabled','onepush_provider','onepush_url','onepush_token']],
  ['通知事件',['notify_event_archive','notify_event_subs','notify_event_sync','login_alert_enabled','notify_batch_enabled','notify_template']]]],
 ['外观主题',[['主题外观',[]]]],
 ['媒体服务端',[['媒体服务',['tmdb_api_key','tmdb_language','tmdb_rate_ms','ai_base_url','ai_model','ai_api_key','opensubtitles_api_key','opensubtitles_username','opensubtitles_password','subtitle_provider','subtitle_languages','subtitle_daily_max','subtitle_interval_sec']],
  ['音乐（8360）',['media_music_scrape_enabled','music_scrape_batch','music_scrape_domestic_enabled','music_scrape_foreign_enabled','music_lyrics_prefetch_enabled','music_avatar_enabled','music_source_priority','music_lyrics_source','music_compilation_scrape_enabled','music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled','music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled','navidrome_enabled','emby_hide_music_library']],
  ['播放',['ua_strategy','ua_fixed','url_cache_expire','drive_min_interval_sec','prefetch_next_episode','hdhaven_direct_max_points','media_p115_mount_prefix','media_p115_api_bases','media_guangya_mount_prefix','media_guangya_api_bases']]]],
 ['网盘与转存',[['归档触发（轮询）',['cloud_write_enabled','archive_api_guangya','archive_api_115','archive_subtitle_only']],
  ['下载器',['qb_url','qb_username','qb_password','qb_archive_enabled','qb_poll_interval_sec','qb_archive_retry_max','qb_archive_task_id','qb_download_dir']]]],
 ['资源站与雷达',[['HDHaven',['hdhaven_app_key','hdhaven_access_token','hdhaven_api_base']],
  ['聚影与雷达',['jying_api_key','jying_token','jying_host','radar_channels']],
  ['PT',['pt_free_first','pt_min_seeders']]]],
 ['系统与维护',[['账号与安全',[]],
  ['系统',['backup_keep','log_retention_days','media_url']]]]];
/* Keys rendered on other pages, not this one: 追更设置
   (app-subs.js sections) plus the 权重洗版/签到时刻 keys it
   also owns. Everything else labeled is grouped above or
   special-rendered （网盘账号/主题/访客）. */
const SUBS_KEYS=new Set(['auto_unlock','unlock_daily_max','unlock_max_per_run','unlock_max_points_per_item','unlock_min_balance_reserve','tg_notify_daily_briefing','daily_briefing_time','subs_poll_interval_sec','radar_poll_interval_sec','checkin_enabled','p115_checkin_enabled','checkin_time','pt_checkin_time','guangya_target_dir','p115_target_dir','candidate_score_weight_resolution','candidate_score_weight_subtitle','candidate_score_weight_size','candidate_score_weight_source','candidate_score_weight_release_type','candidate_score_weight_dolby_vision','candidate_score_weight_dynamic_range','candidate_score_weight_codec','candidate_wash_multi_version','candidate_wash_profiles','candidate_wash_active','candidate_source_priority','hot_auto_subscribe_min_rating','pt_enabled']);
/* 设置搜索索引自动生成（不再手写跨页词表）：索引 = FIELD_LABELS
   ∪ SETTING_GROUPS ∪ SUBS_KEYS ∪ 后端 entries，新增字段只要
   加了标签/分组/落库，搜索立刻能命中（key、中文名、所在页）。
   跨页归类按 key 前缀/归属自动判定；本页分组内的键已由 DOM
   行搜索覆盖，不重复建行。手写只剩页面级别名（无对应键的
   页面入口）。 */
function settingsKeyPage(key){
 if(key.startsWith('candidate_'))return['权重洗版','/meta-weight'];
 if(key.startsWith('search_')||key.endsWith('_confidence_threshold'))
  return['通用配置','/archive-settings'];
 if(key==='checkin_time'||key==='pt_checkin_time')return['签到','/checkin'];
 if(key==='pt_enabled')return['PT','/pt'];
 if(/^pt_site_cookie_\d+$/.test(key))return['PT 站点设置','/pt?tab=settings'];
 if(key.startsWith('ui_'))return['外观主题','/settings#settings-group-2'];
 if(key.startsWith('guest_'))return['账号与安全','/settings#settings-group-6'];
 if(SUBS_KEYS.has(key))return['追更设置','/subs?tab=settings'];
 return null}
function buildSettingsSearchIndex(entries){
 const grouped=new Set();
 SETTING_GROUPS.forEach(([,sections])=>sections.forEach(([,keys])=>
  keys.forEach(k=>grouped.add(k))));
 const keys=new Set([...Object.keys(FIELD_LABELS),...grouped,
  ...SUBS_KEYS,...(entries||[]).map(e=>e.key)]);
 const index=[];
 keys.forEach(key=>{
  if(grouped.has(key))return; /* 本页 DOM 行已可搜 */
  const page=settingsKeyPage(key);
  if(!page)return; /* 无标签的内部键不进索引 */
  const label=fieldLabel(key);
  index.push({key,label,where:page[0],href:page[1],
   terms:(key+' '+label+' '+page[0]).toLowerCase()})});
 return index.sort((a,b)=>a.where.localeCompare(b.where,'zh')||
  a.label.localeCompare(b.label,'zh'))}
const SETTINGS_PAGE_ALIASES=[
 ['权重洗版','洗版 评分','/meta-weight'],
 ['通用配置（搜索设置）','通用配置 搜索设置','/archive-settings'],
 ['签到','签到状态 立即签到','/checkin'],
 ['追更设置','追更','/subs?tab=settings'],
 ['归档任务','归档刮削 任务管理 监控目录 固定映射','/tasks'],
 ['PT 站点与订阅','PT 站点 订阅','/pt?tab=settings'],
 ['频道雷达','雷达频道 Telegram 频道导入','/subs?tab=radar&ctab=channels'],
 ['字幕补全','字幕 扫描 补全','/subtitles'],
 ['qB归档记录','qB 下载 归档记录','/downloads']];
function settingRow(key,entry){
 const secret=SECRET_KEYS.has(key)||(entry&&entry.secret);
 const row=el('div','setting-row');
 const label=el('label','',esc(fieldLabel(key)));label.htmlFor='set-'+key;
 let input,control;
 if(BOOL_KEYS.has(key)){
  /* 布尔项真开关靠右：左文右开关，不用开/关下拉。checkbox 的
     value 与 checked 同步为 1/0，saveSettingsIn 沿用原契约。 */
  const on=parseBoolSetting(key,entry?entry.value:'');
  const made=makeSwitch(on,fieldLabel(key));
  input=made.cb;control=made.sw;
  input.value=on?'1':'0';
  input.onchange=()=>{input.value=input.checked?'1':'0'};
  row.style.cssText='display:flex;flex-direction:row;align-items:center;gap:14px';
  label.style.flex='1';label.style.minWidth='0';
 }else{input=el('input');input.type=secret?'password':'text';
  input.value=secret?'':((entry&&entry.value)||FIELD_DEFAULTS[key]||'');
  input.placeholder=secret?(entry&&entry.has_value?'已设置，留空不改':'未设置'):'';
  control=input}
 input.id='set-'+key;input.dataset.settingKey=key;input.dataset.secret=secret?'1':'';
 input.dataset.original=secret?'':input.value;
 const badge=secret?el('span','badge '+(entry&&entry.has_value?'badge-ok':'badge-muted'),
   entry&&entry.has_value?'已设置':'未设置'):null;
 row.append(label,control);if(badge)row.append(badge);return row;
}
async function saveSettingsIn(root){
 const inputs=[...root.querySelectorAll('[data-setting-key]')];
 let saved=0;
 for(const input of inputs){
  if(input.disabled)continue;
  if(input.dataset.secret&&!input.value)continue;
  if(!input.dataset.secret&&input.value===input.dataset.original)continue;
  invalidateSettings();
  await api('/api/settings/'+encodeURIComponent(input.dataset.settingKey),
   {method:'PUT',body:JSON.stringify({value:input.value,secret:!!input.dataset.secret})});
  saved++;if(input.dataset.secret)input.value='';else input.dataset.original=input.value}
 toast(saved?'已保存 '+saved+' 项':'未修改');
}
/* 网盘登录徽标按后端 drive_health（探活判定）显示，不再只看
   登录态有没有填：过期 cookie 以前也显示「已登录」。
   health 缺失（状态接口失败/旧后端）时已填登录态只报
   「状态待确认」，不冒充已登录。 */
function driveHealthState(health,present){
 if(!health)return present?{label:'状态待确认',cls:'badge-warn'}:{label:'未设置',cls:'badge-muted'};
 switch(health.state){
  case 'ok':return{label:'已登录',cls:'badge-ok'};
  case 'expired':return{label:'登录已过期',cls:'badge-err'};
  case 'unconfigured':return{label:'未设置',cls:'badge-muted'};
  default:return{label:'状态待确认',cls:'badge-warn'}}}
function panBlock(name,key,entry,drive,state){
 const logged=state?state.logged:(entry&&entry.has_value);
 const cls=(state&&state.cls)||(logged?'badge-ok':'badge-muted');
 const c=el('div','pan-block');c.id='pan-'+drive;
 c.innerHTML=`<div class="pan-head"><h3>${esc(name)}</h3>
  <span class="badge ${cls}">${state?state.label:(logged?'已登录':'未设置')}</span></div>`;
 const row=el('div','btn-row');
 const test=opBtn('测试连接',async()=>{test.disabled=true;test.textContent='测试中…';
  try{const r=await api('/api/cloud/test',{method:'POST',body:JSON.stringify({drive})});
   toast(r.message||(r.ok?name+' 连接正常':name+' 连接异常'))}
  catch(e){toastError(e.message)}test.disabled=false;test.textContent='测试连接'});
 row.append(test);
 if(drive==='p115'){row.append(opBtn('扫码登录',()=>panQrLogin(c,'p115','115','用 115 手机 App 扫码确认登录')));row.append(opBtn('手机号登录',()=>panPhoneLogin(c)))}
 if(drive==='guangya'){row.append(opBtn('扫码登录',()=>panQrLogin(c,'guangya','光鸭','用光鸭 App 或微信扫码确认登录')));row.append(opBtn('手机号登录',()=>panSmsLogin(c)))}
 c.append(row);
 const paste=el('div','pan-paste');paste.innerHTML='<h4>粘贴令牌</h4>';
 paste.append(settingRow(key,entry));c.append(paste);return c;
}


/* 115 手机号/账号+密码登录；短信仅风控挑战时出现。落网页槽位。 */
function panPhoneLogin(block){
 let box=block.querySelector('.pan-phone');
 if(box){box.remove();return}
 box=el('div','pan-phone');block.append(box);
 box.innerHTML=`<div class="btn-row"><input type="tel" class="pan-phone-account" autocomplete="username" placeholder="手机号/账号" style="flex:1;min-width:0"></div>
  <div class="btn-row"><input type="password" class="pan-phone-pass" autocomplete="current-password" placeholder="密码" style="flex:1;min-width:0">
  <button class="btn btn-primary pan-phone-go" type="button">登录</button></div>
  <div class="btn-row pan-phone-sms" style="display:none"><input inputmode="numeric" autocomplete="one-time-code" class="pan-phone-code" placeholder="短信验证码" style="flex:1;min-width:0">
  <button class="btn btn-primary pan-phone-verify" type="button">验证登录</button></div>
  <p class="muted small pan-phone-msg">手机号+密码登录落 115 网页槽位，浏览器登录网页版可能顶掉；扫码为微信小程序槽位。</p>`;
 const account=box.querySelector('.pan-phone-account'),pass=box.querySelector('.pan-phone-pass'),
  go=box.querySelector('.pan-phone-go'),sms=box.querySelector('.pan-phone-sms'),
  code=box.querySelector('.pan-phone-code'),verify=box.querySelector('.pan-phone-verify'),
  msg=box.querySelector('.pan-phone-msg');let token='';
 const done=r=>{toast(r.msg||'115 登录成功');invalidateSettings();setTimeout(()=>location.reload(),600)};
 go.onclick=async()=>{go.disabled=true;msg.textContent='登录中…';
  try{const r=await api('/api/cloud/p115/phone/login',{method:'POST',body:JSON.stringify({account:account.value.trim(),password:pass.value})});
   pass.value='';
   if(r.status==='done')done(r);
   else if(r.status==='challenge'){token=r.token;sms.style.display='';msg.textContent=r.msg;code.focus();go.disabled=false}
   else{msg.textContent=r.msg||'登录失败';go.disabled=false}}
  catch(e){pass.value='';msg.textContent=e.message;go.disabled=false}};
 verify.onclick=async()=>{verify.disabled=true;msg.textContent='验证中…';
  try{const r=await api('/api/cloud/p115/phone/verify',{method:'POST',body:JSON.stringify({token,code:code.value.trim()})});
   if(r.status==='done')done(r);else{msg.textContent=r.msg||'验证失败';verify.disabled=false}}
  catch(e){msg.textContent=e.message;verify.disabled=false}};
 account.focus();
}
/* 光鸭手机号短信登录：获取验证码 → 填码登录，登录态服务端落库。 */
function panSmsLogin(block){
 let box=block.querySelector('.pan-sms');
 if(box){box.remove();return}
 box=el('div','pan-sms');block.append(box);
 box.innerHTML=`<div class="btn-row"><input class="input pan-sms-phone" inputmode="tel" autocomplete="tel" placeholder="手机号" style="flex:1;min-width:0">
  <button class="btn pan-sms-send" type="button">获取验证码</button></div>
  <div class="btn-row"><input class="input pan-sms-code" inputmode="numeric" autocomplete="one-time-code" placeholder="短信验证码" style="flex:1;min-width:0">
  <button class="btn btn-primary pan-sms-verify" type="button">登录</button></div>
  <p class="muted small pan-sms-msg"></p>`;
 const phone=box.querySelector('.pan-sms-phone'),code=box.querySelector('.pan-sms-code'),
  send=box.querySelector('.pan-sms-send'),verify=box.querySelector('.pan-sms-verify'),
  msg=box.querySelector('.pan-sms-msg');let token='';
 send.onclick=async()=>{send.disabled=true;msg.textContent='发送中…';
  try{const r=await api('/api/cloud/guangya/sms/send',{method:'POST',body:JSON.stringify({phone:phone.value.trim()})});
   token=r.token;msg.textContent=r.msg||'短信验证码已发送';code.focus();
   let left=60;send.textContent=left+'s 后重发';
   const t=setInterval(()=>{left--;if(left<=0||!box.isConnected){clearInterval(t);send.disabled=false;send.textContent='获取验证码'}else send.textContent=left+'s 后重发'},1000)}
  catch(e){msg.textContent=e.message;send.disabled=false}};
 verify.onclick=async()=>{if(!token){msg.textContent='请先获取短信验证码';return}
  verify.disabled=true;msg.textContent='登录中…';
  try{const r=await api('/api/cloud/guangya/sms/verify',{method:'POST',body:JSON.stringify({token,code:code.value.trim()})});
   if(r.status==='done'){toast(r.msg||'光鸭登录成功');invalidateSettings();setTimeout(()=>location.reload(),600)}
   else{msg.textContent=r.msg||'登录失败，请重试';verify.disabled=false}}
  catch(e){msg.textContent=e.message;verify.disabled=false}};
 phone.focus();
}
/* 网盘扫码登录（115 / 光鸭）：服务端轮询状态，确认后登录态
   直接落库，浏览器不接触登录态。 */
async function panQrLogin(block,drive,name,hint){
 let box=block.querySelector('.pan-qr');
 if(!box){box=el('div','pan-qr');block.append(box)}
 const gen=(box.dataset.gen=+box.dataset.gen+1||1);
 box.innerHTML='<p class="muted small">获取二维码中…</p>';
 let start;
 try{start=await api('/api/cloud/'+drive+'/qr/start',{method:'POST',body:'{}'})}
 catch(e){box.innerHTML='';toastError(e.message);return}
 if(+box.dataset.gen!==gen||!box.isConnected)return;
 box.innerHTML=`<img class="pan-qr-img" alt="${esc(name)} 登录二维码" src="${esc(start.image_url)}">
  <p class="muted small pan-qr-msg">${esc(hint)}${start.user_code?'（验证码 '+esc(start.user_code)+'）':''}</p>`;
 const msg=box.querySelector('.pan-qr-msg');
 const deadline=Date.now()+(start.expires_in||300)*1000;
 while(+box.dataset.gen===gen&&box.isConnected&&Date.now()<deadline){
  let r;
  try{r=await api('/api/cloud/'+drive+'/qr/status?token='+encodeURIComponent(start.token))}
  catch(e){await new Promise(res=>setTimeout(res,2000));continue}
  if(r.status==='done'){box.innerHTML='';toast(r.msg||name+' 登录成功');
   invalidateSettings();setTimeout(()=>location.reload(),600);return}
  if(r.status==='expired'||r.status==='error'){
   msg.textContent=r.msg||'二维码已失效，请重新扫码';return}
  msg.textContent=r.msg||'等待扫码…';
  if(start.poll_interval)await new Promise(res=>setTimeout(res,start.poll_interval*1000));
 }
 if(+box.dataset.gen===gen&&box.isConnected)msg.textContent='二维码已过期，请重新扫码';
}

/* 内置扩展状态总览（2026-12-18 由独立「扩展」页并入设置顶部：
   原页只是状态列表、「配置」跳回设置，与设置重复。状态在此
   一眼看全；本页分组靠顶部锚点栏到达，不再逐卡放「定位」
   按钮（2026-12-20 用户：多余）。 */
function extensionsStatusCard(entries,st){
 const present=(st&&st.login_state_present)||{},gates=(st&&st.gates)||{};
 const health=(st&&st.drive_health)||{};
 const byKey={};(entries||[]).forEach(e=>byKey[e.key]=e);
 const val=k=>(byKey[k]&&byKey[k].value)||'';
 const on=k=>parseBoolSetting(k,val(k));
 const badge=(ok,text,cls)=>`<span class="badge ${cls||(ok?'badge-ok':'badge-muted')}">${text}</span>`;
 const cap=n=>n>0?`直达上限 ${n} 分`:'付费候选等确认';
 const target=k=>val(k)?`转存目标 ${esc(val(k))}`:'转存目标未设置';
 const h115=driveHealthState(health.p115,present.p115_cookie);
 const hgy=driveHealthState(health.guangya,present.guangya_session);
 const healthMsg=h=>(h&&h.message&&h.state!=='ok'&&h.state!=='unconfigured')
  ?` · ${esc(h.message)}`:'';
 /* action: null 本页已有配置（无按钮）| ['打开',路径] 独立页；
    第 6 项为徽标样式覆盖（网盘登录健康用 badge-err/badge-warn） */
 const rows=[
  ['115 网盘',h115.cls==='badge-ok',h115.label,
   `${target('p115_target_dir')} · 签到${on('p115_checkin_enabled')?'开':'关'}${healthMsg(health.p115)}`,null,h115.cls],
  ['光鸭云盘',hgy.cls==='badge-ok',hgy.label,
   `${target('guangya_target_dir')}${healthMsg(health.guangya)}`,null,hgy.cls],
  ['HDHaven',present.hdhaven,present.hdhaven?'已登录':'未设置',
   `解锁来源 · ${cap(gates.hdhaven_direct_max_points||0)}`,null],
  ['聚影',present.jying,present.jying?'已登录':'未设置','解锁来源',null],
  ['qBittorrent',present.qb,present.qb?'已配置':'未设置',
   `下载归档${on('qb_archive_enabled')?'开':'关'}（先上云再归档）`,['打开','/downloads']],
  ['Telegram 通知/订阅',present.tg,present.tg?'已配置':'未设置',
   `入库通知${on('tg_notify_enabled')?'开':'关'} · 每日简报${on('tg_notify_daily_briefing')?'开':'关'} · 轮询${on('tg_poll_enabled')?'开':'关'}`,null],
  ['TMDB',present.tmdb,present.tmdb?'已配置':'未设置',
   '刮削 · 发现榜单 · 缺集总集数',null],
  ['OpenSubtitles',present.opensubtitles,
   present.opensubtitles?'已配置':'试搜可用 · 下载未配置',
   '字幕试搜免登录，下载需 API Key',['打开','/subtitles']],
  ['AI 助手',present.ai,present.ai?'已配置':'未设置',
   val('ai_model')?`模型 ${esc(val('ai_model'))}`:'名称识别与助手',['打开','/ai']],
 ];
 const unlockState=gates.unlock_paused?'已暂停':
  `开 · 每日上限 ${gates.unlock_daily_max} · 单轮 ${gates.unlock_max_per_run} · 今日已解锁 ${(st&&st.unlocks_today)??0}`;
 rows.push(['自动解锁',!gates.unlock_paused,gates.unlock_paused?'已暂停':'已开启',
  unlockState,['打开','/subs?tab=settings']]);
 rows.push(['云盘写路径',gates.write_enabled,gates.write_enabled?'已开启':'已关闭',
  '转存 · 归档 · 秒传',null]);
 const c=sectionCard('内置扩展');c.id='settings-extensions';
 c.classList.add('settings-section');
 const list=el('div','list');c.append(list);
 rows.forEach(([name,ok,state,detail,action,cls])=>{
  const ops=action?[opBtn(action[0],()=>{location.href=action[1]})]:undefined;
  const card=recCard(name,`${badge(ok,state,cls)}<span>${detail}</span>`,ops);
  card.classList.add('ext-status-row');list.append(card)});
 if(st&&st.error)c.append(errorState(st.error,()=>location.reload()));
 return c;
}

/* 环境体检（只读）：逐项绿/黄/红 + 修复提示，不改配置。 */
function envCheckBlock(){
 const wrap=el('div','env-check');
 const row=el('div','btn-row');
 const out=el('div','list');
 const run=async(quick,btn)=>{
  const orig=btn.textContent;btn.textContent='体检中…';btn.disabled=true;
  try{
   const r=await api('/api/system/env-check'+(quick?'?quick=1':''));
   out.innerHTML='';
   const badgeOf=st=>st==='ok'?['正常','badge-ok']:
    st==='error'?['异常','badge-err']:['注意','badge-warn'];
   const [olabel,ocls]=badgeOf(r.overall);
   const total=(r.items||[]).length;
   const head=recCard('环境与链路一键体检',
    `<span class="badge ${ocls}">${olabel}</span><span>已通过 ${r.counts?.ok??0} / ${total} 项 · ${esc(fmtTime(r.checked_at))}</span>`);
   head.classList.add('ext-status-row');out.append(head);
   (r.items||[]).forEach(it=>{
    const [label,cls]=badgeOf(it.status);
    const meta=`<span class="badge ${cls}">${label}</span><span>${esc(it.detail||'')}</span>`+
     (it.hint&&it.status!=='ok'?`<span>${esc(it.hint)}</span>`:'');
    const card=recCard(it.name,meta);
    card.classList.add('ext-status-row');out.append(card)});
  }catch(e){toastError(e.message)}
  btn.disabled=false;btn.textContent=orig==='环境体检'?'重新体检':orig};
 const quickBtn=opBtn('快速本地核验',()=>run(true,quickBtn));
 const btn=opBtn('重新体检',()=>run(false,btn));
 row.append(quickBtn,btn);wrap.append(row,out);return wrap;
}

/* 外观主题（截图 parity）：浅色/暗色/跟随系统 + 暗色风格
   深曜黑/经典深蓝 + 全站色彩风格。选择即时生效并存
   localStorage（shell 首帧）与 settings（跨设备默认值）。 */
function applyThemeChoice(mode,darkStyle,colorStyle){
 const eff=mode==='system'?(matchMedia('(prefers-color-scheme: light)').matches?'light':'dark'):mode;
 document.documentElement.dataset.theme=eff;
 document.documentElement.dataset.darkStyle=darkStyle;
 document.documentElement.dataset.colorStyle=colorStyle;
 localStorage.setItem('tesea-theme',mode);
 localStorage.setItem('tesea-dark-style',darkStyle);
 localStorage.setItem('tesea-color-style',colorStyle);
 const meta=document.querySelector('meta[name="theme-color"]');
 if(meta)meta.setAttribute('content',eff==='light'?'#f5f3ee':'#0a0c10')}
function themeCard(byKey){
 const wrap=el('div','theme-settings');
 let mode=(byKey.ui_theme&&byKey.ui_theme.value)||localStorage.getItem('tesea-theme')||'dark';
 let darkStyle=(byKey.ui_dark_style&&byKey.ui_dark_style.value)||localStorage.getItem('tesea-dark-style')||'deepblack';
 let colorStyle=(byKey.ui_color_style&&byKey.ui_color_style.value)||localStorage.getItem('tesea-color-style')||'amber';
 const save=async()=>{applyThemeChoice(mode,darkStyle,colorStyle);render();
  try{await api('/api/settings/ui_theme',{method:'PUT',body:JSON.stringify({value:mode})});
   await api('/api/settings/ui_dark_style',{method:'PUT',body:JSON.stringify({value:darkStyle})});
   await api('/api/settings/ui_color_style',{method:'PUT',body:JSON.stringify({value:colorStyle})});
   toast('主题已保存')}catch(e){toastError(e.message)}};
 const render=()=>{
  wrap.innerHTML='';
  const seg=el('div','theme-seg');
  [['light','浅色'],['dark','暗色'],['system','跟随系统']].forEach(([v,label])=>{
   const b=el('button',mode===v?'is-active':'',label);b.type='button';
   b.onclick=()=>{mode=v;save()};seg.append(b)});
  wrap.append(seg,el('h3','','暗色主题风格'));
  const row1=el('div','theme-choice-row');
  [['deepblack','深曜黑',['#0a0c10','#14181f','#f2a93b']],
   ['deepblue','经典深蓝',['#070d1a','#0f1a2e','#3b82f6']]].forEach(([v,label,cols])=>{
   const b=el('button','theme-choice'+(darkStyle===v?' is-active':''));b.type='button';
   b.innerHTML=`<span class="swatch">${cols.map(c=>`<i style="background:${c}"></i>`).join('')}</span><b>${label}${darkStyle===v?' ✓':''}</b>`;
   b.onclick=()=>{darkStyle=v;if(mode==='light')mode='dark';save()};row1.append(b)});
  wrap.append(row1,el('h3','','全站色彩风格'));
  const row2=el('div','theme-choice-row');
  [['amber','琥珀',['#f2a93b','#2dd4bf','#a9aeba']],
   ['vivid','多彩',['#3b82f6','#22c55e','#a855f7','#f59e0b']]].forEach(([v,label,cols])=>{
   const b=el('button','theme-choice'+(colorStyle===v?' is-active':''));b.type='button';
   b.innerHTML=`<span class="swatch">${cols.map(c=>`<i style="background:${c}"></i>`).join('')}</span><b>${label}${colorStyle===v?' ✓':''}</b>`;
   b.onclick=()=>{colorStyle=v;save()};row2.append(b)});
  wrap.append(row2)};
 render();return wrap;
}
/* 访客用户 + 二次验证（账号与安全卡内，截图 parity）。 */
function guestTotpBlock(byKey){
 const wrap=el('div','guest-totp');
 const g=el('div','account-form');
 g.innerHTML=`
  <h3>访客用户</h3>
  <div class="setting-row" style="display:flex;flex-direction:row;align-items:center;gap:14px"><label for="guest-enabled" style="flex:1;min-width:0">开启访客用户（只读浏览/播放，不能改设置）</label>
   <label class="mw-switch" style="margin-left:auto;flex:none;cursor:pointer"><input type="checkbox" id="guest-enabled" aria-label="开启访客用户"><span class="mw-switch-track"></span></label></div>
  <div class="setting-row"><label for="guest-username">访客用户名</label>
   <input id="guest-username" type="text" autocomplete="off" value="${esc((byKey.guest_username&&byKey.guest_username.value)||'guest')}"></div>
  <div class="setting-row"><label for="guest-password">访客密码（至少 8 位，启用时必填）</label>
   <input id="guest-password" type="password" autocomplete="new-password"></div>`;
 g.querySelector('#guest-enabled').checked=
  parseBoolSetting('guest_enabled',byKey.guest_enabled?byKey.guest_enabled.value:'');
 const grow=el('div','btn-row');
 const gsave=opBtn('保存访客设置',async()=>{
  gsave.disabled=true;
  try{const r=await api('/api/auth/guest',{method:'POST',body:JSON.stringify({
    enabled:g.querySelector('#guest-enabled').checked,
    username:g.querySelector('#guest-username').value.trim(),
    password:g.querySelector('#guest-password').value})});
   g.querySelector('#guest-password').value='';
   toast(r.message||'访客设置已保存')}
  catch(e){toastError(e.message)}gsave.disabled=false},'btn-primary');
 grow.append(gsave);g.append(grow);wrap.append(g);
 const t=el('div','account-form');
 t.innerHTML='<h3>二次验证设置</h3><p class="muted small" id="totp-state">读取状态中…</p>';
 const trow=el('div','btn-row');t.append(trow);wrap.append(t);
 const refresh=async()=>{
  let st;try{st=await api('/api/auth/totp')}catch(e){st={enabled:false}}
  const state=t.querySelector('#totp-state');trow.innerHTML='';
  if(st.enabled){state.textContent='二次验证已启用，登录需验证器 6 位码。';
   trow.append(opBtn('关闭二次验证',async()=>{
    const pw=await promptModal('输入当前密码');if(!pw)return;
    const code=await promptModal('输入当前二次验证码');if(!code)return;
    try{await api('/api/auth/totp/disable',{method:'POST',
      body:JSON.stringify({current_password:pw,code})});
     toast('二次验证已关闭');refresh()}catch(e){toastError(e.message)}}));
  }else{state.textContent='二次验证未启用。启用后登录需验证器 App 的 6 位码（Emby 客户端登录将被拒绝）。';
   trow.append(opBtn('启用二次验证',async()=>{
    const pw=await promptModal('输入当前密码');if(!pw)return;
    try{const r=await api('/api/auth/totp/setup',{method:'POST',
      body:JSON.stringify({current_password:pw})});
     const code=await promptModal('在验证器添加密钥 '+r.secret+' 后，输入 6 位码确认');
     if(!code)return;
     await api('/api/auth/totp/verify',{method:'POST',body:JSON.stringify({code})});
     toast('二次验证已启用');refresh()}catch(e){toastError(e.message)}}))}};
 refresh();return wrap;
}

/* 用户管理 + API 密钥（账号与安全卡内，8320 B组从媒体网页迁入；
   后端 internal/accountadmin，管理员专用）。 */
function accountAdminBlock(){
 const wrap=el('div','account-admin');
 const rowStyle='display:flex;flex-wrap:wrap;align-items:center;gap:8px;'+
  'padding:10px 2px;border-bottom:1px solid var(--border)';
 const infoStyle='flex:1;min-width:160px;word-break:break-all';

 /* ---- 用户管理 ---- */
 const uSec=el('div','account-form');
 uSec.innerHTML='<h3>用户管理</h3>';
 const uList=el('div');uList.innerHTML='<p class="muted small">加载中…</p>';
 uSec.append(uList);
 const refreshUsers=async()=>{
  try{const users=await api('/api/users');uList.innerHTML='';
   if(!users.length)uList.innerHTML='<p class="muted small">暂无用户</p>';
   users.forEach(u=>{
    const row=el('div');row.style.cssText=rowStyle;
    const info=el('div');info.style.cssText=infoStyle;
    info.innerHTML=`<b>${esc(u.username)}</b> <span class="muted small">`+
     `${u.is_admin?'管理员':'普通用户'} · 创建 ${esc(fmtTime(u.created_at))}</span>`;
    row.append(info);
    row.append(opBtn(u.is_admin?'取消管理员':'设为管理员',async()=>{
     await api('/api/users/'+u.id,{method:'PUT',
      body:JSON.stringify({is_admin:!u.is_admin})});
     toast(u.is_admin?'已取消管理员':'已设为管理员');refreshUsers()}));
    row.append(opBtn('重置密码',async()=>{
     const pw=await promptModal('为「'+u.username+'」设置新密码（至少 8 位）');
     if(!pw)return;
     if(pw.length<8){toast('密码至少 8 位');return}
     await api('/api/users/'+u.id,{method:'PUT',
      body:JSON.stringify({password:pw})});
     toast('密码已重置，该用户其他会话已退出')}));
    row.append(opBtn('删除',async()=>{
     if(!await confirmModal('删除用户「'+u.username+'」？其会话与 API 密钥一并失效。',
       {title:'删除用户',okLabel:'删除',danger:true}))return;
     await api('/api/users/'+u.id,{method:'DELETE'});
     toast('用户已删除');refreshUsers()},'btn-danger'));
    uList.append(row)})}
  catch(e){uList.innerHTML='';uList.append(errorState(e.message,refreshUsers))}};
 const uForm=el('div');
 uForm.innerHTML=`
  <div class="setting-row"><label for="new-user-name">新用户名</label>
   <input id="new-user-name" type="text" autocomplete="off"></div>
  <div class="setting-row"><label for="new-user-password">新用户密码（至少 8 位）</label>
   <input id="new-user-password" type="password" autocomplete="new-password"></div>
  <div class="setting-row" style="display:flex;flex-direction:row;align-items:center;gap:14px"><label for="new-user-admin" style="flex:1;min-width:0">设为管理员</label>
   <label class="mw-switch" style="margin-left:auto;flex:none;cursor:pointer"><input type="checkbox" id="new-user-admin" aria-label="设为管理员"><span class="mw-switch-track"></span></label></div>`;
 const uBtnRow=el('div','btn-row');
 uBtnRow.append(opBtn('新建用户',async()=>{
  const username=uForm.querySelector('#new-user-name').value.trim();
  const password=uForm.querySelector('#new-user-password').value;
  if(!username){toast('请填写用户名');return}
  if(password.length<8){toast('密码至少 8 位');return}
  await api('/api/users',{method:'POST',body:JSON.stringify({
   username,password,
   is_admin:uForm.querySelector('#new-user-admin').checked})});
  uForm.querySelector('#new-user-name').value='';
  uForm.querySelector('#new-user-password').value='';
  uForm.querySelector('#new-user-admin').checked=false;
  toast('用户已创建');refreshUsers()},'btn-primary'));
 uForm.append(uBtnRow);uSec.append(uForm);wrap.append(uSec);

 /* ---- API 密钥 ---- */
 const kSec=el('div','account-form');
 kSec.innerHTML='<h3>API 密钥</h3>'+
  '<p class="muted small">给第三方 Emby 客户端用。只读密钥只能查看/播放，不能修改；'+
  '过期密钥自动失效。明文只在创建时显示一次。</p>';
 const kList=el('div');kList.innerHTML='<p class="muted small">加载中…</p>';
 const tokenBox=el('div');tokenBox.hidden=true;
 kSec.append(kList,tokenBox);
 const refreshKeys=async()=>{
  try{const keys=await api('/api/api-keys');kList.innerHTML='';
   if(!keys.length)kList.innerHTML='<p class="muted small">暂无 API 密钥</p>';
   keys.forEach(k=>{
    const row=el('div');row.style.cssText=rowStyle;
    const info=el('div');info.style.cssText=infoStyle;
    const expired=k.expires_at&&Date.parse(k.expires_at)<Date.now();
    const expiry=k.expires_at
     ?(expired?'已过期（':'至 ')+fmtTime(k.expires_at)+(expired?'）':'')
     :'永不过期';
    info.innerHTML=`<b>${esc(k.app_name)}</b> <span class="muted small">`+
     `${k.scope==='read'?'只读权限':'全部权限'} · 创建 ${esc(fmtTime(k.created_at))}`+
     ` · 有效期 ${esc(expiry)} · 最近使用 ${esc(k.last_used_at?fmtTime(k.last_used_at):'从未使用')}</span>`;
    row.append(info);
    row.append(opBtn('删除',async()=>{
     if(!await confirmModal('删除 API 密钥「'+k.app_name+'」？使用它的客户端立即失效。',
       {title:'删除 API 密钥',okLabel:'删除',danger:true}))return;
     await api('/api/api-keys/'+k.id,{method:'DELETE'});
     toast('API 密钥已删除');refreshKeys()},'btn-danger'));
    kList.append(row)})}
  catch(e){kList.innerHTML='';kList.append(errorState(e.message,refreshKeys))}};
 const showToken=token=>{
  tokenBox.innerHTML='';
  tokenBox.append(el('p','muted small','新密钥只显示一次，请立即复制保存：'));
  const row=el('div');row.style.cssText=
   'display:flex;flex-wrap:wrap;align-items:center;gap:8px';
  const input=el('input');input.type='text';input.readOnly=true;
  input.value=token;input.setAttribute('aria-label','新 API 密钥');
  input.style.cssText='flex:1;min-width:160px';
  row.append(input);
  row.append(opBtn('复制',async()=>{
   try{await navigator.clipboard.writeText(token);toast('已复制')}
   catch(e){input.select();toast('复制失败，请手动复制')}}));
  row.append(opBtn('关闭',()=>{input.value='';tokenBox.hidden=true;
   tokenBox.innerHTML=''}));
  tokenBox.append(row);tokenBox.hidden=false};
 const kForm=el('div');
 kForm.innerHTML=`
  <div class="setting-row"><label for="new-key-app">应用名称</label>
   <input id="new-key-app" type="text" autocomplete="off" placeholder="如 Infuse / SenPlayer"></div>
  <div class="setting-row"><label for="new-key-scope">权限</label>
   <select id="new-key-scope">
    <option value="read" selected>只读（只能查看/播放）</option>
    <option value="full">全部（可修改）</option>
   </select></div>
  <div class="setting-row"><label for="new-key-days">有效期</label>
   <select id="new-key-days">
    <option value="30">30 天</option>
    <option value="90">90 天</option>
    <option value="365" selected>365 天</option>
    <option value="0">永不过期</option>
   </select></div>`;
 const kBtnRow=el('div','btn-row');
 kBtnRow.append(opBtn('新建 API 密钥',async()=>{
  const app=kForm.querySelector('#new-key-app').value.trim();
  if(!app){toast('请填写应用名称');return}
  const r=await api('/api/api-keys',{method:'POST',body:JSON.stringify({
   app_name:app,
   scope:kForm.querySelector('#new-key-scope').value,
   expires_days:+kForm.querySelector('#new-key-days').value})});
  kForm.querySelector('#new-key-app').value='';
  if(r.token)showToken(r.token);
  toast('API 密钥已创建');refreshKeys()},'btn-primary'));
 kForm.append(kBtnRow);kSec.append(kForm);wrap.append(kSec);

 refreshUsers();refreshKeys();
 return wrap;
}

/* TG 账号监听转发（tgwatch）：状态/登录（手机号+验证码/两步
   验证/扫码）/监听群自助添加删除。api_id/api_hash 在上方字段
   填写保存（hash 加密存不回显）；此处只调 /api/tgwatch/*。 */
function tgWatchBlock(){
 const wrap=el('div','tgwatch-block');
 wrap.innerHTML='<h3>TG 账号监听转发</h3>'+
  '<p class="muted small">用你的 TG 账号监听指定群的新消息，识别 115/光鸭/HDHaven/聚影链接自动转存；付费超上限只发机器人通知、不扣分。步骤：填上方 api_id/api_hash 并保存 → 登录账号 → 添加监听群（群名/@用户名/邀请链接）。</p>';
 const statusBox=el('div','tgwatch-status');wrap.append(statusBox);
 const actionBox=el('div','tgwatch-actions');wrap.append(actionBox);
 const groupBox=el('div','tgwatch-groups');wrap.append(groupBox);
 const STATE_LABEL={unconfigured:'未配置 api_id/api_hash',disabled:'已关闭',connecting:'连接中…',
  logged_out:'未登录',waiting_code:'等待验证码',waiting_password:'等待两步验证密码',
  waiting_qr:'等待扫码',logged_in:'监听中',error:'连接异常'};
 let timer=null;
 const post=async(path,body)=>api(path,{method:'POST',body:JSON.stringify(body||{})});
 const refresh=async()=>{
  let st;
  try{st=await api('/api/tgwatch/status')}
  catch(e){statusBox.innerHTML='';statusBox.append(errorState(e.message,refresh));return}
  if(!wrap.isConnected){if(timer)clearInterval(timer);return}
  const ok=st.state==='logged_in';
  const cls=ok?'badge-ok':(st.state==='error'?'badge-err':
   (st.state==='unconfigured'||st.state==='disabled'||st.state==='logged_out')?'badge-muted':'badge-warn');
  const acct=st.account?`账号 ${esc(st.account.name)}${st.account.username?' @'+esc(st.account.username):''}${st.account.phone?' · '+esc(st.account.phone):''}`:'';
  const last=st.last_message_at?`最近消息 ${esc(fmtTime(st.last_message_at*1000))}`:'暂无消息';
  const c=st.counters||{};
  statusBox.innerHTML=`<div class="pan-head"><span class="badge ${cls}">${esc(STATE_LABEL[st.state]||st.state)}</span>`+
   `<span class="muted small">${acct}</span></div>`+
   `<p class="muted small">监听群 ${st.group_count||0} 个 · ${last} · 已处理链接 ${c.handled||0} · 去重 ${c.deduped||0} · 限频 ${c.rate_limited||0}`+
   `${st.last_event?` · 最近处理：${esc(st.last_event.group)} ${esc(st.last_event.kind)} ${esc(st.last_event.status)}`:''}`+
   `${st.error?`<br>${esc(st.error)}`:''}</p>`;
  renderActions(st);renderGroups(st);
  const transient=['connecting','waiting_code','waiting_password','waiting_qr'].includes(st.state);
  if(transient&&!timer)timer=setInterval(()=>{if(wrap.isConnected)refresh();else clearInterval(timer)},3000);
  if(!transient&&timer){clearInterval(timer);timer=null}};
 const row=(...nodes)=>{const r=el('div','btn-row');nodes.forEach(n=>r.append(n));return r};
 const input=(type,ph,ac)=>{const i=el('input');i.type=type;i.placeholder=ph;
  i.autocomplete=ac||'off';i.style.cssText='flex:1;min-width:0';return i};
 function renderActions(st){
  actionBox.innerHTML='';
  if(st.state==='unconfigured'){
   actionBox.append(el('p','muted small','先填上方「TG 监听 api_id / api_hash」并点保存（在 my.telegram.org 申请，api_hash 只存服务器不回显）。'));
   return}
  if(st.state==='disabled'){
   actionBox.append(row(opBtn('开启监听',async()=>{
    await post('/api/tgwatch/enabled',{enabled:true});toast('已开启');refresh()},'btn-primary')));
   return}
  if(st.state==='logged_in'){
   actionBox.append(row(opBtn('退出 TG 登录',async()=>{
    if(!await confirmModal('退出后停止监听（群列表保留）。确定退出？',
      {title:'退出 TG 登录',okLabel:'退出',danger:true}))return;
    await post('/api/tgwatch/logout');toast('已退出');refresh()})));
   return}
  if(st.state==='waiting_code'){
   const code=input('text','验证码','one-time-code');code.inputMode='numeric';
   actionBox.append(row(code,opBtn('登录',async()=>{
    await post('/api/tgwatch/login/code',{code:code.value.trim()});
    toast('已提交');refresh()},'btn-primary')));
   return}
  if(st.state==='waiting_password'){
   const pw=input('password','两步验证密码','current-password');
   actionBox.append(row(pw,opBtn('确认',async()=>{
    await post('/api/tgwatch/login/password',{password:pw.value});
    pw.value='';toast('已提交');refresh()},'btn-primary')));
   return}
  if(st.state==='waiting_qr'){
   if(st.qr_image){
    const img=el('img','pan-qr-img');img.alt='TG 登录二维码';img.src=st.qr_image;
    actionBox.append(img)}
   actionBox.append(el('p','muted small','用 Telegram 手机端扫码：设置 → 设备 → 扫码登录。二维码自动刷新。'));
  }
  const phone=input('tel','手机号（带区号，如 +86…）','tel');
  actionBox.append(row(phone,opBtn('获取验证码',async()=>{
   await post('/api/tgwatch/login/phone',{phone:phone.value.trim()});
   toast('验证码已发送');refresh()},'btn-primary'),
   opBtn('扫码登录',async()=>{
    await post('/api/tgwatch/login/qr');refresh()})))}
 function renderGroups(st){
  groupBox.innerHTML='<h4>监听群</h4>';
  const list=el('div','list');
  (st.groups||[]).forEach(g=>{
   const meta=`<span>${g.username?'@'+esc(g.username)+' · ':''}${g.kind==='channel'?'频道/超级群':'群组'}${g.joined?'':' · 未加入'}</span>`;
   const card=recCard(g.title||('群 '+g.id),meta,[opBtn('删除',async()=>{
    await api('/api/tgwatch/groups/'+g.kind+'/'+g.id,{method:'DELETE'});
    toast('已删除监听');refresh()},'btn-danger')]);
   list.append(card)});
  if(!(st.groups||[]).length)
   list.append(el('p','muted small','还没有监听群。登录后在下面添加。'));
  groupBox.append(list);
  const addInput=input('text','群名 / @用户名 / 邀请链接（t.me/+…）');
  const candBox=el('div','list');
  const doAdd=async()=>{
   const v=addInput.value.trim();if(!v){toast('请填写群名或链接');return}
   const r=await post('/api/tgwatch/groups',{input:v});
   candBox.innerHTML='';
   if(r.group){toast('已添加监听：'+r.group.title);addInput.value='';refresh();return}
   if(r.candidates&&r.candidates.length){
    candBox.append(el('p','muted small','找到多个群，点选要监听的：'));
    r.candidates.forEach(cd=>{
     candBox.append(recCard(cd.title,
      `<span>${cd.username?'@'+esc(cd.username)+' · ':''}${cd.members?cd.members+' 人 · ':''}${cd.joined?'已加入':'未加入（添加时自动加入）'}</span>`,
      [opBtn('监听这个',async()=>{
       const rr=await post('/api/tgwatch/groups/add',{kind:cd.kind,id:cd.id});
       toast('已添加监听：'+(rr.group?rr.group.title:cd.title));
       addInput.value='';candBox.innerHTML='';refresh()},'btn-primary')]))});
    return}
   toast('未添加，请检查群名或链接')};
  groupBox.append(row(addInput,opBtn('添加监听群',doAdd,'btn-primary')),candBox)}
 refresh();
 return wrap;
}

async function settingsPage(){
 const body=await shell('设置');if(!body)return;
 const tools=el('div','settings-search');
 tools.innerHTML=`<div class="toolbar" style="margin:0"><input type="search" id="settings-search"
  placeholder="按名称、说明或键名搜索，如 tmdb / 解锁 / 通知" style="flex:1;min-width:200px" aria-label="搜索设置">
  <span class="muted small" id="settings-search-count" role="status"></span></div>`;
 body.append(tools);
 /* 设置折叠进顶部导航（2026-12-20 用户）：点导航只显示该组，
    不再整页堆叠靠锚点滚动；搜索时跨组显示匹配项。 */
 const anchor=el('nav','settings-anchor-bar');anchor.setAttribute('aria-label','设置分组导航');
 const extAnchor=el('a','','扩展状态');extAnchor.href='#settings-extensions';anchor.append(extAnchor);
 SETTING_GROUPS.forEach(([gname],i)=>{const a=el('a','',gname);a.href='#settings-group-'+i;anchor.append(a)});
 body.append(anchor);
 const panels=[];let activePanel=0;
 const showPanel=(idx,updateHash=true)=>{
  activePanel=idx;
  panels.forEach((p,i)=>{p.style.display=i===idx?'':'none'});
  [...anchor.children].forEach((a,i)=>{
   a.classList.toggle('is-active',i===idx);
   if(i===idx)a.setAttribute('aria-current','true');else a.removeAttribute('aria-current')});
  if(updateHash)history.replaceState(null,'',anchor.children[idx].getAttribute('href'));
  const chip=anchor.children[idx];
  if(chip)chip.scrollIntoView({block:'nearest',inline:'nearest'})};
 [...anchor.children].forEach((a,i)=>{a.onclick=e=>{e.preventDefault();showPanel(i)}});
 let entries,cloudStatus={};
 try{[entries,cloudStatus]=await Promise.all([loadSettings(),
  api('/api/cloud/status').catch(e=>({error:e.message}))])}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const extCard=extensionsStatusCard(entries,cloudStatus);
 panels.push(extCard);body.append(extCard);
 const me=await api('/api/auth/me').catch(()=>({username:''}));
 const byKey={};entries.forEach(e=>byKey[e.key]=e);
 const known=new Set(['ui_theme','ui_dark_style','ui_color_style','guest_enabled','guest_username']);
 SETTING_GROUPS.forEach(([gname,sections],gi)=>{
  const group=el('div','settings-group');group.id='settings-group-'+gi;
  group.append(el('h2','settings-group-title',gname));
  for(const[sname,keys]of sections){
   const card=el('div','card settings-section');card.innerHTML=`<h2>${esc(sname)}</h2>`;
   if(sname==='网盘账号'){
    const health=cloudStatus.drive_health||{};
    card.append(panBlock('115 网盘','p115_cookie',byKey.p115_cookie,'p115',
     driveHealthState(health.p115,!!byKey.p115_cookie?.has_value)));
    const gyLogged=!!(byKey.guangya_session?.has_value||byKey.guangya_access_token?.has_value||byKey.guangya_refresh_token?.has_value);
    card.append(panBlock('光鸭云盘','guangya_session',byKey.guangya_session,'guangya',
     driveHealthState(health.guangya,gyLogged)));
    ['p115_cookie','guangya_session'].forEach(k=>known.add(k));
   }else if(sname==='主题外观'){
    card.append(themeCard(byKey));
   }else if(sname==='账号与安全'){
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
    const save=opBtn('保存账号设置',async()=>{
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
    row.append(save);form.append(row);card.append(form);card.append(guestTotpBlock(byKey));card.append(accountAdminBlock());
   }
   for(const k of keys){known.add(k);card.append(settingRow(k,byKey[k]))}
   if(sname==='Telegram设置')card.append(tgWatchBlock());
   if(sname==='微信设置'||sname==='OnePush设置'){
    const ch=sname==='微信设置'?'wechat':'onepush';
    const row=el('div','btn-row');
    row.append(opBtn('发送测试通知',async()=>{
     try{await saveSettingsIn(card);
      const r=await api('/api/notify/test',{method:'POST',body:JSON.stringify({channel:ch})});
      toast(r.message||'测试通知已发送')}catch(e){toastError(e.message)}}));
    card.append(row)}
   /* 备份入口只留插件「备份」一处，设置里不再重复按钮。 */
   if(sname==='系统'){card.append(envCheckBlock())}
   if(card.querySelector('[data-setting-key]')){
    const saveRow=el('div','btn-row');
    const save=opBtn('保存'+sname+'设置',async()=>{save.disabled=true;
     try{await saveSettingsIn(card)}catch(e){toastError(e.message)}save.disabled=false},'btn-primary');
    saveRow.append(save);card.append(saveRow)}
   group.append(card)}
  panels.push(group);body.append(group)});
 /* SUBS_KEYS hoisted above buildSettingsSearchIndex. */
 /* Only labeled keys are writable via the whitelist; unlabeled
    legacy rows are hidden instead of rendering an English key
    whose save the API would reject. */
 const rest=entries.filter(e=>!known.has(e.key)&&!SUBS_KEYS.has(e.key)&&!e.secret&&FIELD_LABELS[e.key]);
 if(rest.length){const card=el('div','card settings-section');card.innerHTML='<h2>更多设置</h2>';
  rest.forEach(e=>card.append(settingRow(e.key,e)));
  const saveRow=el('div','btn-row');
  saveRow.append(opBtn('保存设置',()=>saveSettingsIn(card).catch(e=>toastError(e.message)),'btn-primary'));
  card.append(saveRow);panels[panels.length-1].append(card)}
 const secrets=entries.filter(e=>e.secret&&!known.has(e.key)&&
  (FIELD_LABELS[e.key]||/^pt_site_cookie_\d+$/.test(e.key)));
 if(secrets.length){const card=el('div','card settings-section');card.innerHTML='<h2>登录态（可粘贴更新）</h2>';
  secrets.forEach(e=>card.append(settingRow(e.key,e)));
  const saveRow=el('div','btn-row');
  saveRow.append(opBtn('保存登录态',async()=>{try{await saveSettingsIn(card)}catch(err){toastError(err.message)}},'btn-primary'));
  card.append(saveRow);panels[panels.length-1].append(card)}
 /* 跨页设置入口：自动索引逐键建行（权重/签到/追更/通用配置
    等不在本页的键，搜 key 或中文名直达对应页），手写别名只
    补无对应键的页面入口。平时隐藏，不与导航重复。 */
 const crossCard=el('div','card settings-section');crossCard.hidden=true;
 crossCard.innerHTML='<h2>其他页面的设置</h2>';
 const crossList=el('div','list');crossCard.append(crossList);
 const crossRow=(label,where,terms,href)=>{
  const row=el('div','setting-row cross-page-row');
  row.dataset.searchTerms=terms;
  row.style.cssText='display:flex;align-items:center;gap:14px';
  const lab=el('span','',esc(label)+
   (where?` <span class="muted small">${esc(where)}</span>`:''));
  lab.style.flex='1';
  const go=el('a','btn btn-sm','打开');go.href=href;
  row.append(lab,go);crossList.append(row)};
 buildSettingsSearchIndex(entries).forEach(item=>
  crossRow(item.label,item.where+' · '+item.key,item.terms,item.href));
 SETTINGS_PAGE_ALIASES.forEach(([name,terms,href])=>
  crossRow(name,'',(name+' '+terms).toLowerCase(),href));
 body.append(crossCard);
 const searchInput=tools.querySelector('#settings-search');
 const noHit=el('div','card');noHit.hidden=true;
 noHit.innerHTML=emptyState('没有匹配的设置',true);body.append(noHit);
 searchInput.addEventListener('input',()=>{
  const q=searchInput.value.trim().toLowerCase();let shown=0;
  document.querySelectorAll('.settings-section').forEach(card=>{
   if(card===crossCard)return;
   const title=(card.querySelector('h2')||{}).textContent||'';
   const titleHit=q&&title.toLowerCase().includes(q);
   let cardShown=0;
   card.querySelectorAll('.setting-row,.ext-status-row').forEach(row=>{
    const key=(row.querySelector('[data-setting-key]')||{}).dataset?.settingKey||'';
    const hit=!q||titleHit||row.textContent.toLowerCase().includes(q)||key.includes(q);
    row.style.display=hit?'':'none';if(hit){shown++;cardShown++}});
   /* Hide cards with no visible row (search used to leave a
      column of empty cards); cards without setting rows
      follow their title. */
   const hasRows=!!card.querySelector('.setting-row,.ext-status-row');
   if(q&&!hasRows&&titleHit)shown++;
   card.style.display=(!q||cardShown>0||(!hasRows&&titleHit))?'':'none'});
  /* 搜索跨组：有词时展开所有组只留匹配卡；清空回到当前导航组。 */
  if(q){panels.forEach(p=>{
    if(p.classList.contains('settings-group')){
     const any=[...p.querySelectorAll('.settings-section')]
      .some(c=>c.style.display!=='none');
     p.style.display=any?'':'none'}
    else p.style.display=p.style.display==='none'&&
     ![...p.querySelectorAll('.ext-status-row')].some(r=>r.style.display!=='none')?'none':''})}
  else showPanel(activePanel,false);
  let crossShown=0;
  crossCard.querySelectorAll('.cross-page-row').forEach(row=>{
   const hit=!!q&&row.dataset.searchTerms.includes(q);
   row.style.display=hit?'':'none';if(hit)crossShown++});
  crossCard.hidden=!crossShown;crossCard.style.display=crossShown?'':'none';
  shown+=crossShown;
  noHit.hidden=!q||shown>0;
  tools.querySelector('#settings-search-count').textContent=q?shown+' 项':''});
 /* 深链落到对应导航组：?pan= 网盘账号在常规设置组；
    #settings-group-N / #settings-extensions 直接开该组。 */
 const pan=qs.get('pan');
 let initial=0;
 if(pan)initial=1;
 else{const m=/^#settings-group-(\d+)$/.exec(location.hash);
  if(m)initial=Math.min(+m[1]+1,panels.length-1)}
 showPanel(initial,false);
 if(pan){const t=document.getElementById('pan-'+pan);
  if(t)requestAnimationFrame(()=>t.scrollIntoView({block:'start'}))}
}

