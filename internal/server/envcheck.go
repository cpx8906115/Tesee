package server

// Environment check （环境体检， Symedia parity 2026-12-20):
// a read-only diagnostic over the things that silently break
// a self-hosted install — database, library/STRM paths,
// drive logins, clock, disk, the four port roles, proxy
// environment, and media-info (probe) coverage. It never
// changes configuration, never probes upstream drives
// (cached drive_health only), never probes media files, and
// never writes files (writability is an access(2) check).
// Each item is green/yellow/red with a Chinese fix hint.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/cloudsvc"
)

const (
	checkOK    = "ok"    // green
	checkWarn  = "warn"  // yellow
	checkError = "error" // red
)

type envCheckItem struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Status string         `json:"status"` // ok | warn | error
	Detail string         `json:"detail"`
	Hint   string         `json:"hint,omitempty"`
	Extra  map[string]any `json:"extra,omitempty"`
}

type envCheckReport struct {
	Version   string         `json:"version"`
	CheckedAt string         `json:"checked_at"`
	Overall   string         `json:"overall"`
	Counts    map[string]int `json:"counts"`
	Items     []envCheckItem `json:"items"`
}

// portRoles are the four listeners of the single container.
func (d Deps) portRoles() []struct{ name, addr string } {
	def := func(addr, fallback string) string {
		if strings.TrimSpace(addr) == "" {
			return fallback
		}
		return addr
	}
	return []struct{ name, addr string }{
		{"管理", def(d.AdminAddr, ":8220")},
		{"Emby", def(d.MediaAddr, ":8240")},
		{"媒体网页", def(d.WebAddr, ":8320")},
		{"音乐", def(d.MusicAddr, ":8360")},
	}
}

func (d Deps) dataDir() string {
	if strings.TrimSpace(d.DataDir) != "" {
		return d.DataDir
	}
	if v := os.Getenv("TESEA_DATA_DIR"); v != "" {
		return v
	}
	return "./data"
}

// registerEnvCheck mounts GET /api/system/env-check (admin).
func (d Deps) registerEnvCheck(mux *http.ServeMux) {
	mux.Handle("GET /api/system/env-check", d.Auth.RequireAdmin(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			httpx.WriteJSON(w, http.StatusOK, d.envCheckMode(ctx, r.URL.Query().Get("quick") == "1"))
		})))
}

func (d Deps) envCheck(ctx context.Context) envCheckReport {
	return d.envCheckMode(ctx, false)
}

// envCheckMode quick=true is the screenshot's 快速本地核验:
// local-only items, skipping the STRM sample scan and the
// media-coverage count (the two DB-scan items).
func (d Deps) envCheckMode(ctx context.Context, quick bool) envCheckReport {
	items := []envCheckItem{}
	add := func(it envCheckItem) { items = append(items, it) }

	// 1. Database connectivity + schema.
	dbOK := false
	if d.Store == nil {
		add(envCheckItem{ID: "database", Name: "数据库连通", Status: checkError,
			Detail: "数据库未配置", Hint: "检查 TESEA_DATABASE_URL 与内嵌 PostgreSQL 是否启动"})
	} else if err := d.Store.Ping(ctx); err != nil {
		add(envCheckItem{ID: "database", Name: "数据库连通", Status: checkError,
			Detail: "数据库连接失败：" + err.Error(),
			Hint:   "查看容器日志确认 PostgreSQL 已启动、数据目录可写"})
	} else {
		dbOK = true
		schema, _ := d.Store.SchemaVersion(ctx)
		add(envCheckItem{ID: "database", Name: "数据库连通", Status: checkOK,
			Detail: fmt.Sprintf("连接正常，schema v%d", schema),
			Extra:  map[string]any{"schema": schema}})
	}

	// Paths from the DB (library roots + archive STRM roots).
	var libRoots, strmRoots []string
	if dbOK {
		libRoots = d.queryPaths(ctx,
			`SELECT path FROM library_roots WHERE enabled ORDER BY path`)
		strmRoots = d.queryPaths(ctx,
			`SELECT DISTINCT strm_root FROM archive_tasks
			 WHERE enabled AND strm_root <> '' ORDER BY strm_root`)
	}

	// 2. Library roots readable.
	add(checkPaths("library_roots", "媒体库根可读", libRoots, 0x4, // R_OK
		"尚未配置媒体库根目录", "在媒体库管理里检查库根路径与卷挂载（媒体卷只读挂载即可）"))

	// 3. STRM directories writable.
	add(checkPaths("strm_writable", "STRM 目录可写", strmRoots, 0x2, // W_OK
		"归档任务未配置 STRM 目录",
		"归档写 STRM 需要可写：媒体卷改 rw 挂载，或把 strm_root 放到 /data 下"))

	// 4. STRM path consistency sample.
	if !quick {
		add(d.checkStrmSample(ctx, dbOK))
	}

	// 5/6. Drive logins from cached drive_health (no probe).
	if d.Cloud != nil {
		health := d.Cloud.CachedDriveHealth(ctx)
		add(driveCheckItem("drive_p115", "115 登录", health["p115"]))
		add(driveCheckItem("drive_guangya", "光鸭登录", health["guangya"]))
	} else {
		add(envCheckItem{ID: "drive_p115", Name: "115 登录", Status: checkWarn,
			Detail: "网盘服务未配置", Hint: "在设置→网盘账号完成登录",
			Extra: map[string]any{"state": "unconfigured"}})
		add(envCheckItem{ID: "drive_guangya", Name: "光鸭登录", Status: checkWarn,
			Detail: "网盘服务未配置", Hint: "在设置→网盘账号完成登录",
			Extra: map[string]any{"state": "unconfigured"}})
	}

	// 7. System time vs database clock.
	add(d.checkClock(ctx, dbOK))

	// 8. Disk headroom (data dir + roots, worst wins).
	add(checkDisk(d.dataDir(), append(libRoots, strmRoots...)))

	// 9. Four port roles listening.
	add(d.checkPorts())

	// 10. Proxy environment.
	add(checkProxy())

	// 11. Media-info coverage (read-only count, no probing).
	if !quick {
		add(d.checkMediaCoverage(ctx, dbOK))
	}

	// 12/13. Backup freshness + secret.key (D2): on-demand
	// 体检 items only — deliberately NOT a resident 健康总览
	// (removed 0.10.89 at the user's word; do not resurrect).
	add(checkBackupFreshness(d.dataDir(), time.Now()))
	add(checkSecretKey(d.dataDir()))

	counts := map[string]int{checkOK: 0, checkWarn: 0, checkError: 0}
	overall := checkOK
	for _, it := range items {
		counts[it.Status]++
		if it.Status == checkError {
			overall = checkError
		} else if it.Status == checkWarn && overall == checkOK {
			overall = checkWarn
		}
	}
	return envCheckReport{
		Version:   Version,
		CheckedAt: time.Now().Format(time.RFC3339), // wire format; UI renders MM-DD HH:MM:SS
		Overall:   overall,
		Counts:    counts,
		Items:     items,
	}
}

func (d Deps) queryPaths(ctx context.Context, query string) []string {
	rows, err := d.Store.Pool().Query(ctx, query)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	seen := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return out
		}
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// checkPaths verifies each path exists and passes access(2)
// with mode (R_OK/W_OK) without creating anything.
func checkPaths(id, name string, paths []string, mode uint32,
	emptyDetail, hint string) envCheckItem {
	if len(paths) == 0 {
		// extra.state=unconfigured tells "not set up" from a
		// real warning in the diagnostics payload.
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: emptyDetail, Hint: hint,
			Extra: map[string]any{"state": "unconfigured"}}
	}
	var bad []string
	for _, p := range paths {
		if st, err := os.Stat(p); err != nil || !st.IsDir() ||
			syscall.Access(p, mode) != nil {
			bad = append(bad, p)
		}
	}
	if len(bad) == 0 {
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: fmt.Sprintf("%d 个目录正常：%s", len(paths),
				strings.Join(paths, "、"))}
	}
	status := checkWarn
	if len(bad) == len(paths) {
		status = checkError
	}
	return envCheckItem{ID: id, Name: name, Status: status,
		Detail: fmt.Sprintf("%d/%d 个目录异常：%s", len(bad), len(paths),
			strings.Join(bad, "、")),
		Hint: hint}
}

// checkStrmSample samples recent STRM items and verifies the
// file exists, has the .strm suffix, and carries a non-empty
// target line. Read-only; at most 50 files.
func (d Deps) checkStrmSample(ctx context.Context, dbOK bool) envCheckItem {
	const id, name = "strm_sample", "STRM 路径一致性抽样"
	if !dbOK {
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: "数据库不可用，未抽样", Hint: "先修复数据库连通"}
	}
	paths := d.queryPaths(ctx, `
SELECT path FROM items
WHERE is_strm AND missing_rounds = 0 AND path <> ''
ORDER BY id DESC LIMIT 50`)
	if len(paths) == 0 {
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: "库内暂无 STRM 条目，未抽样",
			Hint:   "归档入库后自动有样本；本地文件库可忽略"}
	}
	ok, missing, empty, badExt := 0, 0, 0, 0
	for _, p := range paths {
		if !strings.HasSuffix(strings.ToLower(p), ".strm") {
			badExt++
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			missing++
			continue
		}
		buf := make([]byte, 4096)
		n, _ := f.Read(buf)
		f.Close()
		if strings.TrimSpace(string(buf[:n])) == "" {
			empty++
			continue
		}
		ok++
	}
	extra := map[string]any{"sampled": len(paths), "ok": ok,
		"missing": missing, "empty": empty, "bad_ext": badExt}
	detail := fmt.Sprintf("抽样 %d 个 STRM：正常 %d，文件缺失 %d，内容为空 %d，后缀异常 %d",
		len(paths), ok, missing, empty, badExt)
	switch {
	case ok == len(paths):
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: detail, Extra: extra}
	case ok == 0:
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: detail, Extra: extra,
			Hint: "STRM 目录可能未挂载或路径已变更，检查卷挂载与库根/strm_root 对齐"}
	default:
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: detail, Extra: extra,
			Hint: "缺失的 STRM 多为源文件已移走，重新扫描媒体库可清理"}
	}
}

func driveCheckItem(id, name string, view cloudsvc.DriveHealthView) envCheckItem {
	extra := map[string]any{"state": view.State,
		"consecutive_failures": view.ConsecutiveFailures}
	switch view.State {
	case "ok":
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: view.Message, Extra: extra}
	case "expired":
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: view.Message, Extra: extra,
			Hint: "设置→网盘账号 扫码/更新登录"}
	case "unconfigured":
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: view.Message, Extra: extra,
			Hint: "不用该网盘可忽略；要用在设置→网盘账号登录"}
	default: // degraded / unknown / manual verification
		hint := "打开设置页查看，或点测试连接确认"
		if strings.Contains(view.Message, "人工安全验证") {
			hint = "在该网盘网页/App 完成验证码后，点测试连接或等自动复检恢复"
		}
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: view.Message, Extra: extra, Hint: hint}
	}
}

func (d Deps) checkClock(ctx context.Context, dbOK bool) envCheckItem {
	const id, name = "system_time", "系统时间"
	now := time.Now()
	zone, _ := now.Zone()
	detail := fmt.Sprintf("本地时间 %s（%s）",
		now.Format("2006-01-02 15:04:05"), zone)
	if !dbOK {
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: detail + "，数据库不可用未比对",
			Hint:   "容器时区建议 TZ=Asia/Shanghai"}
	}
	var dbNow time.Time
	if err := d.Store.Pool().QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: detail + "，数据库时间读取失败", Hint: "先修复数据库连通"}
	}
	diff := now.Sub(dbNow)
	if diff < 0 {
		diff = -diff
	}
	detail += fmt.Sprintf("，与数据库时钟差 %.1f 秒", diff.Seconds())
	switch {
	case diff > 5*time.Minute:
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: detail,
			Hint:   "时钟偏差过大影响签到/调度/令牌过期判断，检查宿主机 NTP 与容器 TZ"}
	case diff > time.Minute:
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: detail, Hint: "检查宿主机 NTP 与容器 TZ=Asia/Shanghai"}
	default:
		return envCheckItem{ID: id, Name: name, Status: checkOK, Detail: detail}
	}
}

func diskFree(path string) (total, free uint64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	return st.Blocks * uint64(st.Bsize), st.Bavail * uint64(st.Bsize), true
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func checkDisk(dataDir string, roots []string) envCheckItem {
	const id, name = "disk", "磁盘余量"
	paths := []string{dataDir}
	seen := map[string]bool{dataDir: true}
	for _, p := range roots {
		// Dedupe by parent chain: same mount reported once
		// per distinct path is fine, but identical paths and
		// nested roots would repeat the same filesystem.
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		paths = append(paths, p)
	}
	type usage struct {
		path        string
		total, free uint64
	}
	var usages []usage
	byDev := map[uint64]bool{}
	for _, p := range paths {
		total, free, ok := diskFree(p)
		if !ok {
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Stat(p, &st); err == nil {
			if byDev[st.Dev] {
				continue
			}
			byDev[st.Dev] = true
		}
		usages = append(usages, usage{p, total, free})
	}
	if len(usages) == 0 {
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: "无法读取磁盘余量（数据目录 " + dataDir + "）",
			Hint:   "检查数据目录挂载"}
	}
	sort.Slice(usages, func(i, j int) bool { return usages[i].free < usages[j].free })
	parts := make([]string, 0, len(usages))
	worst := checkOK
	for _, u := range usages {
		pct := 0.0
		if u.total > 0 {
			pct = float64(u.free) / float64(u.total) * 100
		}
		parts = append(parts, fmt.Sprintf("%s 可用 %s（%.0f%%）",
			u.path, humanBytes(u.free), pct))
		switch {
		case u.free < 1<<30 || pct < 2:
			worst = checkError
		case (u.free < 5<<30 || pct < 5) && worst == checkOK:
			worst = checkWarn
		}
	}
	it := envCheckItem{ID: id, Name: name, Status: worst,
		Detail: strings.Join(parts, "；")}
	if worst != checkOK {
		it.Hint = "清理旧备份/日志/镜像，或扩容数据卷；永久备份在 data/backups/permanent 不自动清理"
	}
	return it
}

// dialPort is a test seam.
var dialPort = func(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (d Deps) checkPorts() envCheckItem {
	const id, name = "ports", "四端口角色"
	var parts, bad []string
	seen := map[string]string{}
	for _, role := range d.portRoles() {
		host, port, err := net.SplitHostPort(role.addr)
		if err != nil {
			// Addr like ":8220" splits fine; anything else
			// is a config error worth flagging.
			bad = append(bad, role.name+" 地址无效 "+role.addr)
			continue
		}
		if prev, dup := seen[port]; dup {
			bad = append(bad, fmt.Sprintf("%s 与 %s 同为 %s 端口", prev, role.name, port))
			continue
		}
		seen[port] = role.name
		dialHost := host
		if dialHost == "" || dialHost == "0.0.0.0" || dialHost == "::" {
			dialHost = "127.0.0.1"
		}
		parts = append(parts, fmt.Sprintf("%s :%s", role.name, port))
		if err := dialPort(net.JoinHostPort(dialHost, port)); err != nil {
			bad = append(bad, fmt.Sprintf("%s :%s 未监听", role.name, port))
		}
	}
	if len(bad) == 0 {
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: strings.Join(parts, "、") + " 均在监听"}
	}
	status := checkWarn
	if len(bad) >= len(d.portRoles()) {
		status = checkError
	}
	return envCheckItem{ID: id, Name: name, Status: status,
		Detail: strings.Join(parts, "、") + "；异常：" + strings.Join(bad, "、"),
		Hint:   "检查 compose 端口映射与 TESEA_*_ADDR 环境变量，四个端口不可重复"}
}

func checkProxy() envCheckItem {
	const id, name = "proxy", "代理环境"
	cfg := httpx.CurrentProxyConfig()
	extra := map[string]any{
		"override":   cfg.Override,
		"http_proxy": cfg.HTTPProxy, "https_proxy": cfg.HTTPSProxy,
		"all_proxy": cfg.AllProxy, "no_proxy": cfg.NoProxy,
		"user_no_proxy": cfg.UserNoProxy,
	}
	// The web-settings proxy (http_proxy_url) wins over the
	// environment, so a broken env value is moot while it is set.
	if cfg.Override != "" {
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: "网页设置代理=" + cfg.Override +
				"（优先于环境变量）；不走代理：" +
				strings.Join(cfg.NoProxy, ","),
			Hint:  "内网服务（qB 等）在其他地址时，把它加进 compose 的 NO_PROXY",
			Extra: extra}
	}
	if len(cfg.Invalid) > 0 {
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: strings.Join(cfg.Invalid, "、") + " 不是有效的代理地址",
			Hint:   "修正 compose 中的 HTTP_PROXY/HTTPS_PROXY（形如 http://host:port）",
			Extra:  extra}
	}
	if !cfg.Configured() {
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: "未设置代理，全部直连（NO_PROXY 默认含 " +
				strings.Join(httpx.DefaultNoProxy, ",") + "）",
			Extra: extra}
	}
	var set []string
	if cfg.HTTPProxy != "" {
		set = append(set, "HTTP_PROXY="+cfg.HTTPProxy)
	}
	if cfg.HTTPSProxy != "" {
		set = append(set, "HTTPS_PROXY="+cfg.HTTPSProxy)
	}
	if cfg.AllProxy != "" {
		set = append(set, "ALL_PROXY="+cfg.AllProxy)
	}
	return envCheckItem{ID: id, Name: name, Status: checkOK,
		Detail: strings.Join(set, "、") + "；不走代理：" +
			strings.Join(cfg.NoProxy, ","),
		Hint:  "内网服务（qB 等）在其他地址时，把它加进 compose 的 NO_PROXY",
		Extra: extra}
}

// probePolicy is the 省流审计结论 (FBZ A2, 2026-12-20),
// surfaced verbatim in the media_coverage extra so the
// 体检 page can show it: playback never probes.
const probePolicy = "播放路径不做 ffprobe/不探流：流信息与海报标徽只用 media_streams 导入缓存，未探流条目靠文件名兜底；" +
	"直链走内存缓存+single-flight+预热，省流计数见 playback_stats"

// checkMediaCoverage counts playable items with probed media
// info, split by is_strm for the unprobed remainder, and
// attaches the playback 省流 counters (Resolver.Stats via
// Deps.Media.PlaybackResolver — no new API needed). Pure
// COUNT queries + atomic counter reads — nothing is probed
// here, and nothing probes at playback time either
// (probePolicy).
func (d Deps) checkMediaCoverage(ctx context.Context, dbOK bool) envCheckItem {
	const id, name = "media_coverage", "媒体信息覆盖率"
	if !dbOK {
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: "数据库不可用，未统计", Hint: "先修复数据库连通",
			Extra: map[string]any{"probe_policy": probePolicy}}
	}
	var total, probed, unprobedStrm, unprobedLocal int
	err := d.Store.Pool().QueryRow(ctx, `
SELECT count(*),
       count(*) FILTER (WHERE ms.probed_at IS NOT NULL
                          AND ms.streams <> '[]'::jsonb),
       count(*) FILTER (WHERE i.is_strm
                          AND (ms.probed_at IS NULL
                               OR ms.streams = '[]'::jsonb)),
       count(*) FILTER (WHERE NOT i.is_strm
                          AND (ms.probed_at IS NULL
                               OR ms.streams = '[]'::jsonb))
FROM items i
LEFT JOIN media_streams ms ON ms.item_id = i.id
WHERE i.type IN ('movie','episode') AND i.missing_rounds = 0`).
		Scan(&total, &probed, &unprobedStrm, &unprobedLocal)
	if err != nil {
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: "统计失败：" + err.Error(),
			Extra:  map[string]any{"probe_policy": probePolicy}}
	}
	unprobed := total - probed
	pct := 100.0
	if total > 0 {
		pct = float64(probed) / float64(total) * 100
	}
	extra := map[string]any{"total": total, "probed": probed,
		"unprobed": unprobed, "coverage_pct": pct,
		"unprobed_strm": unprobedStrm, "unprobed_local": unprobedLocal,
		"probe_policy": probePolicy}
	detail := fmt.Sprintf("可播放条目 %d，已探流 %d，未探流 %d（STRM %d / 本地 %d，覆盖率 %.1f%%）",
		total, probed, unprobed, unprobedStrm, unprobedLocal, pct)
	// 省流 counters ride along when the media service (and its
	// resolver) is wired; absent in bare-Deps tests.
	if d.Media != nil && d.Media.PlaybackResolver() != nil {
		stats := d.Media.PlaybackResolver().Stats()
		extra["playback_stats"] = stats
		if stats.ResolveTotal > 0 {
			detail += fmt.Sprintf("；直链缓存命中率 %.1f%%（播放 %d，上游取链 %d）",
				stats.CacheHitRate*100, stats.ResolveTotal, stats.UpstreamFetch)
		}
	}
	if total == 0 || pct >= 50 {
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: detail, Extra: extra}
	}
	return envCheckItem{ID: id, Name: name, Status: checkWarn,
		Detail: detail, Extra: extra,
		Hint: "未探流条目播放不探流（只用 media_streams 缓存），海报标徽靠文件名兜底；无需批量探流"}
}

// checkBackupFreshness (D2) reports the newest in-app backup
// under <data>/backups (+ permanent/) by mtime: <=48h green,
// >48h yellow, >7d (or none at all) red. Host-side backups
// (e.g. the host 04:20 cron dump outside the container) are
// invisible from here, so the detail/hint say exactly what
// was looked at instead of claiming "no backup exists".
func checkBackupFreshness(dataDir string, now time.Time) envCheckItem {
	const id, name = "backup_freshness", "备份新鲜度"
	var newest time.Time
	newestName := ""
	count := 0
	for _, sub := range []string{"backups", filepath.Join("backups", "permanent")} {
		entries, err := os.ReadDir(filepath.Join(dataDir, sub))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			n := strings.ToLower(e.Name())
			if !strings.HasSuffix(n, ".sql") && !strings.HasSuffix(n, ".sql.gz") {
				continue // manifests / .sha256 sidecars are not backups
			}
			info, err := e.Info()
			if err != nil || info.Size() == 0 {
				continue
			}
			count++
			if info.ModTime().After(newest) {
				newest, newestName = info.ModTime(), e.Name()
			}
		}
	}
	hint := "到备份页手动备份一次；宿主机每日备份在容器外、此项看不到，以宿主机备份目录为准"
	if count == 0 {
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: "应用内备份目录（data/backups）无备份文件", Hint: hint,
			Extra: map[string]any{"count": 0}}
	}
	age := now.Sub(newest)
	if age < 0 {
		age = 0
	}
	extra := map[string]any{"count": count, "newest": newestName,
		"newest_at": newest.Format(time.RFC3339),
		"age_hours": age.Hours()}
	detail := fmt.Sprintf("应用内最新备份 %s，%s（共 %d 份，含永久备份）",
		newestName, humanAge(age), count)
	switch {
	case age > 7*24*time.Hour:
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: detail, Hint: hint, Extra: extra}
	case age > 48*time.Hour:
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: detail, Hint: hint, Extra: extra}
	default:
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: detail, Extra: extra}
	}
}

func humanAge(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%.1f 小时前", d.Hours())
	default:
		return fmt.Sprintf("%.1f 天前", d.Hours()/24)
	}
}

// checkSecretKey (D2) verifies the settings-encryption key
// source without ever reading the key: TESEA_SECRET_KEY env
// wins; otherwise data/secret.key must exist, be a non-empty
// regular file, and not be group/world-readable (0600).
// Losing/rotating it makes every enc: setting (drive logins,
// tokens) undecryptable, and backups deliberately exclude it.
func checkSecretKey(dataDir string) envCheckItem {
	const id, name = "secret_key", "加密密钥 secret.key"
	if os.Getenv("TESEA_SECRET_KEY") != "" {
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: "由环境变量 TESEA_SECRET_KEY 提供（不落盘）",
			Extra:  map[string]any{"source": "env"}}
	}
	path := filepath.Join(dataDir, "secret.key")
	fi, err := os.Lstat(path)
	if err != nil {
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: "未找到 " + path + "，且未设置 TESEA_SECRET_KEY",
			Hint:   "恢复备份时必须带回原 secret.key，否则网盘登录等加密设置全部解不开；新装会自动生成",
			Extra:  map[string]any{"source": "missing"}}
	}
	extra := map[string]any{"source": "file",
		"perm": fmt.Sprintf("%04o", fi.Mode().Perm()), "size": fi.Size()}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: path + " 是符号链接，确认指向的密钥文件可信且已单独备份",
			Hint:   "密钥丢失=加密设置全废，备份时单独保管 secret.key（不要和数据库备份放一起）",
			Extra:  extra}
	case !fi.Mode().IsRegular() || fi.Size() == 0:
		return envCheckItem{ID: id, Name: name, Status: checkError,
			Detail: path + " 不是非空普通文件，加密设置将解不开",
			Hint:   "从旧数据目录恢复原 secret.key 后重启",
			Extra:  extra}
	case fi.Mode().Perm()&0o077 != 0:
		return envCheckItem{ID: id, Name: name, Status: checkWarn,
			Detail: fmt.Sprintf("%s 权限 %04o 过宽，应为 0600", path, fi.Mode().Perm()),
			Hint:   "chmod 600 secret.key；能读它的人能解开全部网盘登录与令牌",
			Extra:  extra}
	default:
		return envCheckItem{ID: id, Name: name, Status: checkOK,
			Detail: fmt.Sprintf("%s 存在，权限 %04o（内容未读取）", path, fi.Mode().Perm()),
			Hint:   "单独备份它：数据库备份不含密钥，丢了加密设置全废",
			Extra:  extra}
	}
}
