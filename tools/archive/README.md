# tools/archive

一次性运维工具归档区：不在 `go build ./...` / 发布二进制内
（源码带 `//go:build ignore`），仅留档备查。需要复活时去掉
build tag、移回 `cmd/<name>/` 并重新评审其写路径门控。

## gyclassmove（2026-12-21 一次性，2026-12-25 C组归档）

光鸭标题文件夹按 Tesea 自动分类物理移动（电视剧按分类 /
纪录片），同步本地 STRM 树与 items 路径；只移动不删云文件，
重名跳过并记录，幂等可重跑。原 `cmd/gyclassmove`，无任何
代码/脚本引用，任务已完成，故归档至此。
