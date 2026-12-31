package mediaserver

// STRM audit (P0 C1): three-state health check over the STRM
// items in the library, with a conservative fix for the safe
// subset only.
//
//	POST /api/strm/audit/run {limit?, offset?, probe_http?}
//	POST /api/strm/audit/fix {items:[{item_id,path,source_path}]}
//
// States: alive / dead / unknown. Unknown is never judged dead:
// a cloud-mount source whose mount is absent, an unprobed HTTP
// target, auth/throttle/network probe failures all stay unknown
// with the reason named. Dead requires definitive local
// evidence: empty source, the .strm file itself gone while its
// directory exists, or a local target gone while its directory
// exists.
//
// Fix acts only on that safe subset, only on explicitly listed
// items whose path/source still match the audit snapshot, and
// re-classifies server-side before touching anything. Fixing
// quarantines the local .strm file under
// <root>/.tesee-quarantine/ (hidden dir: the scanner skips it;
// suffix .quarantined keeps it out of ingestion even if moved)
// and marks the item missing/quarantined. Cloud files are never
// deleted or moved — a dead STRM is a local pointer problem.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/core/playback"
)

// STRM audit states / reasons.
const (
	strmAlive   = "alive"
	strmDead    = "dead"
	strmUnknown = "unknown"
)

type strmAuditItem struct {
	ItemID     int64  `json:"item_id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Path       string `json:"path"`
	SourcePath string `json:"source_path"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
	Detail     string `json:"detail,omitempty"`
	Fixable    bool   `json:"fixable"`
}

type strmAuditReport struct {
	Total        int             `json:"total"`   // denominator: all live STRM items
	Scanned      int             `json:"scanned"` // this run's slice
	Offset       int             `json:"offset"`
	Limit        int             `json:"limit"`
	CoveragePct  float64         `json:"coverage_pct"`
	Alive        int             `json:"alive"`
	Dead         int             `json:"dead"`
	Unknown      int             `json:"unknown"`
	Fixable      int             `json:"fixable"`
	ByReason     map[string]int  `json:"by_reason"`
	Items        []strmAuditItem `json:"items"` // dead + unknown only
	ProbeHTTP    bool            `json:"probe_http"`
	GeneratedAt  time.Time       `json:"generated_at"`
	CoverageNote string          `json:"coverage_note"`
}

const (
	strmAuditDefaultLimit = 500
	strmAuditMaxLimit     = 5000
	strmAuditMaxFix       = 200
)

// classifySTRM is the pure-ish core (filesystem stats + optional
// HTTP probe). probeHTTP=false leaves HTTP targets unknown
// instead of hammering external hosts on every audit.
func classifySTRM(path, source string, probeHTTP bool) (state, reason, detail string, fixable bool) {
	source = strings.TrimSpace(source)
	if source == "" {
		return strmDead, "empty_source", "STRM 无目标（source_path 为空）", true
	}
	// The .strm pointer file itself.
	if path != "" {
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				if dirExists(filepath.Dir(path)) {
					return strmDead, "strm_file_missing",
						"STRM 文件已不存在（目录仍在）", true
				}
				return strmUnknown, "strm_root_unavailable",
					"STRM 所在目录不可达（挂载/根目录异常），未判定死链", false
			}
			return strmUnknown, "strm_stat_error",
				"STRM 文件状态读取失败，未判定死链", false
		}
	}
	if playback.IsHTTPURL(source) {
		if !probeHTTP {
			return strmUnknown, "http_unprobed",
				"HTTP 目标未探针（开启 probe_http 后验收），未判定死链", false
		}
		res := playback.New(nil, nil).Acceptance(context.Background(), source, "")
		switch res.State {
		case playback.AcceptanceAlive:
			return strmAlive, "http_alive", res.Message, false
		case playback.AcceptanceDead:
			// HTTP dead is not in the safe fix subset: the
			// host may be temporarily gone and there is no
			// local evidence to quarantine on.
			return strmDead, "http_dead", res.Message, false
		default:
			return strmUnknown, "http_unknown", res.Message, false
		}
	}
	if fi, err := os.Stat(source); err == nil && !fi.IsDir() {
		return strmAlive, "local_target_present", "本地/挂载目标文件存在", false
	} else if err == nil && fi.IsDir() {
		return strmUnknown, "target_is_dir", "目标指向目录而非文件，未判定死链", false
	}
	if dirExists(filepath.Dir(source)) {
		return strmDead, "local_target_missing",
			"目标文件不存在（所在目录仍在）", true
	}
	// Parent unreachable: cloud mount absent in this container,
	// drive offline, root moved — all recoverable, never dead.
	return strmUnknown, "target_unreachable",
		"目标所在目录不可达（云挂载未挂载或离线），未判定死链；可用播放验收直连探针确认", false
}

func dirExists(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

// RunSTRMAudit scans one slice of live STRM items. The report's
// Total is the full denominator; CoveragePct is scanned/total
// for this slice, so a partial run can never masquerade as a
// full-library verdict.
func (s *Service) RunSTRMAudit(ctx context.Context, limit, offset int, probeHTTP bool) (*strmAuditReport, error) {
	if limit <= 0 {
		limit = strmAuditDefaultLimit
	}
	if limit > strmAuditMaxLimit {
		limit = strmAuditMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	rep := &strmAuditReport{
		Limit: limit, Offset: offset, ProbeHTTP: probeHTTP,
		ByReason: map[string]int{}, Items: []strmAuditItem{},
		GeneratedAt: time.Now(),
	}
	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM items WHERE is_strm AND missing_rounds=0`).
		Scan(&rep.Total); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
SELECT id, name, type, path, source_path FROM items
WHERE is_strm AND missing_rounds=0
ORDER BY id LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var it strmAuditItem
		if err := rows.Scan(&it.ItemID, &it.Name, &it.Type,
			&it.Path, &it.SourcePath); err != nil {
			return nil, err
		}
		it.State, it.Reason, it.Detail, it.Fixable =
			classifySTRM(it.Path, it.SourcePath, probeHTTP)
		rep.Scanned++
		rep.ByReason[it.Reason]++
		switch it.State {
		case strmAlive:
			rep.Alive++
		case strmDead:
			rep.Dead++
		default:
			rep.Unknown++
		}
		if it.Fixable {
			rep.Fixable++
		}
		if it.State != strmAlive {
			rep.Items = append(rep.Items, it)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if rep.Total > 0 {
		rep.CoveragePct = float64(rep.Scanned) * 100 / float64(rep.Total)
	} else {
		rep.CoveragePct = 100
	}
	rep.CoverageNote = fmt.Sprintf("本次扫描 %d / 全部 STRM %d（%.1f%%）；unknown 不判定死链，修复仅限本地证据确凿的安全子集",
		rep.Scanned, rep.Total, rep.CoveragePct)
	return rep, nil
}

type strmFixRequest struct {
	ItemID     int64  `json:"item_id"`
	Path       string `json:"path"`
	SourcePath string `json:"source_path"`
}

type strmFixResult struct {
	ItemID         int64  `json:"item_id"`
	OK             bool   `json:"ok"`
	QuarantinePath string `json:"quarantine_path,omitempty"`
	Message        string `json:"message"`
}

// quarantineDest picks the isolation path for a dead .strm:
// under the library root's hidden .tesee-quarantine dir when the
// file sits under a known root, else beside the file. The
// .quarantined suffix guarantees the scanner never re-ingests it
// even if someone moves it back by hand without renaming.
func quarantineDest(rootPath, strmPath string) string {
	if rootPath != "" {
		if rel, err := filepath.Rel(rootPath, strmPath); err == nil &&
			!strings.HasPrefix(rel, "..") {
			return filepath.Join(rootPath, ".tesee-quarantine",
				rel+".quarantined")
		}
	}
	return filepath.Join(filepath.Dir(strmPath), ".tesee-quarantine",
		filepath.Base(strmPath)+".quarantined")
}

// FixSTRMAudit quarantines the safe subset among explicitly
// listed items. Every item is re-loaded and re-classified; a
// path/source that no longer matches the audit snapshot, or a
// verdict that is no longer fixable-dead, is skipped untouched.
func (s *Service) FixSTRMAudit(ctx context.Context, reqs []strmFixRequest) ([]strmFixResult, error) {
	if len(reqs) == 0 {
		return nil, manualBadRequest("请选择要隔离的死 STRM")
	}
	if len(reqs) > strmAuditMaxFix {
		return nil, manualBadRequest("单次最多隔离 %d 条", strmAuditMaxFix)
	}
	out := make([]strmFixResult, 0, len(reqs))
	for _, req := range reqs {
		out = append(out, s.fixOneSTRM(ctx, req))
	}
	return out, nil
}

func (s *Service) fixOneSTRM(ctx context.Context, req strmFixRequest) strmFixResult {
	res := strmFixResult{ItemID: req.ItemID}
	var path, source, rootPath string
	err := s.pool.QueryRow(ctx, `
SELECT i.path, i.source_path, COALESCE(r.path,'')
FROM items i LEFT JOIN library_roots r ON r.id=i.root_id
WHERE i.id=$1 AND i.is_strm AND i.missing_rounds=0`, req.ItemID).
		Scan(&path, &source, &rootPath)
	if err != nil {
		res.Message = "条目不存在或已处理，未动"
		return res
	}
	if (req.Path != "" && req.Path != path) ||
		(req.SourcePath != "" && req.SourcePath != source) {
		res.Message = "条目路径已变化（与审计快照不一致），未动，请重新审计"
		return res
	}
	state, reason, _, fixable := classifySTRM(path, source, false)
	if state != strmDead || !fixable {
		res.Message = fmt.Sprintf("复检为 %s（%s），不在安全修复子集内，未动", state, reason)
		return res
	}
	// Quarantine the pointer file when it exists. Cloud targets
	// are never touched: only this local .strm moves.
	quarantine := ""
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			quarantine = quarantineDest(rootPath, path)
			if err := os.MkdirAll(filepath.Dir(quarantine), 0o755); err != nil {
				res.Message = "隔离目录创建失败，未动：" + err.Error()
				return res
			}
			// Never overwrite an earlier quarantined file.
			dest := quarantine
			for i := 1; ; i++ {
				if _, err := os.Stat(dest); os.IsNotExist(err) {
					break
				}
				dest = fmt.Sprintf("%s.%d", quarantine, i)
			}
			quarantine = dest
			if err := os.Rename(path, quarantine); err != nil {
				res.Message = "STRM 隔离移动失败，未动：" + err.Error()
				return res
			}
		}
	}
	tag, err := s.pool.Exec(ctx, `
UPDATE items SET missing_rounds=GREATEST(missing_rounds,1),
  missing_since=COALESCE(missing_since, now()),
  scrape_status='strm_quarantined', updated_at=now()
WHERE id=$1 AND is_strm AND path=$2 AND source_path=$3`,
		req.ItemID, path, source)
	if err != nil || tag.RowsAffected() == 0 {
		// Roll the file back: DB and filesystem must agree.
		if quarantine != "" {
			_ = os.Rename(quarantine, path)
		}
		res.Message = "条目标记失败，已回滚隔离移动"
		return res
	}
	res.OK = true
	res.QuarantinePath = quarantine
	if quarantine != "" {
		res.Message = "已隔离死 STRM（云端文件未动）"
	} else {
		res.Message = "已标记隔离（STRM 文件本已不存在，云端文件未动）"
	}
	s.log.Info("strm audit quarantine", "item", req.ItemID,
		"reason", reason, "quarantine", quarantine)
	return res
}

// registerSTRMAuditAdmin mounts run/fix behind admin auth.
func (s *Service) registerSTRMAuditAdmin(regAdmin routeReg) {
	regAdmin("POST /api/strm/audit/run", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Limit     int  `json:"limit"`
			Offset    int  `json:"offset"`
			ProbeHTTP bool `json:"probe_http"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		rep, err := s.RunSTRMAudit(r.Context(), body.Limit, body.Offset, body.ProbeHTTP)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "STRM 审计失败"})
			return
		}
		httpx.WriteJSON(w, 200, rep)
	})
	regAdmin("POST /api/strm/audit/fix", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Items []strmFixRequest `json:"items"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		results, err := s.FixSTRMAudit(r.Context(), body.Items)
		if err != nil {
			writeScrapeErr(w, err)
			return
		}
		fixed := 0
		for _, res := range results {
			if res.OK {
				fixed++
			}
		}
		httpx.WriteJSON(w, 200, map[string]any{
			"ok": true, "fixed": fixed, "total": len(results),
			"results": results,
			"note":    "仅隔离本地 STRM 指针，云端文件未删除/未移动",
		})
	})
}
