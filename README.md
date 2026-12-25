# Tesea

当前版本：0.10.51-dev。

Go 媒体自动化服务：Emby 兼容媒体服务端 + 云盘直连播放 + 订阅追更 +
PT 站点 + 签到 + Telegram 机器人 + AI 助手。单静态二进制
（CGO_ENABLED=0），PostgreSQL 17 存储（pgx 纯 Go 驱动），
Web UI 内嵌（无构建步骤），支持 PWA 安装。

## 功能

- **媒体库**：本地目录与 STRM 增量扫描（文件索引快照、单根故障隔离）、
  TMDB 刮削（限速、置信度、失败不覆盖好元数据、字段锁定）、海报墙、
  详情/多版本/合集/标签、播放记录与续播、网页播放器
  （选版本、音轨、字幕偏移、章节、自动连播）。
- **Emby 兼容 API**：登录/库/条目/季集/图片/播放信息子集，
  SenPlayer、Infuse 等客户端直连；媒体字节走 302 直连，不转码、不代理。
- **云盘与归档**：115 / 光鸭客户端、秒传、分享转存、归档流水线、
  资源站直达解锁（积分门控：每日/单次上限、0 表示暂停）、
  qBittorrent 下载完成先上云再归档。写路径默认关闭
  （`cloud_write_enabled=0`），确认无误后在设置里开启。
- **订阅与 PT**：TMDB 选片订阅、缺集判定、候选评分与硬否决、退避重试；
  NexusPHP PT 站点管理、多站搜索、PT 订阅、自动签到、qB 推送。
- **签到与通知**：云盘 + PT 每日签到（已签即成功、本地日界、重启不重发）、
  Telegram 链接机器人与归档通知（轮询默认关闭）。
- **AI 助手**：OpenAI 兼容接口（云端或本地模型均可），只读工具白名单
  （库统计/搜索/订阅/签到/最近记录）；写操作只生成确认卡，
  管理员在界面确认后才执行。
- **备份恢复**：`pg_dump` 逻辑备份（无 pg_dump 时内置导出同格式）、
  保留份数、恢复前差异预览（新增/覆盖/相同/仅当前清单），
  确认后按合并或覆盖模式恢复；覆盖恢复前自动先备份一份；
  schema 升级前自动生成带 SHA-256 校验的永久备份，失败中止升级。
- **环境体检**：设置→系统→环境体检，只读逐项检查数据库、库根/STRM
  路径、115/光鸭登录（缓存状态，不打上游）、系统时间、磁盘余量、
  四端口、代理环境与媒体信息覆盖率，红黄绿 + 修复提示。
- **PWA**：manifest + service worker + 图标，可安装到主屏幕；
  API 与媒体流永不缓存。

明确不做：弹幕、转码、家长控制、邀请码、STRM 代理媒体字节。

## 快速开始

Docker 单容器（内嵌 PostgreSQL 17，5432 仅容器内监听）：

```bash
docker compose -f docker-compose.example.yml up -d --build
# 管理 8220 / Emby 8240 / 媒体网页 8320 / 音乐 8360（单应用单库四端口）
```

或使用 GHCR 预构建镜像（amd64 / arm64）：

```yaml
services:
  tesea:
    image: ghcr.io/<owner>/tesea:latest
    restart: unless-stopped
    ports:
      - "8220:8220"
      - "8240:8240"
      - "8320:8320"
      - "8360:8360"
    volumes:
      - ./data:/data
      - ./media:/media:ro
    environment:
      TZ: Asia/Shanghai
      # 出站代理（可选）：HTTP_PROXY / HTTPS_PROXY
      # HTTP_PROXY: http://host.docker.internal:7890
      # HTTPS_PROXY: http://host.docker.internal:7890
      NO_PROXY: localhost,127.0.0.1,::1,172.17.0.1
```

媒体卷只读（`:ro`）足够扫描与播放；归档需要往媒体目录写 STRM 时，
把媒体卷改 `:rw`，或把归档任务的 `strm_root` 放到 `/data` 下
（如 `/data/strm`）保持媒体卷只读。`NO_PROXY` 固定行保证本机与
Docker 网关（qB 等宿主机服务）不走代理，其他内网地址请追加。

首次访问管理端创建管理员账号，然后在「库管理」建库、加根目录、扫描。
可选：在设置里填 `tmdb_api_key` 开启刮削。
播放器（SenPlayer / Infuse）连接媒体端 8240、HTTPS 关闭，
用同一管理员账号登录。

本机二进制（需自备 PostgreSQL，先建库 `tesea`）：

```bash
make build
TESEA_DATABASE_URL='postgres://tesea:change-me@127.0.0.1:5432/tesea?sslmode=disable' \
TESEA_DATA_DIR=./data ./bin/tesea
```

## 配置

进程级配置走环境变量：

| 变量 | 默认 | 说明 |
|---|---|---|
| `TESEA_DATABASE_URL` | `postgres://tesea:tesea@127.0.0.1:5432/tesea?sslmode=disable` | PostgreSQL DSN（含密码，日志只打脱敏版） |
| `TESEA_DB_MAX_CONNS` | `10` | pgx 连接池上限 |
| `TESEA_DATA_DIR` | `./data` | 密钥、缓存与备份目录（数据库不在这里） |
| `TESEA_ADMIN_ADDR` | `:8220` | 管理端监听 |
| `TESEA_MEDIA_ADDR` | `:8240` | Emby 媒体端监听 |
| `TESEA_WEB_ADDR` | `:8320` | 媒体网页监听 |
| `TESEA_MUSIC_ADDR` | `:8360` | 音乐网页监听 |
| `TESEA_IMAGE_CACHE_DIR` | `$TESEA_DATA_DIR/image-cache` | 海报缩略图缓存目录 |
| `TESEA_IMAGE_CACHE_MAX_MB` | `512` | 缩略图缓存上限（MB），`0` = 不限 |
| `TESEA_IMAGE_DIR` | 空 | 相对图片路径（如 `media-images/…`）的解析根目录 |
| `TESEA_LOG_LEVEL` | `info` | debug/info/warn/error |
| `TESEA_SECRET_KEY` | 空 | 设置加密密钥（base64 32 字节）；空则自动生成 `data/secret.key` |
| `TESEA_COOKIE_SECURE` | `false` | HTTPS 后开启 |
| `TESEA_PG_DUMP` | 空 | 指定 pg_dump 路径；空则自动查找，找不到用内置导出 |
| `HTTP_PROXY` / `HTTPS_PROXY` / `ALL_PROXY` | 空 | 出站代理；空 = 直连 |
| `NO_PROXY` | `localhost,127.0.0.1,::1,172.17.0.1`（程序默认补齐） | 不走代理的地址，逗号分隔，支持域名后缀与 CIDR |

业务设置存在数据库的设置存储里，在 Web UI「设置」页维护；
secret 类（云盘登录态、TMDB key、TG token、AI key 等）
AES-256-GCM 加密落库，接口只报有无、不回明文。常用键：

| 键 | 说明 |
|---|---|
| `tmdb_api_key`（secret） | TMDB 刮削 |
| `cloud_write_enabled` | 云盘写路径总开关，默认 `0`（关） |
| `auto_unlock` / `unlock_daily_max` / `unlock_max_per_run` | 解锁门控（0 = 暂停） |
| `tg_bot_token`（secret）/ `tg_poll_enabled` | Telegram 机器人（轮询默认关） |
| `ai_base_url` / `ai_model` / `ai_api_key`（secret） | AI 助手，如 `https://api.openai.com/v1` 或本地 `http://host:11434/v1`（本地无 key 可留空） |
| `backup_keep` | 备份保留份数，默认 `7`，`0` = 不清理 |

> **新装默认**：PT 总开关 `pt_enabled` 与签到 `checkin_enabled` /
> `p115_checkin_enabled` 未设置时默认关，新装需在设置里手动开启
> （实际执行仍受 `cloud_write_enabled` 云盘写门控）。存量实例升级
> 时 v44 迁移会为未设置过的这三键补写显式 `1`，保持原有行为；
> 已显式设置的值（如 `pt_enabled=0`）不受影响。

## 从 Tesee（Python 版）迁移

旧版 Tesee 的数据（媒体库、订阅、PT、签到、设置与登录态）可用
内置导入器迁入，源库只读打开、不写回：

```bash
# 预览（默认，不写任何数据）
tesea import-tesee --source /path/to/mymedia.db
# 执行（两个开关同时给出才写入；secret 解密需要源库同目录的 secret.key）
tesea import-tesee --source /path/to/mymedia.db --execute --confirm
```

写路径门控（`cloud_write_enabled` 等）不随迁移导入，新装默认关，
确认无误后在设置里手动开启。`--only-people-media` / `--only-extra` /
`--only-archive-tasks` 可只补导对应部分（不覆盖现数据）。

## 备份与恢复

「备份」页创建备份，文件落在 `$TESEA_DATA_DIR/backups/`
（`.sql` + 同名 `.json` 清单，含行数与 SHA-256）。
备份是明文逻辑转储：设置里的 secret 仍是密文，
恢复它们需要同一把密钥（`data/secret.key` 或 `TESEA_SECRET_KEY`），
密钥本身不进备份，请单独保管。登录会话与直链缓存不进备份。

恢复分两步：先选合并/覆盖生成差异预览（逐表新增/覆盖/相同/仅当前），
确认后才执行，预览令牌单次有效且绑定文件哈希。
合并 = 按主键 upsert、保留仅当前行；覆盖 = 清空备份涉及的表后导入
（会清空登录会话、需重新登录），执行前自动生成一份恢复前备份。
整库灾难恢复也可以把 `.sql` 直接喂给 `psql`。

schema 升级前会自动在 `$TESEA_DATA_DIR/backups/permanent/` 生成
永久备份（`tesea-pre-migration-v<旧>-to-v<新>.sql` + `.sha256`
校验文件 + 清单），不参与保留份数清理；备份失败或校验不一致时
中止升级、schema 不动并在日志明示。同一升级的备份已存在且校验
通过时不重复创建。

## 开发

```bash
make test      # 单元测试；DB 测试在无 TESEA_TEST_DATABASE_URL 时跳过
make test-pg   # 起临时本地 PostgreSQL 跑全量（含 DB 集成测试，无需 Docker）
make vet
make docker    # 构建单容器镜像
```

DB 测试每个用例建独立临时库、用完删除，跑真实 PostgreSQL
（驱动、类型、迁移全覆盖），不用 mock。
CI（`.github/workflows/ci.yml`）在 PostgreSQL 17 service 上跑
`go vet` + 全量测试；`docker.yml` 构建 amd64/arm64 镜像并推送 GHCR
（PR 只构建不推送）。

模块划分：`cmd/tesea` 入口；`internal/` 下 config / store（迁移+设置）/
auth / mediaserver / mediaweb（8320 网页 + 8360 音乐）/ drives / unlock /
archive / subs / pt / checkin / tgbot / scheduler / ai / backup / web；
`core/` 为同仓共享包（drives / playback / httpx / imagex 等，见
`core/README.md`）。标准库优先
（net/http 方法路由、html/template + embed、log/slog），
第三方依赖只有 pgx 与 bcrypt。

## 说明

本项目只做媒体库管理与自动化调度，不提供任何媒体内容；
云盘、PT、资源站等第三方服务的账号与使用合规由使用者自行负责。
请勿把管理端直接暴露到公网；如需远程访问，请置于 HTTPS 反代之后
并开启 `TESEA_COOKIE_SECURE=true`。

## License

[MIT](LICENSE)
