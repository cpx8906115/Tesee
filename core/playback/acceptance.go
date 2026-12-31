package playback

// Playback acceptance probe (P0 C2): prove one item actually
// plays, end to end, without playing it. The probe resolves the
// STRM source through the normal Resolver (cache included), then
// issues a single Range GET for at most 1KB against the signed
// direct URL and closes the body. It records no play state (the
// caller must not either), and the signed URL never leaves this
// package: results carry drive/cloud path/status only, and probe
// errors are mapped to generic kinds because http.Client errors
// embed the full URL.
//
// Three-state verdict, same discipline as the STRM audit:
//   - alive:   bytes came back (200/206)
//   - dead:    definitive absence (resolve not-found, HTTP 404/410)
//   - unknown: auth, throttle, network, 5xx, expired cache —
//     anything that might recover; never reported as dead.

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/httpx"
)

// Acceptance states.
const (
	AcceptanceAlive   = "alive"
	AcceptanceDead    = "dead"
	AcceptanceUnknown = "unknown"
)

// AcceptanceMaxBytes caps the probe body read at 1KB.
const AcceptanceMaxBytes = 1024

// AcceptanceResult is the probe verdict. Deliberately has no URL
// field: a signed direct link must not reach API responses/logs.
type AcceptanceResult struct {
	State          string `json:"state"` // alive | dead | unknown
	Drive          string `json:"drive,omitempty"`
	CloudPath      string `json:"cloud_path,omitempty"`
	CacheHit       bool   `json:"cache_hit,omitempty"`
	StatusCode     int    `json:"status_code,omitempty"`
	BytesRead      int    `json:"bytes_read"`
	RangeSupported bool   `json:"range_supported"`
	ContentType    string `json:"content_type,omitempty"`
	ContentRange   string `json:"content_range,omitempty"`
	ResolveMs      int64  `json:"resolve_ms"`
	ProbeMs        int64  `json:"probe_ms"`
	ErrorKind      string `json:"error_kind,omitempty"`
	Message        string `json:"message"`
}

// probeClient is replaceable in tests.
var acceptanceProbeClient = httpx.NewClient(15 * time.Second)

// Acceptance resolves source (mount path or http URL) and probes
// the result. An unmapped local source returns unknown with
// ErrorKind "local" — the caller (mediaserver) probes the local
// file itself; this package must not guess at filesystem paths.
func (r *Resolver) Acceptance(ctx context.Context, source, clientUA string) AcceptanceResult {
	source = strings.TrimSpace(source)
	if source == "" {
		return AcceptanceResult{State: AcceptanceDead, ErrorKind: "empty_source",
			Message: "STRM 无目标（空 source），无法播放"}
	}
	start := time.Now()
	d := r.Resolve(ctx, source, clientUA)
	res := AcceptanceResult{
		Drive: d.Drive, CloudPath: d.CloudPath, CacheHit: d.CacheHit,
		ResolveMs: time.Since(start).Milliseconds(),
	}
	switch d.Action {
	case ActionProxy:
		res.State, res.ErrorKind = AcceptanceUnknown, "local"
		res.Message = "本地文件源，由媒体服务本地探针验收"
		return res
	case ActionFailed:
		kind := drives.KindOf(d.Err)
		res.ErrorKind = string(kind)
		if kind == drives.KindNotFound || kind == drives.KindInvalid {
			res.State = AcceptanceDead
			res.Message = "云端文件不存在或路径无效（直链解析明确失败）"
		} else {
			res.State = AcceptanceUnknown
			res.Message = "直链解析失败，原因可能自愈（登录/限流/网络），不能判定为死链：" + string(kind)
		}
		return res
	}
	ua := r.EffectiveUA(ctx, clientUA)
	return probeAcceptanceURL(ctx, d.URL, ua, res)
}

// AcceptanceCached probes the exact cache entry the cache page
// lists, by its key. The cached signed URL is used internally
// only. An expired or negative entry is unknown, not dead: the
// next real play would re-resolve.
func (r *Resolver) AcceptanceCached(ctx context.Context, cacheKey, clientUA string) AcceptanceResult {
	r.mu.Lock()
	e, hit := r.cache[cacheKey]
	r.mu.Unlock()
	if !hit {
		return AcceptanceResult{State: AcceptanceUnknown, ErrorKind: "cache_miss",
			Message: "缓存条目已不存在（可能刚被清空或淘汰），请从条目详情验收"}
	}
	drive, cloudPath := splitCacheKey(cacheKey)
	res := AcceptanceResult{Drive: drive, CloudPath: cloudPath, CacheHit: true}
	if e.err != nil {
		res.State, res.ErrorKind = AcceptanceUnknown, string(drives.KindOf(e.err))
		res.Message = "该条目是失败缓存（负缓存），不能判定为死链；从条目详情验收会重新解析"
		return res
	}
	if !r.now().Before(e.expiresAt) {
		res.State, res.ErrorKind = AcceptanceUnknown, "cache_expired"
		res.Message = "缓存直链已过期，不能判定为死链；从条目详情验收会重新解析"
		return res
	}
	ua := r.EffectiveUA(ctx, clientUA)
	return probeAcceptanceURL(ctx, e.url, ua, res)
}

func splitCacheKey(key string) (drive, cloudPath string) {
	parts := strings.Split(key, "|")
	if len(parts) >= 3 {
		return parts[0], strings.Join(parts[1:len(parts)-1], "|")
	}
	return "", key
}

// probeAcceptanceURL is the shared ≤1KB Range probe. rawURL is a
// signed link: it is never copied into the result, and transport
// errors (which embed it) are never surfaced verbatim.
func probeAcceptanceURL(ctx context.Context, rawURL, ua string, res AcceptanceResult) AcceptanceResult {
	start := time.Now()
	defer func() { res.ProbeMs = time.Since(start).Milliseconds() }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		res.State, res.ErrorKind = AcceptanceUnknown, "bad_url"
		res.Message = "直链格式异常，无法探针（未判定死链）"
		return res
	}
	req.Header.Set("Range", "bytes=0-1023")
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := acceptanceProbeClient.Do(req)
	if err != nil {
		// err.Error() contains the signed URL: never surface it.
		res.State, res.ErrorKind = AcceptanceUnknown, "network"
		res.Message = "探针请求网络失败，不能判定为死链"
		return res
	}
	defer resp.Body.Close()
	res.StatusCode = resp.StatusCode
	res.ContentType = resp.Header.Get("Content-Type")
	res.ContentRange = resp.Header.Get("Content-Range")
	switch {
	case resp.StatusCode == http.StatusPartialContent ||
		resp.StatusCode == http.StatusOK:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, AcceptanceMaxBytes))
		res.BytesRead = len(body)
		res.RangeSupported = resp.StatusCode == http.StatusPartialContent
		if len(body) == 0 {
			res.State, res.ErrorKind = AcceptanceUnknown, "empty_body"
			res.Message = "直链返回空内容，无法确认可播放（未判定死链）"
			return res
		}
		res.State = AcceptanceAlive
		if res.RangeSupported {
			res.Message = "验收通过：直链可达且支持 Range（206）"
		} else {
			res.Message = "验收通过：直链可达（服务端忽略 Range 返回 200，已限读 1KB）"
		}
	case resp.StatusCode == http.StatusNotFound ||
		resp.StatusCode == http.StatusGone:
		res.State, res.ErrorKind = AcceptanceDead, "http_not_found"
		res.Message = "直链目标不存在（HTTP 404/410），判定为死链"
	case resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden:
		res.State, res.ErrorKind = AcceptanceUnknown, "auth"
		res.Message = "直链被拒（401/403，可能是 UA 绑定或登录失效），不能判定为死链"
	case resp.StatusCode == http.StatusTooManyRequests:
		res.State, res.ErrorKind = AcceptanceUnknown, "throttle"
		res.Message = "直链限流（429），稍后再验收，不能判定为死链"
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		res.State, res.ErrorKind = AcceptanceUnknown, "range_not_satisfiable"
		res.Message = "Range 不可满足（416，文件可能为空），未判定死链"
	default:
		res.State, res.ErrorKind = AcceptanceUnknown, "http_status"
		res.Message = "直链返回异常状态，不能判定为死链"
	}
	return res
}

// MappedSource reports whether source maps to a cloud drive
// (and to what), without resolving. Callers use it to decide
// between the cloud probe and a local-file probe.
func (r *Resolver) MappedSource(ctx context.Context, source string) (drive, cloudPath string, ok bool) {
	m, ok := r.mapSource(ctx, strings.TrimSpace(source))
	if !ok {
		return "", "", false
	}
	return m.Drive, m.CloudPath, true
}
