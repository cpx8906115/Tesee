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
 opensubtitles_api_key:'OpenSubtitles API Key',qb_url:'qB 地址（可自动探测，高级可手填覆盖）',qb_username:'qB 用户名',
 qb_password:'qB 密码',media_auto_scan_hours:'自动扫描间隔（小时，0 关闭）',
 scan_warm_guangya_cache:'扫描后预热光鸭路径缓存（首播免冷列目录）',
 scan_warm_115_cache:'扫描后预热 115 路径缓存（每轮至多 50 目录，只解析不取直链）',
 server_name:'服务器名称',log_retention_days:'日志保留天数',
 media_missing_min_interval_minutes:'缺失删除两轮最小间隔（分钟，0 关闭）',media_missing_delete_paused:'暂停缺失计数/删除（排查 mass-missing 时开）',media_missing_integrity_gate:'缺失删除完整性闸（复枚举指纹一致才计数/删除）',qb_archive_enabled:'下载完成自动归档（先上云 115 再归档）',backup_keep:'备份保留份数',media_url:'媒体库（Tesea）地址（留空自动推导同主机 8320）',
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
 candidate_source_priority:'来源优先级（越靠前越优先，结构化排序）',subs_poll_interval_sec:'订阅轮询间隔（秒）',hot_auto_subscribe_min_rating:'热播榜单最低评分（投票≥20时）',radar_channels:'雷达频道（按名/链接验证添加）',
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
 mappings_json:'目录映射（结构化编辑，保存为 JSON 数组）',media_guangya_api_bases:'光鸭 API 基址（挂载前缀→云盘基路径）',
 media_guangya_mount_prefix:'光鸭挂载路径前缀',media_p115_api_bases:'115 API 基址（挂载前缀→云盘基路径）',
 media_p115_mount_prefix:'115 挂载路径前缀',opensubtitles_password:'OpenSubtitles 密码',
 opensubtitles_username:'OpenSubtitles 用户名',pt_min_seeders:'PT 最少做种数',
 qb_archive_retry_max:'qB 归档重试上限',qb_archive_task_id:'qB 归档任务 ID',
 qb_download_dir:'qB 下载目录',qb_poll_interval_sec:'qB 轮询间隔（秒）',
 subtitle_daily_max:'字幕每日补全上限',subtitle_interval_sec:'字幕补全间隔（秒）',
 subtitle_languages:'字幕语言（多选排序，越靠前越优先）',subtitle_provider:'字幕来源',ua_fixed:'固定 UA（UA 策略为固定时）',media_missing_settle_hours:'缺失删除延迟结算（小时，默认24）',login_alert_enabled:'网盘掉登录 TG 告警',notify_batch_enabled:'通知 5 秒聚批防刷屏',notify_template:'通知模板（{title} {count} {time}）',archive_subtitle_only:'仅归档字幕模式（不动视频）',open_api_key:'API Token（Open API 密钥，留空关闭）',
 startup_delay_sec:'延时启动（秒，后台任务延时，0 不延时）',file_manager_root:'文件管理根目录（留空=媒体库根，须在库根内）',
 http_proxy_url:'HTTP 代理（留空用环境变量，内网地址不走代理）',public_url:'公网地址（通知链接用，留空可按当前访问地址推导填入）',
 tmdb_image_base_url:'TMDB 图片域名（留空 https://image.tmdb.org）',
 wechat_notify_enabled:'启用微信通知（企业微信群机器人）',wechat_webhook_url:'企业微信 Webhook 地址',
 onepush_notify_enabled:'启用 OnePush 通知',onepush_provider:'OnePush 渠道',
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
/* 默认值只认服务端下发（B3,settingsapi.Defaults 注册表经
   /api/settings 的 default_value/is_default 注入 settingDefaults
   与 entry.default_value)，前端不再写死默认表——写死副本曾与服务端漂移（单轮解锁 3 vs
   口径 1、TG 监听未激活显示开）。 */
function fieldLabel(key){const m=/^pt_site_cookie_(\d+)$/.exec(key);
 return m?'PT 站点 '+m[1]+' 登录 Cookie':(FIELD_LABELS[key]||'未命名设置')}
const BOOL_KEYS=new Set(['cloud_write_enabled','auto_unlock','tg_poll_enabled','tg_watch_enabled',
 'scan_warm_guangya_cache','scan_warm_115_cache','qb_archive_enabled','checkin_enabled',
 'p115_checkin_enabled','pt_enabled','pt_free_first',
 'prefetch_next_episode','archive_api_115','archive_api_guangya',
 'tg_notify_enabled','tg_notify_daily_briefing','wechat_notify_enabled','onepush_notify_enabled','notify_event_archive','notify_event_subs','notify_event_sync','guest_enabled','media_missing_delete_paused','media_missing_integrity_gate','collection_auto_backfill','media_runtime_backfill_enabled','media_people_backfill_enabled','emby_hide_music_library','candidate_wash_multi_version','login_alert_enabled','notify_batch_enabled','archive_subtitle_only','media_auto_classify_enabled','media_music_scrape_enabled','music_scrape_domestic_enabled','music_scrape_foreign_enabled','music_lyrics_prefetch_enabled','music_avatar_enabled','music_compilation_scrape_enabled','music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled','music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled','navidrome_enabled','search_tokenized','search_similarity_enabled','search_tmdb_persist']);
/* Mirror backend boolx.Parse: 1/true/yes/y/on/t vs 0/false/no/n/off/f,
   anything else falls back to the server-issued default
   (settingDefaults, B3). */
function parseBoolSetting(key,value){
 const v=String(value??'').trim().toLowerCase();
 if(['1','true','yes','y','on','t'].includes(v))return true;
 if(['0','false','no','n','off','f'].includes(v))return false;
 /* Garbage stored value: PT fails closed (never show/save ON
    from an unparsable value); others keep backend default. */
 if(v&&key==='pt_enabled')return false;
 return settingDefaults[key]==='1'}
const SECRET_KEYS=new Set(['tmdb_api_key','tg_bot_token','ai_api_key','p115_cookie',
 'p115_recycle_password','guangya_session','guangya_access_token','guangya_refresh_token',
 'opensubtitles_api_key','opensubtitles_password','qb_password','hdhaven_app_key',
 'hdhaven_access_token','jying_token','jying_api_key','http_proxy_url','wechat_webhook_url','onepush_token','open_api_key','tg_watch_api_hash']);
/* 设置中心一页分组（B1,2026-12-26):散落设置收齐到本页
   ——追更/归档配置/签到与PT 进组，权重洗版只留跳编辑页的
   快捷卡（滑杆/方案是专用编辑器，一个编辑入口在该页）；
   功能页只留快捷跳锚点。组锚点用 slug
   (#settings-group-<slug>)，旧数字锚点仍兼容解析。
   每键只渲染一处（B2):emby_hide_music_library 只在音乐组，
   hdhaven_direct_max_points 只在解锁门控，每日简报只在通知。 */
const SETTING_GROUPS=[
 ['general','常规设置',[['常用设置',['startup_delay_sec','file_manager_root','http_proxy_url','public_url','tmdb_base_url','tmdb_image_base_url','open_api_key']],
  ['网盘账号',['p115_recycle_password','guangya_access_token','guangya_refresh_token']],
  ['媒体服务端（自建）',['server_name','media_auto_scan_hours','media_missing_min_interval_minutes','media_missing_delete_paused','media_missing_integrity_gate','media_missing_settle_hours','scan_warm_guangya_cache','scan_warm_115_cache','collection_auto_backfill','media_runtime_backfill_enabled','media_people_backfill_enabled','media_auto_classify_enabled','mappings_json']]]],
 ['notify','通知',[['Telegram设置',['tg_notify_enabled','tg_bot_token','tg_chat_id','tg_allowed_user_ids','tg_poll_enabled','tg_admin_id','tg_watch_enabled','tg_watch_api_id','tg_watch_api_hash','tg_watch_rate_per_min','tg_notify_daily_briefing','daily_briefing_time']],
  ['微信设置',['wechat_notify_enabled','wechat_webhook_url']],
  ['OnePush设置',['onepush_notify_enabled','onepush_provider','onepush_url','onepush_token']],
  ['通知事件',['notify_event_archive','notify_event_subs','notify_event_sync','login_alert_enabled','notify_batch_enabled','notify_template']]]],
 ['appearance','外观主题',[['主题外观',[]]]],
 ['media','媒体服务端',[['媒体服务',['tmdb_api_key','tmdb_language','tmdb_rate_ms','ai_base_url','ai_model','ai_api_key','opensubtitles_api_key','opensubtitles_username','opensubtitles_password','subtitle_provider','subtitle_languages','subtitle_daily_max','subtitle_interval_sec']],
  ['音乐（8360）',['media_music_scrape_enabled','music_scrape_batch','music_scrape_domestic_enabled','music_scrape_foreign_enabled','music_lyrics_prefetch_enabled','music_avatar_enabled','music_source_priority','music_lyrics_source','music_compilation_scrape_enabled','music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled','music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled','navidrome_enabled','emby_hide_music_library']],
  ['播放',['ua_strategy','ua_fixed','url_cache_expire','drive_min_interval_sec','prefetch_next_episode','media_p115_mount_prefix','media_p115_api_bases','media_guangya_mount_prefix','media_guangya_api_bases']]]],
 ['cloud','网盘与转存',[['归档触发（轮询）',['cloud_write_enabled','archive_api_guangya','archive_api_115','archive_subtitle_only']],
  ['下载器',['qb_url','qb_username','qb_password','qb_archive_enabled','qb_poll_interval_sec','qb_archive_retry_max','qb_archive_task_id','qb_download_dir']]]],
 ['sources','资源站与雷达',[['HDHaven',['hdhaven_app_key','hdhaven_access_token','hdhaven_api_base']],
  ['聚影与雷达',['jying_api_key','jying_token','jying_host','radar_channels','radar_poll_interval_sec']],
  ['PT',['pt_free_first','pt_min_seeders']]]],
 ['subs','追更',[['解锁门控',['auto_unlock','unlock_daily_max','unlock_max_per_run','unlock_max_points_per_item','unlock_min_balance_reserve','hdhaven_direct_max_points']],
  ['调度',['subs_poll_interval_sec']],
  ['转存目标目录',['guangya_target_dir','p115_target_dir']],
  ['发现与热播',['hot_auto_subscribe_min_rating']]]],
 ['wash','权重洗版',[['权重洗版',[]]]],
 ['general-config','归档配置',[['搜索设置',['search_tokenized','search_similarity_enabled','archive_confidence_threshold','search_tmdb_persist','search_cache_hours','search_rules_cron']]]],
 ['checkin-pt','签到与PT',[['签到',['checkin_enabled','p115_checkin_enabled','checkin_time']],
  ['PT总开关',['pt_enabled','pt_checkin_time']]]],
 ['system','系统与维护',[['账号与安全',[]],
  ['系统',['backup_keep','log_retention_days','media_url']]]]];
/* Keys rendered on other pages, not this one: only the
   权重洗版 editor keys (candidate_*). Everything else labeled
   is grouped above or special-rendered （网盘账号/主题/访客）. */
const SUBS_KEYS=new Set(['candidate_score_weight_resolution','candidate_score_weight_subtitle','candidate_score_weight_size','candidate_score_weight_source','candidate_score_weight_release_type','candidate_score_weight_dolby_vision','candidate_score_weight_dynamic_range','candidate_score_weight_codec','candidate_wash_multi_version','candidate_wash_profiles','candidate_wash_active','candidate_source_priority']);
/* 设置搜索索引自动生成（不再手写跨页词表）：索引 = FIELD_LABELS
   ∪ SETTING_GROUPS ∪ SUBS_KEYS ∪ 后端 entries，新增字段只要
   加了标签/分组/落库，搜索立刻能命中（key、中文名、所在页）。
   本页分组内的键已由 DOM 行搜索覆盖，不重复建行；跨页只剩
   权重洗版键、PT 站点 Cookie 与主题/访客锚点。手写只剩
   页面级别名（无对应键的页面入口）。 */
function settingsKeyPage(key){
 if(key.startsWith('candidate_'))return['权重洗版','/meta-weight'];
 if(/^pt_site_cookie_\d+$/.test(key))return['PT 站点设置','/pt?tab=settings'];
 if(key.startsWith('ui_'))return['外观主题','/settings#settings-group-appearance'];
 if(key.startsWith('guest_'))return['账号与安全','/settings#settings-group-system'];
 return null}
function buildSettingsSearchIndex(entries){
 /* candidate_source_priority 已在权重洗版卡结构化编辑，不再跨页重复 */
 entries=(entries||[]).filter(e=>e.key!=='candidate_source_priority');
 const grouped=new Set();
 SETTING_GROUPS.forEach(([,,sections])=>sections.forEach(([,keys])=>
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
 ['归档配置（搜索设置）','归档配置 搜索设置 通用配置','/settings#settings-group-general-config'],
 ['签到设置','签到时刻 自动签到','/settings#settings-group-checkin-pt'],
 ['签到状态','签到 立即签到','/checkin'],
 ['追更设置','追更 解锁门控','/settings#settings-group-subs'],
 ['归档任务','归档刮削 任务管理 监控目录 固定映射','/tasks'],
 ['PT 站点与订阅','PT 站点 订阅','/pt?tab=settings'],
 ['频道雷达','雷达频道 Telegram 频道导入','/subs?tab=radar&ctab=channels'],
 ['字幕补全','字幕 扫描 补全','/subtitles'],
 ['qB归档记录','qB 下载 归档记录','/downloads']];

/* ===== B4/B5/B7 设置剩余项（2026-12-26）=====
   B4 自动发现替代手填：推导值来自 /api/settings/discover
   （按当前访问地址），填入只是填表单、仍需保存；手填输入
   保留为高级覆盖。B5 结构化编辑器保存格式与旧值兼容
   （JSON 数组/对象、逗号串原样）。B7 凭据组统一探活徽标：
   探活走 /api/settings/probe（只用已保存凭据，密钥不回显）；
   没探活的只报已设置/未设置，不冒充已登录。 */
let settingsDiscover=null,settingsByKey={},settingsCloudStatus={};
const probeState={}; /* kind -> {state,message} 本页探活结果 */
const PROBE_KIND_BY_KEY={tg_bot_token:'tg',tmdb_api_key:'tmdb',ai_api_key:'ai',
 qb_password:'qb',hdhaven_access_token:'hdhaven',hdhaven_app_key:'hdhaven',
 jying_token:'jying',jying_api_key:'jying'};
const CRED_GROUPS=[
 ['115 网盘',['p115_cookie','p115_recycle_password'],'general',null],
 ['光鸭云盘',['guangya_session','guangya_access_token','guangya_refresh_token'],'general',null],
 ['HDHaven',['hdhaven_app_key','hdhaven_access_token'],'sources','hdhaven'],
 ['聚影',['jying_api_key','jying_token'],'sources','jying'],
 ['qBittorrent',['qb_password'],'cloud','qb'],
 ['Telegram 机器人',['tg_bot_token','tg_watch_api_hash'],'notify','tg'],
 ['TMDB',['tmdb_api_key'],'media','tmdb'],
 ['AI 助手',['ai_api_key'],'media','ai'],
 ['OpenSubtitles',['opensubtitles_api_key','opensubtitles_password'],'media',null],
 ['微信通知',['wechat_webhook_url'],'notify',null],
 ['OnePush',['onepush_token'],'notify',null],
 ['Open API',['open_api_key'],'general',null],
 ['HTTP 代理',['http_proxy_url'],'general',null]];
function credStateOf(key,entry){
 const health=(settingsCloudStatus&&settingsCloudStatus.drive_health)||{};
 if(key==='p115_cookie')return driveHealthState(health.p115,!!entry?.has_value);
 if(key.startsWith('guangya_')){
  const any=['guangya_session','guangya_access_token','guangya_refresh_token']
   .some(k=>settingsByKey[k]?.has_value);
  return driveHealthState(health.guangya,any)}
 const kind=PROBE_KIND_BY_KEY[key],pr=kind&&probeState[kind];
 if(pr){
  if(pr.state==='ok')return{label:'已登录',cls:'badge-ok'};
  if(pr.state==='expired')return{label:'已过期',cls:'badge-err'};
  if(pr.state==='unconfigured')return{label:'未设置',cls:'badge-muted'};
  return{label:entry?.has_value?'已设置·待确认':'未设置',cls:'badge-warn'}}
 return entry?.has_value?{label:'已设置',cls:'badge-ok'}:{label:'未设置',cls:'badge-muted'}}
function refreshCredBadges(){
 document.querySelectorAll('[data-cred-badge]').forEach(b=>{
  const key=b.dataset.credBadge,st=credStateOf(key,settingsByKey[key]);
  b.textContent=st.label;b.className='badge '+st.cls});
 document.querySelectorAll('[data-cred-group]').forEach(b=>{
  const g=CRED_GROUPS.find(([name])=>name===b.dataset.credGroup);if(!g)return;
  const states=g[1].map(k=>credStateOf(k,settingsByKey[k]));
  const worst=states.find(x=>x.cls==='badge-err')||states.find(x=>x.cls==='badge-warn')||
   states.find(x=>x.cls==='badge-ok')||states[0];
  b.textContent=worst.label;b.className='badge '+worst.cls})}
async function runProbe(kind,value,quiet){
 const r=await api('/api/settings/probe',{method:'POST',
  body:JSON.stringify({kind,value:value||''})});
 probeState[kind]=r;refreshCredBadges();
 if(!quiet)toast(r.message||'探活完成');
 return r}
function probeBtn(label,kind,valueFn,guard){
 const b=opBtn(label,async()=>{
  if(guard&&guard())return;
  b.disabled=true;const old=b.textContent;b.textContent='测试中…';
  try{await runProbe(kind,valueFn?valueFn():'')}catch(e){toastError(e.message)}
  b.disabled=false;b.textContent=old});
 return b}
/* 自动推导值（discover 接口）；无推导返回 '' */
function autoValueFor(key){
 const d=settingsDiscover;if(!d)return'';
 if(key==='public_url')return d.public_url||'';
 if(key==='media_url')return d.media_url||'';
 return (d.defaults||{})[key]||''}
const AUTO_KEYS=new Set(['public_url','media_url','qb_url','tmdb_base_url',
 'hdhaven_api_base','jying_host','media_p115_mount_prefix','media_guangya_mount_prefix']);
/* B4 自动块：推导值 + 填入/恢复自动 + 测试；输入框本身
   即高级覆盖（手填值保存后优先于推导）。 */
function infoToggle(note){
 const frag=document.createDocumentFragment();
 const btn=el('button','setting-hint-btn','i');btn.type='button';
 btn.title='查看说明';btn.setAttribute('aria-label','查看说明');
 btn.setAttribute('aria-expanded','false');
 note.hidden=true;note.classList.add('setting-hint');
 btn.onclick=()=>{note.hidden=!note.hidden;
  btn.setAttribute('aria-expanded',note.hidden?'false':'true')};
 frag.append(btn,note);return frag}
function autoBlock(key,entry,input){
 const wrap=el('div','setting-auto');
 wrap.style.cssText='flex-basis:100%;display:flex;flex-wrap:wrap;gap:8px;align-items:center';
 const auto=autoValueFor(key);
 const overridden=!!entry?.has_value;
 const note=el('span','muted small');
 if(key==='qb_url'){
  note.textContent=overridden?'当前为手填地址（高级覆盖）；可重新探测候选地址。'
   :'未手填：点探测在常用位置找 qB（同主机/容器宿主/本机 8080），选中后填入再保存。';
  wrap.append(infoToggle(note));
  const out=el('div');out.style.cssText='flex-basis:100%;display:flex;flex-wrap:wrap;gap:8px';
  const detect=opBtn('探测 qB 地址',async()=>{detect.disabled=true;detect.textContent='探测中…';
   try{const r=await runProbe('qb_detect','',true);out.innerHTML='';
    (r.candidates||[]).forEach(c=>{
     if(c.state==='unreachable')return;
     out.append(opBtn('填入 '+esc(c.url)+'（'+esc(c.message)+'）',()=>{
      input.value=c.url;toast('已填入，保存后生效；再点测试连接验证账号')},'btn-primary'))});
    if(!out.children.length)out.append(el('span','muted small',
     '常用位置没发现 qB，请在高级覆盖里手填地址。'));
    toast(r.message)}catch(e){toastError(e.message)}
   detect.disabled=false;detect.textContent='探测 qB 地址'});
  wrap.append(detect,probeBtn('测试连接','qb',null,()=>{
   if(input.value&&input.value!==input.dataset.original){
    toast('地址已填入但未保存，请先保存再测试连接');return true}return false}),out);
  return wrap}
 note.textContent=key==='tmdb_base_url'&&!overridden
  ?'留空即官方地址 '+auto+'，无需填入；反代时才手填覆盖。'
  :auto?((overridden?'手填覆盖中；自动推导值：':'自动推导值：')+auto)
  :'暂无推导值（discover 接口未返回），可手填。';
 wrap.append(infoToggle(note));
 if(auto&&input.value!==auto&&key!=='tmdb_base_url')wrap.append(opBtn('填入推导值',()=>{
  input.value=auto;toast('已填入推导值，保存后生效')}));
 if(overridden)wrap.append(opBtn('恢复自动（清空手填）',()=>{
  input.value='';toast('已清空，保存后恢复自动/默认')}));
 if(key==='media_url'||key==='public_url')
  wrap.append(probeBtn('测试地址','self_url',()=>key,()=>{
   if(input.value!==input.dataset.original){
    toast('地址有未保存修改，请先保存再测试（探活测已保存/推导值）');return true}return false}));
 if(key==='tmdb_base_url')wrap.append(probeBtn('测试 TMDB','tmdb'));
 if(key==='hdhaven_api_base')wrap.append(probeBtn('测试 HDHaven','hdhaven'));
 if(key==='jying_host')wrap.append(probeBtn('测试聚影','jying'));
 if(key.endsWith('_mount_prefix'))wrap.append(opBtn('校验前缀',()=>{
  const v=input.value.trim();
  toast(v.startsWith('/')&&v.length>1?'前缀格式正常：'+v+'（保存后归档/播放按此识别）'
   :'前缀应为 / 开头的绝对路径，如 '+auto)}));
 return wrap}
/* ---- B5 结构化编辑器（hidden input 仍走 saveSettingsIn） ---- */
function hiddenSettingInput(key,entry){
 const input=el('input');input.type='hidden';
 input.value=entry?(entry.has_value?entry.value:(entry.default_value??entry.value??'')):'';
 input.id='set-'+key;input.dataset.settingKey=key;input.dataset.secret='';
 input.dataset.original=input.value;return input}
function orderedListEditor(items,labels,onChange,addable,minItems){
 /* items: 有序值数组；labels: value->显示名；addable: 可添加值 */
 const wrap=el('div');wrap.style.cssText='display:flex;flex-direction:column;gap:6px';
 const render=()=>{
  wrap.innerHTML='';
  items.forEach((v,i)=>{
   const row=el('div');row.style.cssText='display:flex;gap:8px;align-items:center;flex-wrap:wrap';
   row.append(el('span','badge badge-muted',esc((i+1)+'. '+(labels[v]||v))));
   const up=opBtn('↑',()=>{if(i>0){[items[i-1],items[i]]=[items[i],items[i-1]];onChange(items);render()}});
   const down=opBtn('↓',()=>{if(i<items.length-1){[items[i+1],items[i]]=[items[i],items[i+1]];onChange(items);render()}});
   up.disabled=i===0;down.disabled=i===items.length-1;row.append(up,down);
   if(addable){const rm=opBtn('移除',()=>{items.splice(i,1);onChange(items);render()},'btn-danger');
    rm.disabled=items.length<=(minItems||0);row.append(rm)}
   wrap.append(row)});
  if(addable){
   const rest=addable.filter(v=>!items.includes(v));
   if(rest.length){
    const row=el('div');row.style.cssText='display:flex;gap:8px;align-items:center;flex-wrap:wrap';
    const sel=el('select');sel.setAttribute('aria-label','添加选项');
    rest.forEach(v=>{const o=el('option','',esc(labels[v]||v));o.value=v;sel.append(o)});
    row.append(sel,opBtn('添加',()=>{items.push(sel.value);onChange(items);render()}));
    wrap.append(row)}}};
 render();return wrap}
const SUBTITLE_LANGS={'zh-CN':'简体中文 zh-CN','zh-TW':'繁体中文 zh-TW',en:'英语 en',
 ja:'日语 ja',ko:'韩语 ko',fr:'法语 fr',de:'德语 de',es:'西班牙语 es',ru:'俄语 ru'};
function structuredControl(key,entry){
 const input=hiddenSettingInput(key,entry);
 const wrap=el('div','structured-control');
 const sync=v=>{input.value=v};
 if(key==='onepush_provider'){
  const sel=el('select');sel.setAttribute('aria-label','OnePush 渠道');
  [['custom','custom（自定义 URL 模板）'],['bark','Bark'],['serverchan','Server酱'],
   ['pushplus','PushPlus']].forEach(([v,label])=>{
   const o=el('option','',esc(label));o.value=v;sel.append(o)});
  sel.value=['custom','bark','serverchan','pushplus'].includes(input.value)?input.value:'custom';
  /* 未手填时显示默认 custom，但 original 保持空/默认，不物化 */
  sel.onchange=()=>sync(sel.value);
  wrap.append(sel,input);return{control:wrap,input}}
 if(key==='candidate_source_priority'){
  const labels={hdhaven:'HDHaven',jying:'聚影',radar:'雷达'};
  let items=[...new Set(input.value.split(/[,，\s]+/).filter(v=>labels[v]))];
  ['hdhaven','jying','radar'].forEach(v=>{if(!items.includes(v))items.push(v)});
  wrap.append(orderedListEditor(items,labels,v=>sync(v.join(','))),input);
  return{control:wrap,input}}
 if(key==='subtitle_languages'){
  let items=[...new Set(input.value.split(/[,，\s]+/).filter(Boolean))];
  if(!items.length)items=['zh-CN'];
  const labels={...SUBTITLE_LANGS};
  items.forEach(v=>{if(!labels[v])labels[v]=v+'（原有代码）'});
  wrap.append(orderedListEditor(items,labels,v=>sync(v.join(',')),
   Object.keys(SUBTITLE_LANGS),1),input);
  wrap.append(el('p','muted small','至少保留一种；原有非内置代码会保留显示，可移除。保存为逗号串，与旧格式一致。'));
  return{control:wrap,input}}
 if(key==='mappings_json'||key.endsWith('_api_bases')){
  const isMap=key==='mappings_json';
  let rows=[],invalid=false;
  try{const parsed=input.value?JSON.parse(input.value):(isMap?[]:{});
   if(isMap){if(!Array.isArray(parsed))throw 0;rows=parsed.map(r=>({...r}))}
   else{if(!parsed||typeof parsed!=='object'||Array.isArray(parsed))throw 0;
    rows=Object.entries(parsed).map(([from,to])=>({from,to}))}}
  catch(_){invalid=true}
  const list=el('div');list.style.cssText='display:flex;flex-direction:column;gap:8px';
  const commit=()=>{const live=rows.filter(r=>r.from);
   sync(!live.length?'':isMap?JSON.stringify(live)
    :JSON.stringify(Object.fromEntries(live.map(r=>[r.from,r.to||'']))))};
  const render=()=>{
   list.innerHTML='';
   if(invalid){list.append(el('p','muted small',
    '原值不是合法 '+(isMap?'JSON 数组':'JSON 对象')+'，已保留原样不覆盖；点「清空重建」才用结构化编辑。'));
    list.append(opBtn('清空重建',()=>{invalid=false;rows=[];commit();render()},'btn-danger'));
    return}
   if(!rows.length)list.append(el('p','muted small',isMap
    ?'未配置自定义映射：内置映射（/media/115open、/media/光鸭云盘 等）自动生效。'
    :'未配置：使用内置默认基址（见自动推导）。'));
   rows.forEach((r,i)=>{
    const row=el('div');row.style.cssText='display:flex;gap:8px;flex-wrap:wrap;align-items:center';
    const from=el('input');from.value=r.from||'';from.placeholder=isMap?'STRM 前缀，如 /media/115open/':'挂载前缀，如 /media/115open';
    from.style.cssText='flex:2;min-width:160px';from.setAttribute('aria-label','来源前缀');
    from.oninput=()=>{r.from=from.value.trim();commit()};
    const to=el('input');to.value=r.to||'';to.placeholder=isMap?'云盘路径前缀（可空）':'云盘基路径（可空）';
    to.style.cssText='flex:1;min-width:120px';to.setAttribute('aria-label','目标路径');
    to.oninput=()=>{r.to=to.value.trim();commit()};
    row.append(from,el('span','muted','→'),to);
    if(isMap){
     const drive=el('select');drive.setAttribute('aria-label','网盘');
     [['115','115'],['guangya','光鸭']].forEach(([v,label])=>{
      const o=el('option','',label);o.value=v;drive.append(o)});
     drive.value=r.drive==='guangya'?'guangya':'115';r.drive=drive.value;
     drive.onchange=()=>{r.drive=drive.value;commit()};row.append(drive)}
    row.append(opBtn('删除',()=>{rows.splice(i,1);commit();render()},'btn-danger'));
    list.append(row)});
   list.append(opBtn(isMap?'添加映射':'添加基址',()=>{
    rows.push(isMap?{from:'',to:'',drive:'115'}:{from:'',to:''});commit();render()}))};
  render();wrap.append(list,input);
  const checkRow=el('div');checkRow.style.cssText='display:flex;gap:8px;flex-wrap:wrap;margin-top:6px';
  checkRow.append(opBtn('校验',()=>{
   if(invalid){toastError('原值格式不合法，未覆盖');return}
   const live=rows.filter(r=>r.from);
   if(!live.length){toast(isMap?'无自定义映射，内置映射自动生效':'无手填基址，内置默认自动生效');return}
   const bad=live.find(r=>!r.from.startsWith('/'));
   if(bad){toastError('前缀应以 / 开头：'+bad.from);return}
   const ex=live[0];
   toast('校验通过 '+live.length+' 条；例 '+ex.from+'… → '+(ex.to||'（云盘根）')+
    (isMap?'（'+(ex.drive==='guangya'?'光鸭':'115')+'）':''))}));
  wrap.append(checkRow);
  if(!isMap){
   const def=autoValueFor(key);
   const note=el('div');note.style.cssText='display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin-top:6px';
   note.append(el('span','muted small',entry?.has_value
    ?'当前为手填覆盖；内置默认：'+def:'自动使用内置默认：'+def));
   if(def)note.append(opBtn('填入默认基址（可再改）',()=>{
    try{rows=Object.entries(JSON.parse(def)).map(([from,to])=>({from,to}));
     invalid=false;commit();render();toast('已填入默认基址，保存后成为手填覆盖')}catch(_){}}));
   if(entry?.has_value)note.append(opBtn('恢复自动（清空手填）',()=>{
    rows=[];invalid=false;commit();render();toast('已清空，保存后恢复内置默认')}));
   wrap.append(note)}
  return{control:wrap,input}}
 if(key==='radar_channels'){
  /* 雷达频道：增删走 /api/radar/channels 立即生效（与频道页
     同一后端），hidden input 只占位不参与保存，避免整串覆盖。
     诚实标注：无公开频道目录可关键词搜索，只能按频道名/
     t.me 链接验证公开预览后添加。 */
  const box=el('div');box.innerHTML='<p class="muted small">加载频道中…</p>';
  const render=async()=>{
   let channels=[];
   try{channels=(await api('/api/radar')).channels||[]}
   catch(e){box.innerHTML='';box.append(errorState(e.message,render));return}
   box.innerHTML='';
   const list=el('div','list');
   channels.forEach(ch=>list.append(recCard(
    (ch.label&&ch.label!==ch.name?ch.label+'（@'+ch.name+'）':'@'+ch.name),
    `<span class="badge ${ch.enabled?'badge-ok':'badge-muted'}">${ch.enabled?'已启用':'已停用'}</span>`+
    `<span>${esc({multi:'多盘聚合','115':'115网盘',guangya:'光鸭云盘'}[ch.group]||'多盘聚合')} · 状态 ${esc(ch.status||'未扫描')}</span>`,
    [opBtn(ch.enabled?'停用':'启用',async()=>{
      await api('/api/radar/channels/import',{method:'POST',body:JSON.stringify({
       channels:[{name:ch.name,label:ch.label,group:ch.group,enabled:!ch.enabled}]})});
      toast(ch.enabled?'已停用':'已启用');render()}),
     opBtn('删除',async()=>{
      if(!await confirmModal('删除雷达频道 @'+ch.name+'？',{title:'删除频道',okLabel:'删除',danger:true}))return;
      await api('/api/radar/channels/'+encodeURIComponent(ch.name),{method:'DELETE'});
      toast('已删除');render()},'btn-danger')])));
   if(!channels.length)list.append(el('p','muted small','暂无频道（未配置时默认 hdhavenpd，保存空列表即停用雷达）。'));
   box.append(list);
   const bar=el('div');bar.style.cssText='display:flex;gap:8px;flex-wrap:wrap;margin-top:10px';
   const nameIn=el('input');nameIn.placeholder='频道名或 t.me 链接，如 oneonefivewpfx';
   nameIn.style.cssText='flex:1;min-width:180px';nameIn.setAttribute('aria-label','雷达频道名');
   const groupSel=el('select');groupSel.setAttribute('aria-label','频道分组');
   [['multi','多盘聚合'],['115','115网盘'],['guangya','光鸭云盘']].forEach(([v,label])=>{
    const o=el('option','',label);o.value=v;groupSel.append(o)});
   const add=opBtn('验证并添加',async()=>{
    const v=nameIn.value.trim();if(!v){toast('请填频道名或链接');return}
    add.disabled=true;
    try{const r=await runProbe('radar_channel',v,true);
     if(!r.ok){toastError(r.message);return}
     if(!await confirmModal('频道 @'+r.channel+'（'+(r.title||r.channel)+'）公开预览可用，添加到雷达？',
       {title:'添加雷达频道',okLabel:'添加'}))return;
     await api('/api/radar/channels',{method:'POST',
      body:JSON.stringify({name:r.channel,label:r.title,group:groupSel.value})});
     toast('已添加 @'+r.channel);nameIn.value='';render()}
    catch(e){toastError(e.message)}add.disabled=false},'btn-primary');
   bar.append(nameIn,groupSel,add);box.append(bar,
    el('p','muted small','说明：Telegram 无公开频道目录接口，不能按关键词搜频道；这里按频道名/链接验证 t.me/s 公开预览后添加，增删立即生效（不用点保存）。'))};
  render();wrap.append(box,input);return{control:wrap,input}}
 return null}
const STRUCTURED_KEYS=new Set(['mappings_json','subtitle_languages','onepush_provider',
 'candidate_source_priority','radar_channels','media_p115_api_bases','media_guangya_api_bases']);
/* TG 绑定回填：先给机器人发消息，再读最近私聊回填
   chat_id/admin_id（确认本人后才填，保存才生效）。 */
function tgBindBlock(){
 const wrap=el('div','tg-bind');
 wrap.innerHTML='<h3>绑定机器人管理员（免手填 ID）</h3>'+
  '<p class="muted small">步骤：填上方 Bot Token 并保存 → 在 Telegram 给机器人发一条消息（如 /start）→ 点「读取并回填」。轮询开启时不能读取（会冲突），请先关轮询或手填。</p>';
 const row=el('div','btn-row');
 row.append(probeBtn('测试机器人','tg'));
 const bind=opBtn('读取并回填 ID',async()=>{bind.disabled=true;
  try{const r=await runProbe('tg_bind','',true);
   if(!r.ok){toastError(r.message);return}
   if(!await confirmModal('读到最近私聊：'+(r.from_name||'未知')+
     '，chat_id='+r.chat_id+'，admin_id='+r.admin_id+'。确认是本人？回填后仍需点保存。',
     {title:'绑定确认',okLabel:'确认回填',danger:true}))return;
   const chat=document.getElementById('set-tg_chat_id');
   const admin=document.getElementById('set-tg_admin_id');
   if(chat)chat.value=String(r.chat_id);
   if(admin){const ids=admin.value.split(/[,，\s]+/).filter(Boolean);
    if(!ids.includes(String(r.admin_id)))ids.push(String(r.admin_id));
    admin.value=ids.join(',')}
   toast('已回填，检查后点保存')}catch(e){toastError(e.message)}
  bind.disabled=false},'btn-primary');
 row.append(bind);wrap.append(row);return wrap}
/* B7 凭据组总览：统一状态 + 测试 + 定位编辑（编辑仍只在
   各分组一处，不重复渲染输入框）。 */
function credentialSummaryCard(locate){
 const c=sectionCard('凭据组（统一探活）');c.classList.add('settings-section');
 c.append(el('p','muted small','密钥只显示状态不回显；「已设置」表示已保存未探活，「已登录/已过期」来自探活或网盘健康检查。'));
 const list=el('div','list');c.append(list);
 CRED_GROUPS.forEach(([name,keys,slug,kind])=>{
  const states=keys.map(k=>credStateOf(k,settingsByKey[k]));
  const worst=states.find(x=>x.cls==='badge-err')||states.find(x=>x.cls==='badge-warn')||
   states.find(x=>x.cls==='badge-ok')||states[0];
  const ops=[];
  if(kind)ops.push(probeBtn('测试',kind));
  ops.push(opBtn('定位',()=>locate(slug)));
  const card=recCard(name,
   `<span class="badge ${worst.cls}" data-cred-group="${esc(name)}">${worst.label}</span>`+
   `<span>${keys.map(k=>esc(fieldLabel(k).replace(/（.*）$/,''))).join(' · ')}</span>`,ops);
  card.classList.add('ext-status-row');list.append(card)});
 return c}

function settingRow(key,entry){
 const secret=SECRET_KEYS.has(key)||(entry&&entry.secret);
 const row=el('div','setting-row');
 /* B7 说明 ❕：标签括号内说明拆到 ❕ 展开行，行内只留名称 */
 const fullLabel=fieldLabel(key);
 const hintMatch=/^(.+?)（(.+)）$/.exec(fullLabel);
 const label=el('label','',esc(hintMatch?hintMatch[1]:fullLabel));
 label.htmlFor='set-'+key;
 let hintBtn=null,hintEl=null;
 if(hintMatch){
  hintBtn=el('button','setting-hint-btn','i');hintBtn.type='button';
  hintBtn.title=hintMatch[2];hintBtn.setAttribute('aria-label',hintMatch[1]+' 说明');
  hintBtn.setAttribute('aria-expanded','false');
  hintEl=el('div','setting-hint',esc(hintMatch[2]));hintEl.hidden=true;
  hintBtn.onclick=()=>{hintEl.hidden=!hintEl.hidden;
   hintBtn.setAttribute('aria-expanded',hintEl.hidden?'false':'true')};
 }
 let input,control;
 if(BOOL_KEYS.has(key)){
  /* 布尔项真开关靠右：左文右开关，不用开/关下拉。checkbox 的
     value 与 checked 同步为 1/0，saveSettingsIn 沿用原契约。 */
  const on=parseBoolSetting(key,entry
   ?(entry.has_value?entry.value:(entry.default_value??entry.value)):'');
  const made=makeSwitch(on,fieldLabel(key));
  input=made.cb;control=made.sw;
  input.value=on?'1':'0';
  input.onchange=()=>{input.value=input.checked?'1':'0'};
  row.style.cssText='display:flex;flex-direction:row;align-items:center;gap:14px';
  label.style.flex='1';label.style.minWidth='0';
 }else if(STRUCTURED_KEYS.has(key)){
  const made=structuredControl(key,entry);input=made.input;control=made.control;
 }else{input=el('input');input.type=secret?'password':'text';
  /* 生效值：已存值优先，未存显示服务端默认（B3)；original
     记生效值，未改动保存不会把默认值物化落库。 */
  input.value=secret?'':(entry
   ?(entry.has_value?entry.value:(entry.default_value??entry.value??'')):'');
  input.placeholder=secret?(entry&&entry.has_value?'留空不改':'输入新密钥'):'';
  control=input}
 input.id='set-'+key;input.dataset.settingKey=key;input.dataset.secret=secret?'1':'';
 input.dataset.original=secret?'':input.value;
 let badge=null;
 if(secret){const st=credStateOf(key,entry);
  badge=el('span','badge '+st.cls,st.label);badge.dataset.credBadge=key}
 row.append(label);if(hintBtn)row.append(hintBtn);
 row.append(control);if(badge)row.append(badge);
 const probeKind=PROBE_KIND_BY_KEY[key];
 if(secret&&probeKind)row.append(opBtn('测试',async()=>{
  if(input.value){toast('有未保存的新密钥，请先保存再测试（探活只用已保存凭据）');return}
  try{await runProbe(probeKind)}catch(e){toastError(e.message)}}));
 if(hintEl)row.append(hintEl);
 if(AUTO_KEYS.has(key))row.append(autoBlock(key,entry,input));
 if(key==='ai_base_url'||key==='ai_model')row.append(probeBtn('测试 AI 接口','ai',null,()=>{
  const dirty=['ai_base_url','ai_model','ai_api_key'].some(k=>{
   const i=document.getElementById('set-'+k);
   return i&&i.value&&i.value!==i.dataset.original});
  if(dirty){toast('AI 设置有未保存修改，请先保存再测试');return true}return false}));
 return row;
}
/* B6 危险开关二次确认：保存前逐项核对危险方向变更，后果
   一句话；取消则整卡不保存（不留半截）。只拦危险方向，
   关掉/调严不拦。 */
function dangerMessage(key,oldV,newV){
 const on=(o,n)=>o!=='1'&&n==='1',off=(o,n)=>o==='1'&&n!=='1';
 const num=v=>{const n=parseFloat(v);return isNaN(n)?null:n};
 const o=num(oldV),n=num(newV);
 switch(key){
  case 'cloud_write_enabled':
   return on(oldV,newV)?'开启写路径后，归档/解锁/转存将真实写入云盘，解锁可能扣积分。确定开启？':null;
  case 'auto_unlock':
   return on(oldV,newV)?'开启自动解锁后，订阅命中将自动花积分解锁（仍受每日/单轮/单条上限门控）。确定开启？':null;
  case 'tg_poll_enabled':
   return on(oldV,newV)?'开启后机器人将处理转发链接并自动转存/解锁（受门控）。确定开启？':null;
  case 'tg_watch_enabled':
   return on(oldV,newV)?'开启后将用你的 TG 账号监听已添加的群并自动处理链接（付费超上限只通知）。确定开启？':null;
  case 'qb_archive_enabled':
   return on(oldV,newV)?'开启后 qB 下载完成将自动上云 115 并归档。确定开启？':null;
  case 'media_auto_classify_enabled':
   return on(oldV,newV)?'开启后影视将按元数据自动分到对应库，库归属会变化。确定开启？':null;
  case 'archive_subtitle_only':
   return on(oldV,newV)?'开启后只归档字幕，视频文件不再归档。确定开启？':null;
  case 'navidrome_enabled':
   return on(oldV,newV)?'开启后 8360 的 Navidrome/Subsonic 接口可被播放器登录访问。确定开启？':null;
  case 'pt_enabled':
   return on(oldV,newV)?'开启 PT 后，PT 搜索、订阅轮询、站点签到与推送 qB 将恢复运行。确定开启？':null;
  case 'media_missing_delete_paused':
   return off(oldV,newV)?'取消暂停后缺失计数恢复，连续缺失的条目将被删除。确定？':null;
  case 'media_missing_integrity_gate':
   return off(oldV,newV)?'关闭完整性闸后，枚举异常时也可能计数/删除条目，有误删风险。确定关闭？':null;
  case 'media_missing_settle_hours':
   return(o!==null&&n!==null&&n<o)
    ?`缺失删除延迟结算从 ${o} 小时降到 ${n} 小时，缺失条目会更快被删除。确定？`:null;
  case 'media_missing_min_interval_minutes':
   return(o!==null&&n!==null&&n<o)
    ?`缺失删除两轮最小间隔从 ${o} 分钟降到 ${n} 分钟，删除判定会更快。确定？`:null;
  case 'unlock_daily_max':
   return(o!==null&&n!==null&&n>o)
    ?`每日解锁上限从 ${o} 提高到 ${n}，自动解锁每天可花更多积分。确定？`:null;
  case 'unlock_max_per_run':
   return(o!==null&&n!==null&&n>o)
    ?`单轮解锁上限从 ${o} 提高到 ${n}，一轮可连续解锁更多。确定？`:null;
  case 'hdhaven_direct_max_points':
   return(o!==null&&n!==null&&n>o)
    ?`HDHaven 直达上限从 ${o} 分提高到 ${n} 分，不超过 ${n} 分的候选将自动扣分解锁。确定？`:null;
  case 'unlock_max_points_per_item':
   if(o!==null&&o>0&&n===0)return'单条积分上限改为 0（不限），高价候选也可能自动解锁。确定？';
   return(o!==null&&o>0&&n!==null&&n>o)
    ?`单条积分上限从 ${o} 分提高到 ${n} 分。确定？`:null;
  case 'open_api_key':
   return newV?'设置 Open API 密钥后，持有该密钥即可调用 Open API。确定保存新密钥？':null;
  default:return null}}
async function saveSettingsIn(root){
 const inputs=[...root.querySelectorAll('[data-setting-key]')];
 const changes=inputs.filter(input=>!input.disabled&&
  !(input.dataset.secret&&!input.value)&&
  (input.dataset.secret||input.value!==input.dataset.original));
 for(const input of changes){
  const msg=dangerMessage(input.dataset.settingKey,
   input.dataset.original||'',input.value);
  if(msg&&!await confirmModal(msg,
   {title:'危险开关确认',okLabel:'确认保存',danger:true})){
   toast('已取消保存');return}}
 let saved=0;
 for(const input of changes){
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
  unlockState,['打开','/settings#settings-group-subs']]);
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
 const stored=k=>byKey[k]&&byKey[k].has_value?byKey[k].value:'';
 let mode=stored('ui_theme')||localStorage.getItem('tesea-theme')||'dark';
 let darkStyle=stored('ui_dark_style')||localStorage.getItem('tesea-dark-style')||'deepblack';
 let colorStyle=stored('ui_color_style')||localStorage.getItem('tesea-color-style')||'amber';
 const save=async()=>{applyThemeChoice(mode,darkStyle,colorStyle);render();
  try{await api('/api/settings/ui_theme',{method:'PUT',body:JSON.stringify({value:mode})});
   await api('/api/settings/ui_dark_style',{method:'PUT',body:JSON.stringify({value:darkStyle})});
   await api('/api/settings/ui_color_style',{method:'PUT',body:JSON.stringify({value:colorStyle})});
   toast('主题已保存（服务端，跨设备生效）');render()}catch(e){toastError(e.message)}};
 const render=()=>{
  wrap.innerHTML='';
  const srcOf=(k,ls)=>byKey[k]&&byKey[k].has_value?'服务端设置（跨设备）'
   :(localStorage.getItem(ls)?'本机浏览器（未同步服务端）':'内置默认');
  const effName=mode==='system'?(matchMedia('(prefers-color-scheme: light)').matches?'浅色':'暗色')
   :(mode==='light'?'浅色':'暗色');
  const pageTheme=document.documentElement.dataset.theme==='light'?'浅色':'暗色';
  wrap.append(el('p','muted small',
   '生效来源：模式='+srcOf('ui_theme','tesea-theme')+'；暗色风格='+
   srcOf('ui_dark_style','tesea-dark-style')+'；色彩='+
   srcOf('ui_color_style','tesea-color-style')+'。当前模式解析为'+effName+
   '，页面实际'+pageTheme+(effName!==pageTheme?'（本机顶栏切换未同步，点下方任意主题保存后同步服务端）':'')+'。'));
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
   <input id="guest-username" type="text" autocomplete="off" value="${esc((byKey.guest_username&&byKey.guest_username.value)||'')}"></div>
  <div class="setting-row"><label for="guest-password">访客密码（至少 8 位，启用时必填）</label>
   <input id="guest-password" type="password" autocomplete="new-password"></div>`;
 g.querySelector('#guest-enabled').checked=
  parseBoolSetting('guest_enabled',byKey.guest_enabled?byKey.guest_enabled.value:'');
 const grow=el('div','btn-row');
 const guestWasOn=parseBoolSetting('guest_enabled',
  byKey.guest_enabled?byKey.guest_enabled.value:'');
 const gsave=opBtn('保存访客设置',async()=>{
  if(!guestWasOn&&g.querySelector('#guest-enabled').checked&&
   !await confirmModal('开启访客后，访客账号可只读浏览/播放媒体库（不能改设置）。确定开启？',
    {title:'危险开关确认',okLabel:'确认开启',danger:true}))return;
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
  const scope=kForm.querySelector('#new-key-scope').value;
  const days=+kForm.querySelector('#new-key-days').value;
  if(!await confirmModal(`新建${scope==='read'?'只读':'全部权限'} API 密钥「${app}」（${days?days+' 天':'永不过期'}）？持有密钥的客户端可${scope==='read'?'查看/播放':'查看、播放并修改'}，明文只显示一次。`,
   {title:'危险开关确认',okLabel:'确认新建',danger:true}))return;
  const r=await api('/api/api-keys',{method:'POST',body:JSON.stringify({
   app_name:app,
   scope,expires_days:days})});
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
 SETTING_GROUPS.forEach(([slug,gname])=>{const a=el('a','',gname);a.href='#settings-group-'+slug;anchor.append(a)});
 const anchorWrap=el('div','settings-anchor-wrap');anchorWrap.append(anchor);body.append(anchorWrap);
 const syncAnchorFade=()=>{
  anchorWrap.classList.toggle('can-scroll-left',anchor.scrollLeft>4);
  anchorWrap.classList.toggle('can-scroll-right',
   anchor.scrollLeft<anchor.scrollWidth-anchor.clientWidth-4)};
 anchor.addEventListener('scroll',syncAnchorFade,{passive:true});
 requestAnimationFrame(syncAnchorFade);
 const panels=[];let activePanel=0;
 const showPanel=(idx,updateHash=true)=>{
  activePanel=idx;
  panels.forEach((p,i)=>{p.style.display=i===idx?'':'none'});
  [...anchor.children].forEach((a,i)=>{
   a.classList.toggle('is-active',i===idx);
   if(i===idx)a.setAttribute('aria-current','true');else a.removeAttribute('aria-current')});
  if(updateHash)history.replaceState(null,'',anchor.children[idx].getAttribute('href'));
  const chip=anchor.children[idx];
  /* 只滚锚点栏容器：chip.scrollIntoView 会连页面一起横滚，
     390px 下把布局视口撑宽（审计 scrollW 444+，同仪表盘
     2026-12-18 教训）。 */
  if(chip){const left=anchor.scrollLeft+chip.getBoundingClientRect().left
    -anchor.getBoundingClientRect().left-(anchor.clientWidth-chip.clientWidth)/2;
   anchor.scrollTo({left:Math.max(0,left),behavior:'smooth'});setTimeout(syncAnchorFade,350)}};
 [...anchor.children].forEach((a,i)=>{a.onclick=e=>{e.preventDefault();showPanel(i)}});
 let entries,cloudStatus={};
 try{[entries,cloudStatus,settingsDiscover]=await Promise.all([loadSettings(),
  api('/api/cloud/status').catch(e=>({error:e.message})),
  api('/api/settings/discover').catch(()=>null)]);
  settingsCloudStatus=cloudStatus||{};
  settingsByKey={};entries.forEach(e=>settingsByKey[e.key]=e)}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const extCard=extensionsStatusCard(entries,cloudStatus);
 extCard.append(credentialSummaryCard(slug=>{
  const gi=SETTING_GROUPS.findIndex(([s])=>s===slug);
  if(gi>=0)showPanel(gi+1)}));
 panels.push(extCard);body.append(extCard);
 const me=await api('/api/auth/me').catch(()=>({username:''}));
 const byKey={};entries.forEach(e=>byKey[e.key]=e);
 const known=new Set(['ui_theme','ui_dark_style','ui_color_style','guest_enabled','guest_username']);
 SETTING_GROUPS.forEach(([slug,gname,sections])=>{
  const group=el('div','settings-group');group.id='settings-group-'+slug;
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
   }else if(sname==='权重洗版'){
    /* 权重滑杆/方案是专用编辑器（一个编辑入口在权重洗版页），
       设置中心只留快捷跳，不重复渲染 candidate_* 键。 */
    card.append(el('p','muted','候选评分权重、配置方案与试算在权重洗版页编辑，保存后立即影响订阅候选排序（不自动洗版、不花积分）。'));
    const row=el('div','btn-row');
    const go=el('a','btn btn-primary','打开权重洗版');go.href='/meta-weight';
    row.append(go);card.append(row);
    known.add('candidate_source_priority');
    card.append(settingRow('candidate_source_priority',byKey.candidate_source_priority));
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
    row.append(save);form.append(row);
    /* C4 账号安全统一折叠：管理员密码/访客/二次验证/用户/
       API 密钥同卡分节，默认折叠，搜索命中自动展开。 */
    const fold=(title,node)=>{const d=el('details','account-fold');
     const sum=el('summary','',esc(title));
     sum.style.cssText='cursor:pointer;font-weight:700;padding:10px 0';
     d.append(sum,node);return d};
    card.append(fold('管理员用户名与密码（'+(me.username||'当前账号')+'）',form));
    card.append(fold('访客用户与二次验证',guestTotpBlock(byKey)));
    card.append(fold('用户管理与 API 密钥',accountAdminBlock()));
   }
   for(const k of keys){known.add(k);card.append(settingRow(k,byKey[k]))}
   if(sname==='Telegram设置'){card.append(tgBindBlock());card.append(tgWatchBlock())}
   if(sname==='微信设置'||sname==='OnePush设置'){
    const ch=sname==='微信设置'?'wechat':'onepush';
    const row=el('div','btn-row');
    row.append(opBtn('发送测试通知',async()=>{
     try{await saveSettingsIn(card);
      const r=await api('/api/notify/test',{method:'POST',body:JSON.stringify({channel:ch})});
      toast(r.message||'测试通知已发送')}catch(e){toastError(e.message)}}));
    card.append(row)}
   /* 备份入口在系统组导航，设置里不再重复按钮。 */
   if(sname==='系统'){card.append(envCheckBlock())}
   if(card.querySelector('[data-setting-key]')){
    const saveRow=el('div','btn-row');
    const save=opBtn('保存'+sname+(sname.endsWith('设置')?'':'设置'),async()=>{save.disabled=true;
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
 /* 跨页设置入口：自动索引逐键建行（权重/签到/追更/归档配置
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
 /* 吸底保存栏：任一卡有未保存改动即浮现，统一保存全部脏卡；
    卡内保存按钮保留为就地入口。脏判定与 saveSettingsIn 同口径。 */
 const saveBar=el('div','settings-save-bar');saveBar.hidden=true;
 const saveBarText=el('span','settings-save-bar-text','');
 const saveBarBtn=opBtn('保存全部',async()=>{
  saveBarBtn.disabled=true;
  try{for(const card of document.querySelectorAll('.settings-section')){
    if(card===crossCard)continue;
    if([...card.querySelectorAll('[data-setting-key]')].some(isDirtySetting))
     await saveSettingsIn(card)}}
  catch(e){toastError(e.message)}
  saveBarBtn.disabled=false;syncSaveBar()},'btn-primary');
 saveBar.append(saveBarText,saveBarBtn);body.append(saveBar);
 function isDirtySetting(input){
  return !input.disabled&&((input.dataset.secret&&!!input.value)||
   (!input.dataset.secret&&input.value!==input.dataset.original))}
 function syncSaveBar(){
  if(!saveBar.isConnected)return;
  const n=[...document.querySelectorAll('.settings-section [data-setting-key]')]
   .filter(isDirtySetting).length;
  saveBar.hidden=!n;
  if(n)saveBarText.textContent=n+' 项未保存';
  document.body.classList.toggle('settings-dirty',!!n)}
 body.addEventListener('input',syncSaveBar);
 body.addEventListener('change',syncSaveBar);
 const saveBarTimer=setInterval(()=>{if(!saveBar.isConnected){
  clearInterval(saveBarTimer);document.body.classList.remove('settings-dirty');return}
  syncSaveBar()},700);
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
    row.style.display=hit?'':'none';if(hit){shown++;cardShown++;
     const d=row.closest('details');if(d&&q)d.open=true}});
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
 if(pan)initial=1; /* 网盘账号在常规设置组（panels[1]) */
 else{const m=/^#settings-group-([a-z-]+|\d+)$/.exec(location.hash);
  if(m){const legacy=[0,1,2,3,4,5,10]; /* 旧数字锚点组序 */
   const gi=/^\d+$/.test(m[1])?(legacy[+m[1]]??-1)
    :SETTING_GROUPS.findIndex(([slug])=>slug===m[1]);
   if(gi>=0)initial=Math.min(gi+1,panels.length-1)}}
 showPanel(initial,false);
 if(pan){const t=document.getElementById('pan-'+pan);
  if(t)requestAnimationFrame(()=>t.scrollIntoView({block:'start'}))}
}

