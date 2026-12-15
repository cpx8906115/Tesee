# core — Tesea / Teseo 共享核心

Tesea（全功能）与 Teseo（独立 Emby 替代）共用的 Go 包，
Tesea 与 Teseo 各自内嵌一份（2026-12-15 由独立 teseecore 仓合并进来，
两边各复制一份、互不依赖；改 core 时两边同步改）。
引用路径分别为 `github.com/cpx8906115/Teseo/core/...` 与
`github.com/cpx8906115/Tesee/core/...`。

两仓的 `internal/{boolx,httpx,drives,playback,testdb}` 与
`internal/mediaserver/{parse,image}.go` 是别名垫片
（type alias + var 转发），既有调用点零改动；
新代码可直接 import core 包。类型别名保证类型同一性。

## 已抽取（第 1 阶段：完全相同部分）

| 包 | 内容 |
|---|---|
| `boolx` | 布尔设置解析 |
| `httpx` | JSON 请求/响应 helper |
| `drives` | 115 / 光鸭 / 123 客户端（见下 build tag 分工） |
| `playback` | STRM 解析、直链 302 决策、预热、路径缓存（PG） |
| `mediaparse` | 文件名解析（原 mediaserver/parse.go；`isVideoFile` 等改为导出名，垫片保留小写别名） |
| `testdb` | 真实 PG 临时库（env 认 TESEO_CORE_/TESEA_/TESEO_ 三种拼写） |

未抽取：`mediaserver` 其余文件（emby/scanner/types/store/auth/
config/logx 等）两仓已分叉（相似度 0.75–0.99），见文末候选。

## 已抽取（第 2 阶段：tmdb / image / people，2026-12-15）

三文件两仓相似度 0.965–0.979，差异逐项收敛后抽取：

| 包 | 内容 | 收敛的差异 |
|---|---|---|
| `tmdb` | v3 客户端（search/details/candidates/confidence/FromSettings） | Teseo 的 `belongs_to_collection` 解析为超集保留，Tesea 的 applyMeta 忽略合集字段 |
| `imagex` | 图片服务全量（尺寸参数/TMDB 重定向/缩略图缓存/prune）+ `ResolvePath`（原 playback.go） | Tesea 的 symlink 解析进缓存 key + Teseo 的缓存目录解析缓存，两者都保留；env 认 TESEA_/TESEO_ 双前缀（同 testdb 约定，各部署只设自己的一套） |
| `people` | PersonCredit/MediaStreamInfo/ExternalSubtitle 类型、DTO 组装、combined/normalize streams、batch loaders（CreditsForItems/StreamsForItems，pool+ItemRef 入参）、PersonRow/GetPerson/PersonDTO、Tag（原 emby.go imageTag） | Teseo 的 PersonCredit JSON 标签 + PosterURL 填充为超集；Tesea 的 Item.People 是 `json:"-"`，序列化不变，仅字段被填充 |

留在各仓（真分叉/耦合，勿强抽）：

- `mediaserver/tmdb.go` 的 scrape/applyMeta 尾巴：Teseo 的
  applyMeta 写 `tmdb_collection_*` 列，Tesea 的 schema 没有这三列。
- `mediaserver/people.go` 的 attach 包装 + Persons handler
  （embyPersons/embyPersonDetail/servePersonImage/serveSubtitle）：
  绑各仓 Service/store.User/qget 等 emby 层助手。
- 测试随代码走：image/image_path/tmdb_candidate/confidence 测试
  已迁入 core 并去重（两仓删除）；people 的 DB 集成测试留在两仓。

新包不引用 drives，Teseo 的 `drives_readonly` 只读边界不受影响。

### drives 的只读/写分工（build tag）

并行 B 组已把 Teseo 的 drives 砍为只读（播放专用，删转存/秒传/
云添加/移动/删除/分享列表/状态探活约 3000 行）。core 按同一
边界拆分：只读基（list/resolve/直链/token 刷新）在
`drives/*.go`，写路径在 `drives/*_write.go`，带
`//go:build !drives_readonly`。Tesea 无 tag 构建 = 全 API；
Teseo 以 `-tags drives_readonly` 构建（Makefile/Dockerfile
已带，垫片里有 guard，漏 tag 直接编译失败）= 只读 API 且
写代码不进二进制。两仓垫片的导出面分别与抽取前一致
（Tesea 45 符号 / Teseo 31 符号）。

## 构建 / 测试

```sh
cd core && make test      # 单元（DB 用例无 PG 时 skip）
cd core && make test-pg   # 真实 PostgreSQL 全量
cd ../tesea && go build ./... && make test-pg
cd ../teseo && make build && make test-pg   # Makefile 带 drives_readonly tag
```

注意：单独 checkout tesea/teseo 不再能构建，必须有兄弟目录
`core`。tesea 的 GitHub CI（.github/workflows）同理，
推公开仓前需先给 core 建仓或改 monorepo checkout，
否则 CI 会因缺 core 失败。

## Docker / 部署

镜像构建 context 需同时含 app 与 core。用各仓的
`make docker`（scripts/docker-build.sh 组装最小 staging
context 后 docker build -f <app>/Dockerfile），不要再在单仓
目录里 `docker build .`。FNAS 部署时三目录保持兄弟布局
（/vol1/1000/docker/{tesea,teseo,core}），在 app 目录
跑 make docker 或等价 staging 构建，再按原 compose 方式
换镜像。版本号由部署协调方统一 bump，本抽取未改版本。

## 后续候选（相似但已分叉，需逐项对齐语义后再抽）

第 2 阶段后复测（2026-12-15）：两仓同路径 Go 文件相似度 >0.7
的仍有 auth（0.964，sso.go 0.996）、config（0.871，env 前缀+
端口可参数化）、logx（0.832）、mediaserver/emby（0.929）、
playback.go in mediaserver（0.887）、types（0.817）、
store/store.go（0.870，schema 已分叉）、admin（0.711）、
scanner（0.749，勿抽）、store/settings（0.805）。
原则不变：先在两仓把差异收敛为参数/钩子并双仓测试通过，再搬入
core；schema/迁移与 server 层不抽。emby/types 抽取需先把
Service/Item 解耦，是最大的一块，单独立项评估。

## 已抽取（第 3 阶段 B 组其余，2026-12-15）

| 包 | 内容 |
|---|---|
| `titlesim` | 三套标题相似度统一（subs Dice+0.85/0.15 包含、recognize LCS+0.85 地板、subtitle Dice+0.8 平坦），golden 语料钉分 |
| `episodemark` | 集数/季标记正则单一定位（subs/wiring/re0/jying/pt/radar/subtitles 口径变体保留） |
| `logx` | 脱敏日志（两仓仅注释差；新增 DSN userinfo + JSON 形脱敏） |
| `config` | env 配置（前缀/默认 DSN/端口参数化） |
| `auth` | bcrypt/会话/SSO/限流 + User/ErrNotFound/Store 接口（cookie 名参数化，RequireAdmin 并入；响应 DTO 化） |
| `storebase` | pool 打开+迁移运行器、加密 settings KV（tesea 超集：gen 守卫+GetMany）、SSO claim；迁移清单留各仓（v13 起分叉，不 squash） |

两仓 `internal/{logx,config,auth}` 为垫片，`store.Settings/Entry/User`
为 core 别名。网盘请求体 typed 化（drives/requests*.go，JSON 形状金标
测试；响应仍 jobj，上游形状不稳）。Teseo 扫描对齐 Tesea：临时表枚举
+批量 leaf upsert+missing guard（v19 迁移补列/audit_log），刮削 4 并发
（TMDB 限流槽不变）。CI/test-pg 防假绿：TESEO_CORE_REQUIRE_TEST_DB=1 时
无 DSN 直接 fail；三仓 Makefile 加 test-race/bench/fuzz 目标。
