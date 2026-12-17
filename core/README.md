# core — Tesea 同仓共享包

Tesea 单仓单二进制（2026-12-16 起：原 Teseo 媒体网页/第二 Emby
监听并入同一进程，四端口 8220/8240/8320/8340、单库）。`core/`
是仓内共享包目录，引用路径 `github.com/cpx8906115/Tesee/core/...`，
不再有第二份副本、不再跨仓同步。

模块名评估（2026-12-16 B组）：`go.mod` 模块路径保留
`github.com/cpx8906115/Tesee`，不改名为 Tesea。公开仓名仍是
Tesee，模块路径必须与仓名一致（`go get`/版本解析按路径校验，
改名即与仓不一致）；且全仓 329 处 import 与 Makefile/Dockerfile
的 `-X .../internal/server.Version` ldflags 都写死该路径。仅当
GitHub 仓改名为 Tesea 时才同步改模块名（机械替换 + CI 验证）。

调用点直接 import core 包。仅 `internal/{config,auth}` 保留
薄封装（本应用的端口/DSN 默认值与 session cookie 名），
`internal/store` 封装 pool/settings 的应用参数。

## 包清单

| 包 | 内容 |
|---|---|
| `auth` | bcrypt/会话/登录限流 + User/Store 接口（cookie 名参数化） |
| `boolx` | 布尔设置解析 |
| `config` | env 配置（`TESEA_` 前缀、四端口/DSN 默认值参数化） |
| `drives` | 115 / 光鸭 / 123 客户端：只读基（list/resolve/直链/token 刷新）在 `drives/*.go`，写路径（转存/秒传/云添加/移动/删除/分享）在 `drives/*_write.go`；单应用全 API，无 build tag |
| `episodemark` | 集数/季标记正则单一定位 |
| `httpx` | JSON helper + gzip/Recover/SecurityHeaders/AccessLog 中间件 |
| `imagex` | 图片服务（尺寸参数/TMDB 重定向/缩略图缓存/prune）+ `ResolvePath`；env 用 `TESEA_` 前缀 |
| `loginlimit` | 登录失败限流 |
| `logx` | 脱敏日志 + 安全 goroutine |
| `mediaparse` | 文件名解析（季/集/TMDB hint） |
| `people` | PersonCredit/MediaStreamInfo/ExternalSubtitle 类型与 DTO 组装、batch loaders |
| `playback` | STRM 解析、直链 302 决策（内存缓存/单飞/下一集预取）、115+光鸭路径缓存持久层（PG `guangya_path_cache`，按 drive 分区）、扫描预热 |
| `storebase` | pool 打开+迁移运行器、加密 settings KV；迁移清单在 `internal/store` |
| `testdb` | 真实 PG 临时库（env：`TESEA_TEST_DATABASE_URL`；`TESEA_REQUIRE_TEST_DB=1` 时无 DSN 直接 fail，防假绿） |
| `titlesim` | 标题相似度统一实现 |
| `tmdb` | v3 客户端（search/details/candidates/confidence/FromSettings） |

未抽取：`internal/mediaserver`（Emby/扫描/刮削/合集）、
`internal/mediaweb`（8320 网页）、`internal/server`（8220/8240）、
`internal/store`（schema/迁移）等应用层，留在 `internal/`。

## 构建 / 测试

```sh
make build     # 单二进制 bin/tesea
make test      # 单元测试；DB 用例无 TESEA_TEST_DATABASE_URL 时 skip
make test-pg   # 起临时本地 PostgreSQL 跑全量（含 DB 集成测试）
make vet
make docker    # 单容器镜像（内嵌 PostgreSQL 17）
```

单独 checkout 本仓即可构建，无兄弟目录依赖。CI
（`.github/workflows/ci.yml`）在 PostgreSQL 17 service 上跑
vet + 全量测试，`TESEA_REQUIRE_TEST_DB=1` 保证 DB 用例真跑。

## Docker / 部署

镜像构建 context 是本仓根目录：`make docker` 或
`docker compose -f docker-compose.example.yml up -d --build`。
单容器四端口（8220 管理 / 8240 Emby / 8320 媒体网页 /
8340 Emby），PG 5432 仅容器内，数据在 `/data`
（`pgdata/` + `app/`）。
