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
 tg_poll_enabled:'机器人轮询（收链接转存）',ai_base_url:'AI 接口地址（Base URL）',ai_model:'AI 模型',
 ai_api_key:'AI API Key',p115_cookie:'115 登录令牌（Cookie）',
 guangya_session:'光鸭登录令牌',
 opensubtitles_api_key:'OpenSubtitles API Key',qb_url:'qB 地址（可自动探测，高级可手填覆盖）',qb_username:'qB 用户名',
 qb_password:'qB 密码',media_auto_scan_hours:'自动扫描间隔（小时，0 关闭）',
 scan_warm_cache_enabled:'扫描后预热网盘路径缓存（115/光鸭按登录态参与，首播免冷列目录）',
 server_name:'服务器名称',log_retention_days:'日志保留天数',
 media_missing_min_interval_minutes:'缺失删除两轮最小间隔（分钟，0 关闭）',media_missing_delete_paused:'暂停缺失计数/删除（排查 mass-missing 时开）',media_missing_integrity_gate:'缺失删除完整性闸（复枚举指纹一致才计数/删除）',qb_archive_enabled:'下载完成自动归档（先上云 115 再归档）',backup_keep:'备份保留份数',
 checkin_enabled:'每日自动签到',p115_checkin_enabled:'115 自动签到（枫叶）',
 pt_enabled:'启用 PT（搜索/订阅轮询/签到/推送）',pt_free_first:'PT 搜索免费优先',
 prefetch_next_episode:'播放预热：播放成功后后台预取同剧下一集直链',archive_api_enabled:'归档走网盘 API（115/光鸭按登录态参与）',
 candidate_score_weight_resolution:'分辨率权重',candidate_score_weight_size:'体积权重',
 candidate_score_weight_release_type:'资源类型权重',candidate_score_weight_dolby_vision:'杜比视界权重',
 candidate_score_weight_dynamic_range:'动态范围权重',candidate_score_weight_codec:'视频编码权重',
 candidate_wash_multi_version:'启用多版本共存',candidate_wash_profiles:'权重洗版配置方案',
 candidate_wash_active:'当前权重洗版配置',
 candidate_score_weight_source:'来源权重',candidate_score_weight_subtitle:'字幕权重',
 candidate_source_priority:'来源优先级（越靠前越优先，结构化排序）',subs_poll_interval_sec:'订阅轮询间隔（秒）',discover_hot_min_rating:'发现热播最低评分（投票≥20时，手动订阅）',hot_auto_subscribe_enabled:'热播剧自动订阅',hot_auto_subscribe_daily_max:'每日自动订阅上限（部）',hot_auto_subscribe_min_rating:'热播自动订阅最低评分',hot_auto_subscribe_min_votes:'热播自动订阅最低投票数',library_auto_follow_enabled:'库内缺集自动追更',library_auto_follow_daily_max:'每日补建追更上限（部）',radar_channels:'雷达频道（按名/链接验证添加）',
 radar_poll_interval_sec:'雷达轮询间隔（秒）',unlock_max_points_per_item:'单条积分上限（0 付费暂停）',unlock_max_points_unlimited:'单条积分不限（显式开关，危险）',
 unlock_min_balance_reserve:'积分保留下限',daily_briefing_time:'每日简报时刻（HH:MM）',tg_chat_id:'Chat ID',tg_allowed_user_ids:'允许的命令用户（逗号分隔）',
 tg_notify_enabled:'启用 Telegram 通知（总开关）',tg_notify_daily_briefing:'每日追更简报',
 tg_watch_enabled:'启用 TG 账号监听转发',tg_watch_api_id:'TG 监听 api_id（my.telegram.org）',
 tg_watch_api_hash:'TG 监听 api_hash',tg_watch_rate_per_min:'TG 监听每分钟最多处理链接数',
 tg_watch_keywords:'TG 监听关键词白名单（每行一个关键词，留空=全部转发；填了之后消息须含任一关键词才转发链接，大小写不敏感）',
 drive_min_interval_sec:'网盘请求最小间隔（秒，0.3–5；留空=115:0.8/光鸭:0.35）',
 p115_target_dir:'115 转存落点（最近接收）',p115_recycle_password:'115 回收站安全密钥（6 位，12 小时清空用）',
 guangya_target_dir:'光鸭目标目录',
 hdhaven_api_base:'HDHaven API 基址',jying_host:'聚影接口地址',url_cache_expire:'直链缓存时长（秒，默认 259200=3 天，到期前自动提前刷新）',ua_strategy:'UA 策略',
 guangya_access_token:'光鸭访问令牌',
 guangya_refresh_token:'光鸭刷新令牌',hdhaven_access_token:'HDHaven 访问令牌',
 hdhaven_app_id:'HDHaven 应用 ID',hdhaven_app_key:'HDHaven 应用密钥',
 jying_token:'聚影令牌（解锁用）',jying_api_key:'聚影个人 API Key（查询/签到）',
 archive_confidence_threshold:'归档匹配置信度阈值（0-1）',metadata_auto_backfill_enabled:'元数据自动补齐（合集/时长/演员表）',emby_hide_music_library:'Emby 隐藏音乐库（音乐走 8360）',
 mappings_json:'目录映射（结构化编辑，保存为 JSON 数组）',media_guangya_api_bases:'光鸭 API 基址（挂载前缀→云盘基路径）',
 media_guangya_mount_prefix:'光鸭挂载路径前缀',media_p115_api_bases:'115 API 基址（挂载前缀→云盘基路径）',
 media_p115_mount_prefix:'115 挂载路径前缀',opensubtitles_password:'OpenSubtitles 密码',
 opensubtitles_username:'OpenSubtitles 用户名',pt_min_seeders:'PT 最少做种数',
 qb_archive_retry_max:'qB 归档重试上限',qb_archive_task_id:'qB 归档任务 ID',
 qb_download_dir:'qB 下载目录',qb_poll_interval_sec:'qB 轮询间隔（秒）',
 subtitle_daily_max:'字幕每日补全上限',subtitle_interval_sec:'字幕补全间隔（秒）',
 subtitle_languages:'字幕语言（多选排序，越靠前越优先）',subtitle_provider:'字幕来源',ua_fixed:'固定 UA（UA 策略为固定时）',media_missing_settle_hours:'缺失删除延迟结算（小时，默认24）',login_alert_enabled:'网盘掉登录 TG 告警',new_ip_login_alert_enabled:'新 IP 登录 TG 提醒',notify_batch_enabled:'通知 5 秒聚批防刷屏',notify_template:'通知模板（{title} {count} {time}）',archive_subtitle_only:'仅归档字幕模式（不动视频）',open_api_key:'API Token（自己设置，给外部脚本调用 Tesea 用；不用就留空关闭）',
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
 music_source_priority:'音乐源预设（国内优先/国外优先）',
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
 'scan_warm_cache_enabled','qb_archive_enabled','checkin_enabled',
 'p115_checkin_enabled','pt_enabled','pt_free_first','unlock_max_points_unlimited',
 'prefetch_next_episode','archive_api_enabled',
 'tg_notify_enabled','tg_notify_daily_briefing','wechat_notify_enabled','onepush_notify_enabled','notify_event_archive','notify_event_subs','notify_event_sync','guest_enabled','media_missing_delete_paused','media_missing_integrity_gate','metadata_auto_backfill_enabled','emby_hide_music_library','candidate_wash_multi_version','login_alert_enabled','new_ip_login_alert_enabled','notify_batch_enabled','archive_subtitle_only','media_auto_classify_enabled','media_music_scrape_enabled','music_scrape_domestic_enabled','music_scrape_foreign_enabled','music_lyrics_prefetch_enabled','music_avatar_enabled','music_compilation_scrape_enabled','music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled','music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled','navidrome_enabled','search_tokenized','search_similarity_enabled','search_tmdb_persist','hot_auto_subscribe_enabled','library_auto_follow_enabled']);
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
  ['媒体服务端（自建）',['server_name','media_auto_scan_hours','media_missing_min_interval_minutes','media_missing_delete_paused','media_missing_integrity_gate','media_missing_settle_hours','scan_warm_cache_enabled','metadata_auto_backfill_enabled','media_auto_classify_enabled','mappings_json']]]],
 ['notify','通知',[['Telegram设置',['tg_notify_enabled','tg_poll_enabled','tg_bot_token','tg_chat_id','tg_allowed_user_ids','tg_admin_id','tg_watch_enabled','tg_watch_api_id','tg_watch_api_hash','tg_watch_rate_per_min','tg_watch_keywords','tg_notify_daily_briefing','daily_briefing_time']],
  ['微信设置',['wechat_notify_enabled','wechat_webhook_url']],
  ['OnePush设置',['onepush_notify_enabled','onepush_provider','onepush_url','onepush_token']],
  ['通知事件',['notify_event_archive','notify_event_subs','notify_event_sync','login_alert_enabled','new_ip_login_alert_enabled','notify_batch_enabled','notify_template']]]],
 ['appearance','外观主题',[['主题外观',[]]]],
 ['media','媒体服务端',[['媒体服务',['tmdb_api_key','tmdb_language','tmdb_rate_ms','ai_base_url','ai_model','ai_api_key','opensubtitles_api_key','opensubtitles_username','opensubtitles_password','subtitle_provider','subtitle_languages','subtitle_daily_max','subtitle_interval_sec']],
  ['音乐（8360）',['media_music_scrape_enabled','music_scrape_batch','music_scrape_domestic_enabled','music_scrape_foreign_enabled','music_lyrics_prefetch_enabled','music_avatar_enabled','music_source_priority','music_lyrics_source','music_compilation_scrape_enabled','music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled','music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled','navidrome_enabled','emby_hide_music_library']],
  ['播放',['ua_strategy','ua_fixed','url_cache_expire','drive_min_interval_sec','prefetch_next_episode','media_p115_mount_prefix','media_p115_api_bases','media_guangya_mount_prefix','media_guangya_api_bases']]]],
 ['cloud','网盘与转存',[['归档触发（轮询）',['cloud_write_enabled','archive_api_enabled','archive_subtitle_only']],
  ['下载器',['qb_url','qb_username','qb_password','qb_archive_enabled','qb_poll_interval_sec','qb_archive_retry_max','qb_archive_task_id','qb_download_dir']]]],
 ['sources','资源站与雷达',[['HDHaven',['hdhaven_app_id','hdhaven_app_key','hdhaven_access_token','hdhaven_api_base']],
  ['聚影与雷达',['jying_api_key','jying_token','jying_host','radar_channels','radar_poll_interval_sec']],
  ['PT',['pt_free_first','pt_min_seeders']]]],
 ['subs','追更',[['解锁门控',['auto_unlock','unlock_daily_max','unlock_max_per_run','unlock_max_points_per_item','unlock_max_points_unlimited','unlock_min_balance_reserve','hdhaven_direct_max_points']],
  ['调度',['subs_poll_interval_sec']],
  ['转存目标目录',['guangya_target_dir','p115_target_dir']],
  ['发现与热播',['discover_hot_min_rating','hot_auto_subscribe_enabled','hot_auto_subscribe_daily_max','hot_auto_subscribe_min_rating','hot_auto_subscribe_min_votes','library_auto_follow_enabled','library_auto_follow_daily_max']]]],
 ['wash','权重洗版',[['权重洗版',[]]]],
 ['general-config','归档配置',[['搜索设置',['search_tokenized','search_similarity_enabled','archive_confidence_threshold','search_tmdb_persist','search_cache_hours','search_rules_cron']]]],
 ['checkin-pt','签到与PT',[['签到',['checkin_enabled','p115_checkin_enabled','checkin_time']],
  ['PT总开关',['pt_enabled','pt_checkin_time']]]],
 ['system','系统与维护',[['账号与安全',[]],
  ['系统',['backup_keep','log_retention_days']]]]];
/* D1 三层（2026-12-26):常用约20键默认展开，其余非密钥项进
   各卡「高级设置」折叠，危险键独立「危险区」面板集中确认。
   密钥行不折叠（登录态要一眼可见）。 */
const COMMON_KEYS=new Set(['server_name','media_auto_scan_hours',
 'metadata_auto_backfill_enabled','scan_warm_cache_enabled',
 'archive_api_enabled','tmdb_language','ai_base_url','ai_model',
 'subtitle_daily_max','discover_hot_min_rating',
 'subs_poll_interval_sec','checkin_enabled','tg_notify_enabled','tg_poll_enabled',
 'media_music_scrape_enabled','music_source_priority','qb_url',
 'public_url','file_manager_root','backup_keep',
 'archive_confidence_threshold','drive_min_interval_sec',
 'prefetch_next_episode','tg_watch_keywords']);
const DANGER_ZONE_KEYS=new Set(['cloud_write_enabled','auto_unlock',
 'unlock_daily_max','unlock_max_per_run','unlock_max_points_per_item',
 'unlock_max_points_unlimited','hdhaven_direct_max_points',
 'open_api_key']);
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
 return (d.defaults||{})[key]||''}
const AUTO_KEYS=new Set(['public_url','qb_url','tmdb_base_url','file_manager_root',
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
 if(key==='public_url')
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
 if(key==='music_source_priority'){
  /* A3 预设：国内/国外优先；逐源开关在高级折叠里微调 */
  const sel=el('select');sel.setAttribute('aria-label','音乐源预设');
  [['domestic_first','国内优先（网易云/QQ/酷狗先行）'],
   ['foreign_first','国外优先（iTunes/Deezer/MusicBrainz 先行）']].forEach(([v,label])=>{
   const o=el('option','',esc(label));o.value=v;sel.append(o)});
  sel.value=input.value==='foreign_first'?'foreign_first':'domestic_first';
  sel.onchange=()=>{sync(sel.value);applyMusicPreset(sel.value)};
  wrap.append(sel,input);return{control:wrap,input}}
 if(key==='ai_model'){
  /* D2: 拉 /models 下拉选；手填仍可（输入框即高级覆盖） */
  const text=el('input');text.type='text';text.value=input.value;
  text.placeholder='模型名，如 qwen3:8b';text.setAttribute('aria-label','AI 模型');
  text.oninput=()=>sync(text.value.trim());
  const sel=el('select');sel.setAttribute('aria-label','从接口模型列表选择');
  sel.hidden=true;
  const fill=opBtn('拉取模型列表',async()=>{
   fill.disabled=true;fill.textContent='拉取中…';
   try{const r=await runProbe('ai_models','',true);
    if(!r.ok||!(r.models||[]).length){toastError(r.message||'没读到模型');return}
    sel.innerHTML='';
    r.models.forEach(m=>{const o=el('option','',esc(m));o.value=m;sel.append(o)});
    if(r.models.includes(text.value))sel.value=text.value;
    sel.hidden=false;toast(r.message+'，选一个填入后保存')}
   catch(e){toastError(e.message)}
   fill.disabled=false;fill.textContent='拉取模型列表'});
  sel.onchange=()=>{text.value=sel.value;sync(sel.value)};
  const row=el('div');row.style.cssText='display:flex;gap:8px;flex-wrap:wrap;align-items:center';
  row.append(text,fill,sel);
  wrap.append(row,input);return{control:wrap,input}}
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
 if(key==='tg_watch_keywords'){
  /* 关键词白名单：每行一个，增删就是编辑行，保存生效；
     留空=全部转发。计数行随输入更新。 */
  const ta=el('textarea');
  ta.value=input.value;ta.rows=4;
  ta.placeholder='每行一个关键词，如：\n4K\n国漫\nMovie';
  ta.setAttribute('aria-label','TG 监听关键词白名单，每行一个');
  ta.style.cssText='width:100%;box-sizing:border-box;font-size:16px;min-height:96px;resize:vertical';
  const note=el('p','muted small');
  const paint=()=>{
   const kws=[...new Set(ta.value.split('\n').map(v=>v.trim()).filter(Boolean))];
   note.textContent=kws.length
    ?`白名单 ${kws.length} 个词：消息须含任一关键词才转发（大小写不敏感），保存后生效。`
    :'白名单为空：监听群的媒体链接全部转发。'};
  ta.oninput=()=>{sync(ta.value);paint()};
  paint();
  wrap.append(ta,note,input);return{control:wrap,input}}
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
 'candidate_source_priority','radar_channels','media_p115_api_bases','media_guangya_api_bases',
 'music_source_priority','ai_model','tg_watch_keywords']);
/* A3 音乐源预设应用：预设同时把逐源开关切到对应组合
   （国内预设=国内源开+国外源开但国内先行；国外预设反之；
   逐源微调在高级折叠里改，保存才生效）。 */
function applyMusicPreset(preset){
 const domestic=['music_src_netease_enabled','music_src_qq_enabled','music_src_kugou_enabled'];
 const foreign=['music_src_itunes_enabled','music_src_deezer_enabled','music_src_musicbrainz_enabled'];
 const setSwitch=(key,on)=>{const i=document.getElementById('set-'+key);
  if(i){i.checked=on;i.value=on?'1':'0'}};
 /* 两组都保持开启、只换先后，避免预设把源关死；关源是高级微调 */
 domestic.forEach(k=>setSwitch(k,true));
 foreign.forEach(k=>setSwitch(k,true));
 setSwitch('music_scrape_domestic_enabled',true);
 setSwitch('music_scrape_foreign_enabled',true);
 toast(preset==='foreign_first'?'已切国外优先预设（逐源开关在高级里微调），保存后生效'
  :'已切国内优先预设（逐源开关在高级里微调），保存后生效')}
/* TG 绑定回填：先给机器人发消息，再读最近私聊回填
   chat_id/admin_id（确认本人后才填，保存才生效）。 */
function tgBindBlock(){
 const wrap=el('div','tg-bind');
 wrap.innerHTML='<h3>绑定机器人管理员（免手填 ID）</h3>';
 wrap.append(infoToggle(el('p','muted small','步骤：填上方 Bot Token 并保存 → 在 Telegram 给机器人发一条消息（如 /start）→ 点「读取并回填」。轮询开启时不能读取（会冲突），请先关轮询或手填。')));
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
/* HDHaven 一键重绑（2026-12-27 恢复）：不用找 key，点按钮
   同页跳HDHaven登录授权，回调自动换令牌。回调被拒时用原回调
   授权，再把跳转链接/code 粘贴回来完成。 */
function hdhavenBindBlock(){
 const wrap=el('div','hdhaven-bind');
 const row=el('div','btn-row');
 const go=async legacy=>{
  try{const r=await api('/api/hdhaven/oauth/start',{method:'POST',
   body:JSON.stringify({legacy_redirect:!!legacy})});
   location.assign(r.url)}catch(e){toastError(e.message)}};
 row.append(opBtn('重新绑定 HDHaven',()=>go(false),'btn-primary'));
 row.append(probeBtn('测试连接','hdhaven'));
 wrap.append(row);
 wrap.append(infoToggle(el('p','muted small','点「重新绑定」跳到HDHaven站登录并授权，自动跳回完成绑定，不用填任何 key。若HDHaven提示回调地址不匹配，改点下方「用原回调地址授权」，授权后浏览器会停在打不开的旧地址，把地址栏完整链接复制回来粘贴提交。')));
 const fold=el('details','advanced-fold');
 const sum=el('summary','','回调被拒时：用原回调地址授权+粘贴');
 sum.style.cssText='cursor:pointer;font-weight:700;padding:10px 0';
 fold.append(sum);
 const row2=el('div','btn-row');
 row2.append(opBtn('用原回调地址授权',()=>go(true)));
 fold.append(row2);
 const input=el('input');input.type='text';
 input.placeholder='粘贴授权后跳转链接或 code';
 input.setAttribute('aria-label','粘贴授权链接或 code');
 const row3=el('div','btn-row');
 row3.append(opBtn('提交粘贴完成绑定',async()=>{
  if(!input.value.trim()){toast('先粘贴跳转链接或 code');return}
  try{const r=await api('/api/hdhaven/oauth/complete',{method:'POST',
   body:JSON.stringify({input:input.value.trim()})});
   toast('HDHaven 绑定成功'+(r.name?'（'+r.name+'）':''));
   invalidateSettings();setTimeout(()=>location.reload(),800)}
  catch(e){toastError(e.message)}},'btn-primary'));
 fold.append(input,row3);wrap.append(fold);return wrap}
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
 if(key==='open_api_key'){
  /* API Token 是自设密钥：crypto 随机生成填入并明文显示
     一次供复制，保存后仍按 secret 语义清空输入框。 */
  const genRow=el('div','btn-row');
  genRow.append(opBtn('自动生成',()=>{
   const bytes=new Uint8Array(32);crypto.getRandomValues(bytes);
   input.value=[...bytes].map(b=>b.toString(16).padStart(2,'0')).join('');
   input.type='text';
   input.dispatchEvent(new Event('input',{bubbles:true}));
   toast('已生成，复制后点保存生效')},'btn-primary'));
  genRow.append(opBtn('复制',async()=>{
   if(!input.value){toast('先点自动生成');return}
   try{await navigator.clipboard.writeText(input.value);toast('已复制')}
   catch(e){input.select();toast('复制失败，请手动复制')}}));
  row.append(genRow)}
 if(AUTO_KEYS.has(key))row.append(autoBlock(key,entry,input));
 if(key==='ai_base_url')row.append(probeBtn('测试 AI 接口','ai',null,()=>{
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
   if(n!==null&&n>50)return`每日解锁上限 ${n} 超过软上限 50，自动解锁每天可花很多积分。确定？`;
   return(o!==null&&n!==null&&n>o)
    ?`每日解锁上限从 ${o} 提高到 ${n}，自动解锁每天可花更多积分。确定？`:null;
  case 'unlock_max_per_run':
   return(o!==null&&n!==null&&n>o)
    ?`单轮解锁上限从 ${o} 提高到 ${n}，一轮可连续解锁更多。确定？`:null;
  case 'hdhaven_direct_max_points':
   if(n!==null&&n>100)return`HDHaven 直达上限 ${n} 分超过软上限 100，不超过 ${n} 分的候选将自动扣分解锁。确定？`;
   return(o!==null&&n!==null&&n>o)
    ?`HDHaven 直达上限从 ${o} 分提高到 ${n} 分，不超过 ${n} 分的候选将自动扣分解锁。确定？`:null;
  case 'unlock_max_points_per_item':
   if(n!==null&&n>100)return`单条积分上限 ${n} 分超过软上限 100。确定？`;
   return(o!==null&&n!==null&&n>o)
    ?`单条积分上限从 ${o} 分提高到 ${n} 分。确定？`:null;
  case 'unlock_max_points_unlimited':
   return on(oldV,newV)?'开启单条不限后，高价候选也可能自动解锁（仍受每日/单轮/直达上限门控）。确定开启？':null;
  case 'guest_enabled':
   return on(oldV,newV)?'开启访客用户后，访客账号可只读浏览媒体库。确定开启？':null;
  case 'open_api_key':
   return newV?'设置 Open API 密钥后，持有该密钥即可调用 Open API。确定保存新密钥？':null;
  default:return null}}
async function saveSettingsIn(root){
 const inputs=[...root.querySelectorAll('[data-setting-key]')];
 const changes=inputs.filter(input=>!input.disabled&&
  !(input.dataset.secret&&!input.value)&&
  (input.dataset.secret||input.value!==input.dataset.original));
 const confirmed=new Set();
 for(const input of changes){
  const msg=dangerMessage(input.dataset.settingKey,
   input.dataset.original||'',input.value);
  if(msg){if(!await confirmModal(msg,
   {title:'危险开关确认',okLabel:'确认保存',danger:true})){
   toast('已取消保存');return}
   confirmed.add(input.dataset.settingKey)}}
 let saved=0;
 for(const input of changes){
  invalidateSettings();
  /* B2/B3: only keys whose danger modal was confirmed carry
     the flags; the server gate rejects anything else. */
  const ok=confirmed.has(input.dataset.settingKey);
  await api('/api/settings/'+encodeURIComponent(input.dataset.settingKey),
   {method:'PUT',body:JSON.stringify({value:input.value,secret:!!input.dataset.secret,
    confirm:ok,confirm_over_limit:ok})});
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
  <span class="badge ${cls}" data-pan-badge="${drive}">${state?state.label:(logged?'已登录':'未设置')}</span></div>`;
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
function extensionsStatusCard(entries,st,extStatus,locate){
 /* C组状态卡：探活判定（/api/settings/ext-status，缓存退避），
    异常置顶标红、正常折叠摘要；过期行重新登录、未设置去配置
    跳锚点。旧 cloud/status 只作门控摘要兜底。 */
 const gates=(st&&st.gates)||{};
 const c=sectionCard('扩展状态');c.id='settings-extensions';
 c.classList.add('settings-section');
 const rows=(extStatus&&extStatus.rows)||[];
 /* 首屏不等探活（2026-12-27「设置打开很慢」）：ext-status
    异步到达前先占位，到了再整卡换新（rebuildExtCard）。 */
 if(extStatus&&extStatus.loading){
  c.append(el('p','muted small','扩展状态探活中…'));
 }else if(!rows.length){
  c.append(el('p','muted small','扩展状态加载失败'+
   (extStatus&&extStatus.error?'：'+esc(extStatus.error):'')+'，点重新加载重试。'));
  const row=el('div','btn-row');
  row.append(opBtn('重新加载',()=>location.reload()));
  c.append(row);return c}
 const stateMeta={
  ok:['已登录','badge-ok'],expired:['已过期','badge-err'],
  unconfigured:['未设置','badge-muted'],unknown:['待确认','badge-warn']};
 const fmtGB=b=>b?(b/1073741824).toFixed(1)+'GB':'';
 const detailOf=r=>{
  const parts=[];
  if(r.balance!=null)parts.push('余额 '+r.balance+' 分');
  if(r.spent_today!=null)parts.push('今日已花 '+r.spent_today+' 分');
  if(r.usage_today!=null)parts.push('今日已用 '+r.usage_today+
   (r.usage_max!=null?' / '+r.usage_max:''));
  if(r.total_bytes)parts.push('已用 '+fmtGB(r.used_bytes)+' / '+fmtGB(r.total_bytes));
  else if(r.kind==='p115'&&r.state==='ok')parts.push('空间用量接口未接入');
  if(r.last_ok_at)parts.push('最近成功 '+fmtTime(r.last_ok_at));
  if(r.consecutive_failures)parts.push('连续失败 '+r.consecutive_failures+' 次');
  if(r.last_error&&r.state!=='ok')parts.push(esc(r.last_error));
  else if(r.message&&r.state==='ok'&&r.balance==null&&!r.total_bytes)
   parts.push(esc(r.message));
  return parts.join(' · ')};
 const rowCard=r=>{
  const [label,cls]=stateMeta[r.state]||stateMeta.unknown;
  const ops=[];
  if(r.state==='expired')ops.push(opBtn('重新登录',()=>locate(r.anchor),'btn-primary'));
  else if(r.state==='unconfigured')ops.push(opBtn('去配置',()=>locate(r.anchor),'btn-primary'));
  else if(r.state==='unknown')ops.push(opBtn('去检查',()=>locate(r.anchor)));
  const card=recCard(r.name,
   `<span class="badge ${cls}">${label}</span><span>${detailOf(r)}</span>`,ops);
  card.classList.add('ext-status-row');
  if(r.state==='expired')card.style.borderColor='var(--err,#c0392b)';
  return card};
 const abnormal=rows.filter(r=>r.state!=='ok');
 const normal=rows.filter(r=>r.state==='ok');
 const list=el('div','list');c.append(list);
 abnormal.forEach(r=>list.append(rowCard(r)));
 if(normal.length){
  const fold=el('details','ext-ok-fold');
  const sum=el('summary','',`正常 ${normal.length} 项（${normal.map(r=>r.name).join('、')}）`);
  sum.style.cssText='cursor:pointer;font-weight:700;padding:10px 0';
  fold.append(sum);
  const okList=el('div','list');
  normal.forEach(r=>okList.append(rowCard(r)));
  fold.append(okList);c.append(fold)}
 const gateList=el('div','list');c.append(gateList);
 if(!st||!st.gates){
  gateList.append(el('p','muted small','门控状态读取中…'));
  return c}
 const unlockState=gates.unlock_paused?'已暂停':
  `开 · 每日上限 ${gates.unlock_daily_max} · 单轮 ${gates.unlock_max_per_run} · 今日已解锁 ${(st&&st.unlocks_today)??0}`;
 [['自动解锁',gates.unlock_paused?'已暂停':'已开启',unlockState,'subs'],
  ['云盘写路径',gates.write_enabled?'已开启':'已关闭','转存 · 归档 · 秒传','cloud']
 ].forEach(([name,state,detail,slug])=>{
  const card=recCard(name,
   `<span class="badge ${state==='已开启'?'badge-ok':'badge-muted'}">${state}</span><span>${esc(detail)}</span>`,
   [opBtn('打开',()=>locate(slug))]);
  card.classList.add('ext-status-row');gateList.append(card)});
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


/* 慢查询采样（E3，按需默认关）：手动开 60 秒窗口采样
   pg_stat_activity 中超过 500ms 的活跃查询，按脱敏形状聚合；
   不常驻、不自动跑，窗口结束自动停。 */
function slowQueryBlock(){
 const wrap=el('div','env-check');
 const row=el('div','btn-row');
 const out=el('div','list');
 const render=r=>{
  out.innerHTML='';
  const head=recCard('慢查询采样（默认关）',
   `<span class="badge ${r.running?'badge-warn':'badge-muted'}">${r.running?'采样中':'未开启'}</span>`+
   `<span>${r.running?'阈值 '+r.threshold_ms+'ms · 到 '+esc(fmtTime(r.ends_at))+' 自动停':'点开始采样后 60 秒内统计超过 500ms 的查询'}</span>`+
   (r.error?`<span>${esc(r.error)}</span>`:''));
  head.classList.add('ext-status-row');out.append(head);
  (r.shapes||[]).forEach(sh=>{
   const card=recCard('最长 '+sh.max_ms+'ms · 采样 '+sh.samples+' 次',
    `<span>${esc(sh.query)}</span>`+
    (sh.wait_event?`<span>等待 ${esc(sh.wait_event)}</span>`:'')+
    `<span>${esc(fmtTime(sh.last_seen))}</span>`);
   card.classList.add('ext-status-row');out.append(card)});
  if(r.started_at&&!(r.shapes||[]).length&&!r.running){
   const card=recCard('本轮无慢查询','<span>窗口内没有超过阈值的活跃查询</span>');
   card.classList.add('ext-status-row');out.append(card)}};
 const refresh=async()=>{try{render(await api('/api/system/slow-queries'))}catch(e){}};
 const startBtn=opBtn('开始采样 60 秒',async()=>{
  try{render(await api('/api/system/slow-queries/start',{method:'POST',body:JSON.stringify({seconds:60,threshold_ms:500})}));
   const iv=setInterval(async()=>{const r=await api('/api/system/slow-queries').catch(()=>null);
    if(r){render(r);if(!r.running)clearInterval(iv)}},3000);
   setTimeout(()=>clearInterval(iv),70000);
  }catch(e){toastError(e.message)}});
 const stopBtn=opBtn('停止',async()=>{
  try{render(await api('/api/system/slow-queries/stop',{method:'POST',body:JSON.stringify({})}))}catch(e){toastError(e.message)}});
 row.append(startBtn,stopBtn);wrap.append(row,out);refresh();return wrap;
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
 wrap.innerHTML='<h3>TG 账号监听转发</h3>';
 wrap.append(infoToggle(el('p','muted small','用你的 TG 账号监听指定群的新消息，识别 115/光鸭/HDHaven/聚影链接自动转存；付费超上限只发机器人通知、不扣分。步骤：填上方 api_id/api_hash 并保存 → 登录账号 → 添加监听群（群名/@用户名/邀请链接）。')));
 const statusBox=el('div','tgwatch-status');wrap.append(statusBox);
 const actionBox=el('div','tgwatch-actions');wrap.append(actionBox);
 const groupBox=el('div','tgwatch-groups');wrap.append(groupBox);
 const STATE_LABEL={unconfigured:'未配置 api_id/api_hash',disabled:'已关闭',connecting:'连接中…',
  logged_out:'未登录',waiting_code:'等待验证码',waiting_password:'等待两步验证密码',
  waiting_qr:'等待扫码',logged_in:'监听中',error:'连接异常'};
 let timer=null;
 /* 登录输入草稿 + 上次渲染签名：状态每 3 秒轮询一次，
    此前 renderActions/renderGroups 无条件重建 DOM，验证码/
    手机号/群名输入框被反复销毁重建——打字被清、焦点丢失、
    占位符与已输入数字重叠（2026-12-26 用户视频）。
    现在同状态不重建动作区、群列表不变不重建，草稿值跨
    状态切换也保留。 */
 const draft={code:'',phone:'',password:'',group:''};
 let lastActionState='',lastGroupKey='',lastStatusHTML='';
 const inputFocused=()=>{const a=document.activeElement;
  return !!(a&&wrap.contains(a)&&/^(INPUT|TEXTAREA|SELECT)$/.test(a.tagName))};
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
  const statusHTML=`<div class="pan-head"><span class="badge ${cls}">${esc(STATE_LABEL[st.state]||st.state)}</span>`+
   `<span class="muted small">${acct}</span></div>`+
   `<p class="muted small">监听群 ${st.group_count||0} 个 · ${last} · 已处理链接 ${c.handled||0} · 去重 ${c.deduped||0} · 限频 ${c.rate_limited||0}`+
   `${(st.keywords||[]).length?` · 关键词白名单 ${st.keywords.length} 个词 · 已过滤 ${c.keyword_filtered||0}`:' · 关键词白名单未设（全部转发）'}`+
   `${st.last_event?` · 最近处理：${esc(st.last_event.group)} ${esc(st.last_event.kind)} ${esc(st.last_event.status)}`:''}`+
   `${st.error?`<br>${esc(st.error)}`:''}</p>`;
  /* 内容没变不重绘：每 3 秒 innerHTML 重建是页面闪跳来源之一 */
  if(statusHTML!==lastStatusHTML){lastStatusHTML=statusHTML;statusBox.innerHTML=statusHTML}
  if(st.state!==lastActionState){lastActionState=st.state;renderActions(st)}
  else if(st.state==='waiting_qr'&&st.qr_image){
   const img=actionBox.querySelector('.pan-qr-img');
   if(img&&img.src!==st.qr_image)img.src=st.qr_image;
   else if(!img)renderActions(st)}
  const groupKey=JSON.stringify(st.groups||[]);
  if(groupKey!==lastGroupKey){lastGroupKey=groupKey;renderGroups(st)}
  const transient=['connecting','waiting_code','waiting_password','waiting_qr'].includes(st.state);
  if(transient&&!timer)timer=setInterval(()=>{
   if(!wrap.isConnected){clearInterval(timer);timer=null;return}
   /* 输入聚焦期间暂停轮询刷新：不抢焦点、不闪跳、不清值。
      提交按钮/回车会主动 refresh，状态变化不会漏。 */
   if(inputFocused())return;
   refresh()},3000);
  if(!transient&&timer){clearInterval(timer);timer=null}};
 const row=(...nodes)=>{const r=el('div','btn-row');nodes.forEach(n=>r.append(n));return r};
 const input=(type,ph,ac,draftKey)=>{const i=el('input');i.type=type;i.placeholder=ph;
  i.autocomplete=ac||'off';i.autocapitalize='off';i.spellcheck=false;
  /* 16px 防 iOS 聚焦自动放大导致的错位/重叠感 */
  i.style.cssText='flex:1;min-width:0;font-size:16px;min-height:44px';
  if(draftKey){i.value=draft[draftKey]||'';
   i.addEventListener('input',()=>{draft[draftKey]=i.value})}
  return i};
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
   const code=input('text','输入 Telegram 验证码','one-time-code','code');
   code.inputMode='numeric';code.pattern='[0-9]*';code.maxLength=8;
   code.name='tg-login-code';code.enterKeyHint='done';
   code.setAttribute('aria-label','Telegram 登录验证码');
   const submit=opBtn('登录',async()=>{
    const v=code.value.trim();
    if(!v){toastError('请先输入验证码');code.focus();return}
    await post('/api/tgwatch/login/code',{code:v});
    draft.code='';code.value='';toast('已提交');refresh()},'btn-primary');
   code.addEventListener('keydown',e=>{
    if(e.key==='Enter'&&!e.isComposing){e.preventDefault();submit.click()}});
   actionBox.append(row(code,submit));
   setTimeout(()=>{if(code.isConnected&&!code.value)code.focus()},50);
   return}
  if(st.state==='waiting_password'){
   const pw=input('password','两步验证密码','current-password','password');
   pw.enterKeyHint='done';
   const submit=opBtn('确认',async()=>{
    await post('/api/tgwatch/login/password',{password:pw.value});
    pw.value='';draft.password='';toast('已提交');refresh()},'btn-primary');
   pw.addEventListener('keydown',e=>{
    if(e.key==='Enter'&&!e.isComposing){e.preventDefault();submit.click()}});
   actionBox.append(row(pw,submit));
   setTimeout(()=>{if(pw.isConnected&&!pw.value)pw.focus()},50);
   return}
  if(st.state==='waiting_qr'){
   if(st.qr_image){
    const img=el('img','pan-qr-img');img.alt='TG 登录二维码';img.src=st.qr_image;
    actionBox.append(img)}
   actionBox.append(el('p','muted small','用 Telegram 手机端扫码：设置 → 设备 → 扫码登录。二维码自动刷新。'));
  }
  const phone=input('tel','手机号（带区号，如 +86…）','tel','phone');
  phone.enterKeyHint='done';
  const sendCode=opBtn('获取验证码',async()=>{
   const v=phone.value.trim();
   if(!v){toastError('请先输入手机号');phone.focus();return}
   await post('/api/tgwatch/login/phone',{phone:v});
   toast('验证码已发送');refresh()},'btn-primary');
  phone.addEventListener('keydown',e=>{
   if(e.key==='Enter'&&!e.isComposing){e.preventDefault();sendCode.click()}});
  actionBox.append(row(phone,sendCode,
   opBtn('扫码登录',async()=>{
    await post('/api/tgwatch/login/qr');refresh()})))}
 function renderGroups(st){
  groupBox.innerHTML='<h4>监听群</h4>';
  const list=el('div','list');
  (st.groups||[]).forEach(g=>{
   const meta=`<span>${g.username?'@'+esc(g.username)+' · ':''}${g.kind==='channel'?'频道/超级群':'群组'}${g.joined?'':' · 未加入'}</span>`;
   const card=recCard(g.title||('群 '+g.id),meta,[opBtn('删除',async()=>{
    await api('/api/tgwatch/groups/'+g.kind+'/'+g.id,{method:'DELETE'});
    toast('已删除监听');lastGroupKey='';refresh()},'btn-danger')]);
   list.append(card)});
  if(!(st.groups||[]).length)
   list.append(el('p','muted small','还没有监听群。登录后在下面添加。'));
  groupBox.append(list);
  const addInput=input('text','群名 / @用户名 / 邀请链接（t.me/+…）','off','group');
  const candBox=el('div','list');
  const doAdd=async()=>{
   const v=addInput.value.trim();if(!v){toast('请填写群名或链接');return}
   const r=await post('/api/tgwatch/groups',{input:v});
   candBox.innerHTML='';
   if(r.group){toast('已添加监听：'+r.group.title);addInput.value='';draft.group='';lastGroupKey='';refresh();return}
   if(r.candidates&&r.candidates.length){
    candBox.append(el('p','muted small','找到多个群，点选要监听的：'));
    r.candidates.forEach(cd=>{
     candBox.append(recCard(cd.title,
      `<span>${cd.username?'@'+esc(cd.username)+' · ':''}${cd.members?cd.members+' 人 · ':''}${cd.joined?'已加入':'未加入（添加时自动加入）'}</span>`,
      [opBtn('监听这个',async()=>{
       const rr=await post('/api/tgwatch/groups/add',{kind:cd.kind,id:cd.id});
       toast('已添加监听：'+(rr.group?rr.group.title:cd.title));
       addInput.value='';draft.group='';candBox.innerHTML='';lastGroupKey='';refresh()},'btn-primary')]))});
    return}
   toast('未添加，请检查群名或链接')};
  groupBox.append(row(addInput,opBtn('添加监听群',doAdd,'btn-primary')),candBox)}
 refresh();
 return wrap;
}


/* D3 配置导出/导入/分组恢复默认：密钥只加密导出（口令），
   导入危险变更二次确认，恢复默认不删密钥。 */
function configPortabilityBlock(){
 const wrap=el('div','config-portability');
 wrap.append(el('h3','','配置备份与恢复'));
 wrap.append(el('p','muted small',
  '导出为 JSON 文件；含密钥时必须设加密口令（密钥永不明文导出）。导入会逐项校验，危险变更需确认。分组恢复默认只删该组普通设置，密钥保留。'));
 const row=el('div','btn-row');
 const exportPlain=opBtn('导出配置（不含密钥）',async()=>{
  const doc=await api('/api/settings/export',{method:'POST',
   body:JSON.stringify({include_secrets:false})});
  downloadJSON(doc,'tesea-settings.json');toast('已导出（不含密钥）')});
 const exportSecret=opBtn('导出配置（含加密密钥）',async()=>{
  const pass=await promptModal('加密口令（至少 8 位，导入时需要）');
  if(!pass)return;
  if(pass.length<8){toastError('口令至少 8 位');return}
  const doc=await api('/api/settings/export',{method:'POST',
   body:JSON.stringify({include_secrets:true,passphrase:pass})});
  downloadJSON(doc,'tesea-settings-encrypted.json');
  toast('已导出（含加密密钥，保管好口令）')});
 const fileIn=el('input');fileIn.type='file';
 fileIn.accept='.json,application/json';fileIn.hidden=true;
 const importBtn=opBtn('导入配置',()=>fileIn.click());
 fileIn.onchange=async()=>{
  const file=fileIn.files[0];fileIn.value='';if(!file)return;
  let doc;try{doc=JSON.parse(await file.text())}
  catch(_){toastError('文件不是合法 JSON');return}
  let pass='';
  if(doc.secrets_encrypted){
   pass=await promptModal('该文件含加密密钥，请输入加密口令')||'';
   if(!pass)return}
  if(!await confirmModal('导入将覆盖同名设置（危险变更另行确认），确定导入？',
    {title:'导入配置',okLabel:'导入',danger:true}))return;
  const doImport=async(confirm,over)=>{
   return api('/api/settings/import',{method:'POST',body:JSON.stringify({
    document:doc,passphrase:pass,confirm,confirm_over_limit:over})})};
  try{let r;
   try{r=await doImport(false,false)}
   catch(e){
    if(e.data&&(e.data.code==='confirm_required'||e.data.code==='confirm_over_limit_required')){
     if(!await confirmModal(e.message+'。确认后继续导入？',
       {title:'危险变更确认',okLabel:'确认导入',danger:true}))return;
     r=await doImport(true,true)}
    else throw e}
   toast('导入完成：应用 '+r.applied+' 项'+
    ((r.skipped||[]).length?'，跳过 '+r.skipped.length+' 项':''));
   invalidateSettings();setTimeout(()=>location.reload(),800)}
  catch(e){toastError(e.message)}};
 row.append(exportPlain,exportSecret,importBtn,fileIn);
 wrap.append(row);
 const resetRow=el('div','btn-row');
 const sel=el('select');sel.setAttribute('aria-label','恢复默认的分组');
 SETTING_GROUPS.forEach(([slug,gname])=>{
  const o=el('option','',esc(gname));o.value=slug;sel.append(o)});
 const resetBtn=opBtn('该组恢复默认',async()=>{
  const gname=sel.options[sel.selectedIndex].textContent;
  if(!await confirmModal('「'+gname+'」组普通设置恢复默认？密钥保留，不影响登录态。',
    {title:'恢复默认',okLabel:'恢复默认',danger:true}))return;
  try{const r=await api('/api/settings/reset-group',{method:'POST',
    body:JSON.stringify({group:sel.value,confirm:true})});
   toast('已恢复默认 '+r.reset+' 项（保留密钥 '+r.kept_secrets+' 项）');
   invalidateSettings();setTimeout(()=>location.reload(),800)}
  catch(e){toastError(e.message)}},'btn-danger');
 resetRow.append(sel,resetBtn);wrap.append(resetRow);
 return wrap}
function downloadJSON(doc,name){
 const a=document.createElement('a');
 a.href=URL.createObjectURL(new Blob([JSON.stringify(doc,null,2)],
  {type:'application/json'}));
 a.download=name;a.click();
 setTimeout(()=>URL.revokeObjectURL(a.href),2000)}

async function settingsPage(){
 const body=await shell('设置');if(!body)return;
 const hd=new URLSearchParams(location.search).get('hdhaven');
 if(hd==='ok')toast('HDHaven 绑定成功');
 if(hd==='err')toastError('HDHaven 绑定失败，可改用原回调地址授权+粘贴');
 const tools=el('div','settings-search');
 tools.innerHTML=`<div class="toolbar" style="margin:0"><input type="search" id="settings-search"
  placeholder="按名称、说明或键名搜索，如 tmdb / 解锁 / 通知" style="flex:1;min-width:200px" aria-label="搜索设置">
  <span class="muted small" id="settings-search-count" role="status"></span></div>`;
 body.append(tools);
 /* iOS 列表式导航（2026-12-27 用户选 C）：设置首页=
    分区列表（彩色图标+组名+真实状态摘要+›），点行进二级页
    只显示该组面板，顶部「‹ 设置」返回；搜索跨组（下方逻辑），
    清空回列表。深链 hash 与旧数字锚点兼容（文末解析）。 */
 const NAV_ICONS={
  ext:['#f59e0b','M3 12h4l3-8 4 16 3-8h4'],
  danger:['#ef4444','M12 3 2 21h20L12 3z M12 10v5 M12 18h.01'],
  general:['#38bdf8','M4 7h10 M18 7h2 M4 17h4 M12 17h8 M14 4v6 M8 14v6'],
  notify:['#a78bfa','M18 16v-5a6 6 0 1 0-12 0v5l-2 3h16l-2-3 M10 21a2 2 0 0 0 4 0'],
  appearance:['#f472b6','M12 3a9 9 0 1 0 0 18c1.5 0 2-1 2-2s-.5-2 1-2h2a4 4 0 0 0 4-4c0-5-4-10-9-10z M7.5 10h.01 M12 7h.01 M16.5 10h.01'],
  media:['#34d399','M4 5h16v6H4z M4 13h16v6H4z M7 8h.01 M7 16h.01'],
  cloud:['#60a5fa','M7 18a4 4 0 1 1 .6-7.96A5.5 5.5 0 0 1 18 12a3.5 3.5 0 0 1-1 6z'],
  sources:['#fbbf24','M12 12 19 5 M5 19a10 10 0 1 1 14 0 M7.5 16.5a6 6 0 1 1 9 0 M12 12h.01'],
  subs:['#2dd4bf','M20 12a8 8 0 1 1-2.34-5.66 M20 4v5h-5'],
  wash:['#fb923c','M12 3v18 M5 21h14 M12 6 5 6l-2.5 6a3.5 3.5 0 0 0 5 0L5 6 M12 6l7 0-2.5 6a3.5 3.5 0 0 0 5 0L19 6'],
  'general-config':['#94a3b8','M3 8h18v12H3z M3 8l2-4h14l2 4 M10 13h4'],
  'checkin-pt':['#4ade80','M4 12.5 9.5 18 20 6.5'],
  system:['#c084fc','M14.7 6.3a4.5 4.5 0 0 0-6 6L3 18v3h3l5.7-5.7a4.5 4.5 0 0 0 6-6L14 13l-3-3 3.7-3.7z']};
 const NAV_SECTIONS=[
  ['状态与常用',['ext','danger','general','notify','appearance']],
  ['媒体与资源',['media','cloud','sources','subs','wash']],
  ['归档与系统',['general-config','checkin-pt','system']]];
 const panelMeta=[{slug:'ext',name:'扩展状态',hash:'#settings-extensions'},
  {slug:'danger',name:'危险区',hash:'#settings-danger'},
  ...SETTING_GROUPS.map(([slug,name])=>
   ({slug,name,hash:'#settings-group-'+slug}))];
 const listView=el('div','settings-list-view');
 const detailHead=el('div','settings-detail-head');detailHead.hidden=true;
 const backBtn=el('button','settings-back-btn','‹ 设置');backBtn.type='button';
 const detailTitle=el('strong','settings-detail-title','');
 detailHead.append(backBtn,detailTitle);body.append(detailHead,listView);
 const panels=[];let activePanel=0;
 /* 面板懒构建（见下方 buildGroup/finalizePanels）：showPanel
    打开哪组先建哪组，搜索/危险区需全量时再补齐。 */
 let ensurePanel=()=>{},ensureAllPanels=()=>{};
 const showList=(updateHash=true)=>{
  /* 回列表即退出搜索态：清词并复位搜索过滤的行/卡显隐，
     免得从搜索结果跳二级页再返回时残留过滤。 */
  const si=document.getElementById('settings-search');
  if(si&&si.value){si.value='';
   const sc=document.getElementById('settings-search-count');
   if(sc)sc.textContent=''}
  panels.forEach(p=>{p.style.display='none';
   p.querySelectorAll('.setting-row,.ext-status-row,.settings-section')
    .forEach(n=>{n.style.display=''})});
  detailHead.hidden=true;listView.hidden=false;tools.hidden=false;
  const cc=document.getElementById('settings-cross-card');
  if(cc){cc.hidden=true;cc.style.display='none'}
  if(updateHash)history.replaceState(null,'',location.pathname);
  window.scrollTo(0,0)};
 const showPanel=(idx,updateHash=true)=>{
  ensurePanel(idx);
  activePanel=idx;
  panels.forEach((p,i)=>{p.style.display=i===idx?'':'none'});
  listView.hidden=true;tools.hidden=true;detailHead.hidden=false;
  const cc=document.getElementById('settings-cross-card');
  if(cc){cc.hidden=true;cc.style.display='none'}
  detailTitle.textContent=panelMeta[idx].name;
  if(updateHash)history.replaceState(null,'',panelMeta[idx].hash);
  window.scrollTo(0,0)};
 backBtn.onclick=()=>showList();
 /* 首屏不等探活（2026-12-27「设置打开很慢」根因：此前
    Promise.all 等齐 cloud/status ~1.4s + ext-status ~6.2s
    （聚影 key+profile 两次串行 6s 限速探活）才渲染列表）。
    现在探活请求与设置列表并行发出但不阻塞首屏：列表先出，
    状态到了再回填摘要/扩展卡/网盘徽标（文末 cloudP/extP）。
    首屏只等本地库的 settings+discover。 */
 const cloudP=api('/api/cloud/status')
  .then(r=>({ok:r}),e=>({err:e}));
 const extP=api('/api/settings/ext-status')
  .then(r=>({ok:r}),e=>({err:e}));
 let entries,cloudStatus={};
 let extStatus=null;
 try{[entries,settingsDiscover]=await Promise.all([loadSettings(),
  api('/api/settings/discover').catch(()=>null)]);
  settingsByKey={};entries.forEach(e=>settingsByKey[e.key]=e)}
 catch(e){body.append(errorState(e.message,()=>location.reload()));return}
 const locateExt=slug=>{
  const gi=SETTING_GROUPS.findIndex(([s])=>s===slug);
  if(gi>=0)showPanel(gi+2)};
 let extCard=extensionsStatusCard(entries,cloudStatus,{loading:true},locateExt);
 panels.push(extCard);body.append(extCard);
 const rebuildExtCard=()=>{
  if(!extCard.isConnected)return;
  const fresh=extensionsStatusCard(entries,cloudStatus,
   extStatus||{loading:true},locateExt);
  fresh.style.display=extCard.style.display;
  extCard.replaceWith(fresh);panels[0]=fresh;extCard=fresh;
  const si=document.getElementById('settings-search');
  if(si&&si.value)si.dispatchEvent(new Event('input'))};
 /* D1 危险区独立面板：危险键从各组抽出集中一处，保存走
    同一危险确认（服务端 confirm 门控 B2)。 */
 const dangerGroup=el('div','settings-group');dangerGroup.id='settings-danger';
 dangerGroup.append(el('h2','settings-group-title','危险区'));
 const dangerCard=el('div','card settings-section');
 dangerCard.innerHTML='<h2>危险开关（集中确认）</h2>'+
  '<p class="muted small">写路径/自动解锁/积分上限/Open API 密钥集中在此，'+
  '危险方向变更保存前二次确认，服务端同样拦截未确认的直写。</p>';
 dangerGroup.append(dangerCard);
 panels.push(dangerGroup);body.append(dangerGroup);
 /* shell() 已取过 /api/auth/me（currentMe），不再串行重取。 */
 const me=currentMe||await api('/api/auth/me').catch(()=>({username:''}));
 const byKey={};entries.forEach(e=>byKey[e.key]=e);
 /* 列表行状态摘要：全部取真实数据（entries/ext-status/
    cloud gates/主题存储），取不到留空不编造。探活未到时
    先占位「探活中/读取中」，到达后 updateSummaries 回填。 */
 const computeSummaries=()=>{
  const val=k=>{const e=byKey[k];return e?(e.has_value?e.value:(e.default_value??e.value??'')):''};
  const has=k=>!!byKey[k]?.has_value;
  const on=k=>parseBoolSetting(k,val(k));
  const gates=(cloudStatus&&cloudStatus.gates)||null;
  const extRows=(extStatus&&extStatus.rows)||[];
  const extBad=extRows.filter(r=>r.state!=='ok').length;
  return {
   ext:!extStatus?['探活中…',0]:extStatus.error?['读取失败',0]:
    extRows.length?[(extRows.length-extBad)+' 正常'+(extBad?' · '+extBad+' 异常':''),extBad]:['',0],
   danger:[DANGER_ZONE_KEYS.size+' 项',0],
   general:['115 '+(has('p115_cookie')?'已登录':'未登录')+' · 光鸭 '+
    ((has('guangya_session')||has('guangya_access_token'))?'已登录':'未登录'),0],
   notify:[has('tg_bot_token')?(val('tg_chat_id')?'TG 已绑定':'TG 未绑定'):'未设置',0],
   appearance:[({light:'浅色',dark:'深色',system:'跟随系统'})[
     val('ui_theme')||localStorage.getItem('tesea-theme')||'dark']+' · '+
     ((val('ui_color_style')||localStorage.getItem('tesea-color-style')||'amber')==='vivid'?'多彩':'琥珀'),0],
   media:[has('tmdb_api_key')?'TMDB 已设置':'TMDB 未设置',0],
   cloud:gates?['云盘写入 '+(gates.write_enabled?'开':'关'),0]:['读取中…',0],
   sources:[[(has('hdhaven_app_key')||has('hdhaven_access_token'))?'HDHaven':'',
     (has('jying_api_key')||has('jying_token'))?'聚影':''].filter(Boolean).join(' · ')||'未设置',0],
   subs:!gates?['读取中…',0]:[gates.unlock_paused?'自动解锁已暂停':
     '自动解锁开 · 每日上限 '+(gates.unlock_daily_max??val('unlock_daily_max')),0],
   wash:[val('candidate_wash_active')?'方案 '+val('candidate_wash_active'):'',0],
   'general-config':[val('archive_confidence_threshold')?
     '置信阈值 '+val('archive_confidence_threshold'):'',0],
   'checkin-pt':['签到'+(on('checkin_enabled')?'开':'关')+' · PT '+(on('pt_enabled')?'开':'关'),0],
   system:[me.username?'账号 '+me.username:'',0]}};
 const updateSummaries=()=>{
  const summaries=computeSummaries();
  listView.querySelectorAll('[data-summary]').forEach(n=>{
   const[meta]=summaries[n.dataset.summary]||['',0];
   n.textContent=meta;n.hidden=!meta});
  listView.querySelectorAll('[data-summary-badge]').forEach(n=>{
   const[,badge]=summaries[n.dataset.summaryBadge]||['',0];
   n.textContent=badge;n.hidden=!badge})};
 {
  const summaries=computeSummaries();
  NAV_SECTIONS.forEach(([secName,slugs])=>{
   listView.append(el('div','settings-list-sec',secName));
   const list=el('div','settings-list');
   slugs.forEach(slug=>{
    const idx=panelMeta.findIndex(m=>m.slug===slug);
    const[color,path]=NAV_ICONS[slug];
    const[meta,badge]=summaries[slug]||['',0];
    const row=el('button','settings-list-row');row.type='button';
    row.dataset.slug=slug;
    row.innerHTML='<span class="settings-row-icon" style="background:'+color+'">'+
     '<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="#fff" '+
     'stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">'+
     '<path d="'+path+'"/></svg></span>'+
     '<span class="settings-row-name">'+esc(panelMeta[idx].name)+'</span>'+
     '<span class="settings-row-meta" data-summary="'+slug+'"'+(meta?'':' hidden')+'>'+esc(meta)+'</span>'+
     '<span class="settings-row-badge" data-summary-badge="'+slug+'"'+(badge?'':' hidden')+'>'+badge+'</span>'+
     '<span class="settings-row-chev" aria-hidden="true">›</span>';
    row.onclick=()=>showPanel(idx);
    list.append(row)});
   listView.append(list)});
 }
 const known=new Set(['ui_theme','ui_dark_style','ui_color_style','guest_enabled','guest_username']);
 /* 面板懒构建（2026-12-27「设置打开很慢」）：此前首屏同步
    建全部 11 组 ~173 行设置 + TG监听/账号管理等子块的接口
    请求，列表要等整棵 DOM 建完。现在占位先行、列表先出，
    打开哪组建哪组，其余空闲时逐组补齐；搜索/危险区（危险
    行散在各组）需全量时同步补齐（finalizePanels）。 */
 const groupBuilt=new Array(SETTING_GROUPS.length).fill(false);
 let panelsFinalized=false,crossCard=null;
 SETTING_GROUPS.forEach(()=>{
  const ph=el('div','settings-group');ph.style.display='none';
  panels.push(ph);body.append(ph)});
 const buildGroup=gi=>{
  if(groupBuilt[gi])return;groupBuilt[gi]=true;
  const[slug,gname,sections]=SETTING_GROUPS[gi];
  const group=panels[gi+2];group.id='settings-group-'+slug;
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
   if(sname==='HDHaven')card.append(hdhavenBindBlock());
   const advancedRows=[];
   for(const k of keys){known.add(k);
    if(DANGER_ZONE_KEYS.has(k)){dangerCard.append(settingRow(k,byKey[k]));continue}
    const rowEl=settingRow(k,byKey[k]);
    /* HDHaven 手动 key/token 收高级：一键绑定是主路径 */
    if(sname!=='HDHaven'&&(COMMON_KEYS.has(k)||SECRET_KEYS.has(k)))card.append(rowEl);
    else advancedRows.push(rowEl)}
   if(advancedRows.length){
    const fold=el('details','advanced-fold');
    const sum=el('summary','',`高级设置（${advancedRows.length} 项）`);
    sum.style.cssText='cursor:pointer;font-weight:700;padding:10px 0';
    fold.append(sum);advancedRows.forEach(r=>fold.append(r));
    card.append(fold)}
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
   if(sname==='系统'){card.append(envCheckBlock());card.append(slowQueryBlock());card.append(configPortabilityBlock())}
   if(card.querySelector('[data-setting-key]')){
    const saveRow=el('div','btn-row');
    const save=opBtn('保存'+sname+(sname.endsWith('设置')?'':'设置'),async()=>{save.disabled=true;
     try{await saveSettingsIn(card)}catch(e){toastError(e.message)}save.disabled=false},'btn-primary');
    saveRow.append(save);card.append(saveRow)}
   group.append(card)}
 };
 const finalizePanels=()=>{
  if(panelsFinalized)return;panelsFinalized=true;
  SETTING_GROUPS.forEach((_,gi)=>buildGroup(gi));
  {const saveRow=el('div','btn-row');
   const save=opBtn('保存危险区设置',async()=>{save.disabled=true;
    try{await saveSettingsIn(dangerCard)}catch(e){toastError(e.message)}
    save.disabled=false},'btn-danger');
   saveRow.append(save);dangerCard.append(saveRow)}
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
  crossCard=el('div','card settings-section');crossCard.id='settings-cross-card';crossCard.hidden=true;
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
 };
 ensurePanel=idx=>{if(idx===1)finalizePanels();
  else if(idx>=2)buildGroup(idx-2)};
 ensureAllPanels=finalizePanels;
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
 let lastDirtyCount=-1;
 function syncSaveBar(){
  if(!saveBar.isConnected)return;
  const n=[...document.querySelectorAll('.settings-section [data-setting-key]')]
   .filter(isDirtySetting).length;
  if(n===lastDirtyCount)return; /* 700ms 轮询无变化不碰 DOM，防闪跳 */
  lastDirtyCount=n;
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
 noHit.innerHTML=emptyState('没有匹配的设置',true,'换个关键词试试，或清空搜索看全部设置。');body.append(noHit);
 searchInput.addEventListener('input',()=>{
  const q=searchInput.value.trim().toLowerCase();let shown=0;
  if(q)ensureAllPanels(); /* 搜索跨组：先补齐懒构建面板 */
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
    else p.style.display=
     [...p.querySelectorAll('.setting-row,.ext-status-row')]
      .some(r=>r.style.display!=='none')?'':'none'})}
  if(q){listView.hidden=true;detailHead.hidden=true}
  else showList();
  let crossShown=0;
  if(crossCard){crossCard.querySelectorAll('.cross-page-row').forEach(row=>{
   const hit=!!q&&row.dataset.searchTerms.includes(q);
   row.style.display=hit?'':'none';if(hit)crossShown++});
  crossCard.hidden=!crossShown;crossCard.style.display=crossShown?'':'none'}
  shown+=crossShown;
  noHit.hidden=!q||shown>0;
  tools.querySelector('#settings-search-count').textContent=q?shown+' 项':''});
 /* 深链落到对应导航组：?pan= 网盘账号在常规设置组；
    ?group=<slug> 直接开该组（跨端跳转用 query：飞牛内置
    浏览器会把跨端口 location.assign 的 # 编码成 %23，
    服务端收到 /settings%23... 直接 404，2026-12-30 实测）；
    #settings-group-N / #settings-extensions 旧链仍兼容。 */
 const pan=qs.get('pan');
 let initial=-1;
 if(pan)initial=2; /* 网盘账号在常规设置组（panels[2]，扩展/危险在前） */
 else{const grp=qs.get('group')||
   (/^#settings-group-([a-z-]+|\d+)$/.exec(location.hash)||[])[1];
  if(grp){const legacy=[0,1,2,3,4,5,10]; /* 旧数字锚点组序 */
   const gi=/^\d+$/.test(grp)?(legacy[+grp]??-1)
    :SETTING_GROUPS.findIndex(([slug])=>slug===grp);
   if(gi>=0)initial=Math.min(gi+2,panels.length-1)}
  if(grp==='extensions'||location.hash==='#settings-extensions')initial=0;
  if(grp==='danger'||location.hash==='#settings-danger')initial=1}
 if(initial>=0)showPanel(initial,false);else showList(false);
 if(pan){const t=document.getElementById('pan-'+pan);
  if(t)requestAnimationFrame(()=>t.scrollIntoView({block:'start'}))}
 /* 空闲逐组补齐懒构建面板（首帧后，不抢首屏）；用户先点
    开某组/搜索时 ensurePanel/ensureAllPanels 已同步建好，
    这里跳过已建组。 */
 const scheduleIdle=cb=>window.requestIdleCallback?
  requestIdleCallback(cb,{timeout:1000}):setTimeout(cb,60);
 let idleGi=0;
 const idleBuild=()=>{
  if(!body.isConnected||panelsFinalized)return;
  while(idleGi<SETTING_GROUPS.length&&groupBuilt[idleGi])idleGi++;
  if(idleGi>=SETTING_GROUPS.length){finalizePanels();return}
  buildGroup(idleGi++);scheduleIdle(idleBuild)};
 requestAnimationFrame(()=>scheduleIdle(idleBuild));
 /* 探活异步回填：cloud/status 与 ext-status 谁先到谁先刷
    摘要/扩展卡/徽标，互不等待（此前首屏等齐两者）。 */
 cloudP.then(({ok,err})=>{
  if(!body.isConnected)return;
  cloudStatus=ok||{error:err.message};
  settingsCloudStatus=cloudStatus;
  refreshCredBadges();
  const health=cloudStatus.drive_health||{};
  document.querySelectorAll('[data-pan-badge]').forEach(b=>{
   const drive=b.dataset.panBadge;
   const present=drive==='p115'?!!settingsByKey.p115_cookie?.has_value:
    ['guangya_session','guangya_access_token','guangya_refresh_token']
     .some(k=>settingsByKey[k]?.has_value);
   const st=driveHealthState(health[drive],present);
   b.textContent=st.label;b.className='badge '+st.cls});
  updateSummaries();rebuildExtCard()});
 extP.then(({ok,err})=>{
  if(!body.isConnected)return;
  extStatus=ok||{error:err.message};
  (extStatus.rows||[]).forEach(r=>{
   if(['hdhaven','jying','tmdb','ai','qb','tg'].includes(r.kind))
    probeState[r.kind]={state:r.state,message:r.message}});
  refreshCredBadges();
  updateSummaries();rebuildExtCard()});
}

