package mediaserver

// Domestic music sources (2026-12-22 用户: 国内源为主，
// 网易云/QQ音乐/酷狗都接，国外源兜底）: NetEase cloudsearch,
// QQ Music search and Kugou mobile search run in parallel and
// the first validated hit wins; iTunes/Deezer/MusicBrainz
// only run when all three clean-miss. Every result is
// relevance-checked (album/song/artist name must match the
// query) because domestic search happily returns covers and
// same-name albums first. QQ search currently answers empty
// lists from this egress (sign/region gated): it counts as a
// clean miss and never blocks the race. Pacing is per-host
// in musicPace; errors never mark an item miss by themselves.

import (
	"context"
	"encoding/base64"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

// normMusicName lowercases and strips spaces/punctuation for
// relevance comparison.
func normMusicName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// nameMatchesTerm: candidate name appears in the query term
// (term is "artist album" / "artist title" / album alone).
func nameMatchesTerm(name, term string) bool {
	n, t := normMusicName(name), normMusicName(term)
	if len([]rune(n)) < 3 {
		return n != "" && n == t // "13" must not match any term containing 13
	}
	return t != "" && (strings.Contains(t, n) || strings.Contains(n, t))
}

type musicSourceFn func(ctx context.Context) (*musicHit, error)

// raceMusicHit runs sources in parallel; first hit wins and
// cancels the rest. Returns (hit, cleanMisses, errs).
func raceMusicHit(ctx context.Context, fns ...musicSourceFn) (*musicHit, int, int) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type res struct {
		h   *musicHit
		err error
	}
	ch := make(chan res, len(fns))
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func(fn musicSourceFn) {
			defer logx.Recover(nil, "music-domestic-source")
			defer wg.Done()
			h, err := fn(rctx)
			ch <- res{h, err}
		}(fn)
	}
	go func() { defer close(ch); wg.Wait() }()
	clean, errs := 0, 0
	for r := range ch {
		if r.err != nil {
			if ctx.Err() == nil {
				errs++
			}
			continue
		}
		if r.h != nil && (r.h.Artwork != "" || r.h.Millis > 0) {
			return r.h, clean, errs
		}
		clean++
	}
	return nil, clean, errs
}

// --- NetEase （网易云） ---

func neteaseSearch(ctx context.Context, term string, typ int) (map[string]any, error) {
	u := fmt.Sprintf("https://music.163.com/api/cloudsearch/pc?s=%s&type=%d&offset=0&total=true&limit=10",
		url.QueryEscape(term), typ)
	var body struct {
		Result map[string]any `json:"result"`
		Code   int            `json:"code"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return nil, err
	}
	return body.Result, nil
}

func neteaseAlbum(ctx context.Context, term string) (*musicHit, error) {
	return musicCached("netease-album|"+term, func() (*musicHit, error) {
		res, err := neteaseSearch(ctx, term, 10)
		if err != nil {
			return nil, err
		}
		albums, _ := res["albums"].([]any)
		for _, av := range albums {
			a, _ := av.(map[string]any)
			name, _ := a["name"].(string)
			pic, _ := a["picUrl"].(string)
			if pic == "" || !nameMatchesTerm(name, term) {
				continue
			}
			artist := ""
			if ar, ok := a["artist"].(map[string]any); ok {
				artist, _ = ar["name"].(string)
			}
			year := 0
			if pt, ok := a["publishTime"].(float64); ok && pt > 0 {
				year = time.UnixMilli(int64(pt)).Year()
			}
			return &musicHit{Artwork: pic + "?param=600y600", Year: year,
				Artist: artist, Source: "netease"}, nil
		}
		return nil, nil
	})
}

func neteaseSongHit(ctx context.Context, term string) (*musicHit, error) {
	return musicCached("netease-song|"+term, func() (*musicHit, error) {
		id, hit, err := neteaseSong(ctx, term)
		_ = id
		return hit, err
	})
}

// neteaseSong returns song id + hit for a validated match.
func neteaseSong(ctx context.Context, term string) (int64, *musicHit, error) {
	res, err := neteaseSearch(ctx, term, 1)
	if err != nil {
		return 0, nil, err
	}
	songs, _ := res["songs"].([]any)
	for _, sv := range songs {
		s, _ := sv.(map[string]any)
		name, _ := s["name"].(string)
		if !nameMatchesTerm(name, term) {
			continue
		}
		artist := ""
		if ars, ok := s["ar"].([]any); ok && len(ars) > 0 {
			if ar, ok := ars[0].(map[string]any); ok {
				artist, _ = ar["name"].(string)
			}
		}
		// Term carries the artist: a cover version by someone
		// else must not win.
		if artist != "" && !nameMatchesTerm(artist, term) &&
			len(strings.Fields(term)) > 1 {
			continue
		}
		pic := ""
		if al, ok := s["al"].(map[string]any); ok {
			pic, _ = al["picUrl"].(string)
		}
		if pic != "" {
			pic += "?param=600y600"
		}
		var millis int64
		if dt, ok := s["dt"].(float64); ok {
			millis = int64(dt)
		}
		idf, _ := s["id"].(float64)
		return int64(idf), &musicHit{Artwork: pic, Artist: artist,
			Millis: millis, Source: "netease"}, nil
	}
	return 0, nil, nil
}

func neteaseArtistAvatar(ctx context.Context, artist string) (string, string) {
	res, err := neteaseSearch(ctx, artist, 100)
	if err != nil {
		return "", ""
	}
	artists, _ := res["artists"].([]any)
	for _, av := range artists {
		a, _ := av.(map[string]any)
		name, _ := a["name"].(string)
		pic, _ := a["picUrl"].(string)
		if pic != "" && normMusicName(name) == normMusicName(artist) {
			return pic + "?param=600y600", "netease"
		}
	}
	return "", ""
}

func neteaseLyrics(ctx context.Context, artist, title string) (string, error) {
	id, hit, err := neteaseSong(ctx, artist+" "+title)
	if err != nil || hit == nil || id == 0 {
		return "", err
	}
	u := fmt.Sprintf("https://music.163.com/api/song/lyric?id=%d&lv=1&kv=1&tv=-1", id)
	var body struct {
		Lrc struct {
			Lyric string `json:"lyric"`
		} `json:"lrc"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return "", err
	}
	return body.Lrc.Lyric, nil
}

// --- Kugou （酷狗） ---

func kugouAlbum(ctx context.Context, term string) (*musicHit, error) {
	return musicCached("kugou-album|"+term, func() (*musicHit, error) {
		u := "http://mobilecdn.kugou.com/api/v3/search/album?format=json&page=1&pagesize=10&keyword=" +
			url.QueryEscape(term)
		var body struct {
			Data struct {
				Info []struct {
					AlbumName   string `json:"albumname"`
					SingerName  string `json:"singername"`
					ImgURL      string `json:"imgurl"`
					PublishTime string `json:"publishtime"`
				} `json:"info"`
			} `json:"data"`
		}
		if _, err := musicGetJSON(ctx, u, &body); err != nil {
			return nil, err
		}
		for _, a := range body.Data.Info {
			if a.ImgURL == "" || !nameMatchesTerm(a.AlbumName, term) {
				continue
			}
			return &musicHit{
				Artwork: strings.Replace(a.ImgURL, "{size}", "400", 1),
				Year:    releaseYear(a.PublishTime),
				Artist:  a.SingerName, Source: "kugou"}, nil
		}
		return nil, nil
	})
}

type kugouSongRow struct {
	Hash       string `json:"hash"`
	SongName   string `json:"songname"`
	SingerName string `json:"singername"`
	Duration   int64  `json:"duration"`
}

func kugouSongSearch(ctx context.Context, term string) ([]kugouSongRow, error) {
	u := "http://mobilecdn.kugou.com/api/v3/search/song?format=json&page=1&pagesize=10&showtype=1&keyword=" +
		url.QueryEscape(term)
	var body struct {
		Data struct {
			Info []kugouSongRow `json:"info"`
		} `json:"data"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return nil, err
	}
	return body.Data.Info, nil
}

func kugouSongHit(ctx context.Context, term string) (*musicHit, error) {
	return musicCached("kugou-song|"+term, func() (*musicHit, error) {
		rows, err := kugouSongSearch(ctx, term)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Duration == 0 || !nameMatchesTerm(r.SongName, term) {
				continue
			}
			if r.SingerName != "" && !nameMatchesTerm(r.SingerName, term) &&
				len(strings.Fields(term)) > 1 {
				continue
			}
			return &musicHit{Artist: r.SingerName,
				Millis: r.Duration * 1000, Source: "kugou"}, nil
		}
		return nil, nil
	})
}

func kugouArtistAvatar(ctx context.Context, artist string) (string, string) {
	u := "http://mobilecdn.kugou.com/api/v3/search/singer?format=json&page=1&pagesize=5&keyword=" +
		url.QueryEscape(artist)
	var body struct {
		Data []struct {
			SingerName string `json:"singername"`
			SingerID   int64  `json:"singerid"`
		} `json:"data"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return "", ""
	}
	for _, s := range body.Data {
		if normMusicName(s.SingerName) != normMusicName(artist) || s.SingerID == 0 {
			continue
		}
		iu := fmt.Sprintf("http://mobilecdn.kugou.com/api/v3/singer/info?singerid=%d", s.SingerID)
		var info struct {
			Data struct {
				ImgURL string `json:"imgurl"`
			} `json:"data"`
		}
		if _, err := musicGetJSON(ctx, iu, &info); err != nil {
			return "", ""
		}
		if info.Data.ImgURL != "" {
			return strings.Replace(info.Data.ImgURL, "{size}", "400", 1), "kugou"
		}
		return "", ""
	}
	return "", ""
}

func kugouLyrics(ctx context.Context, artist, title string) (string, error) {
	term := artist + " " + title
	rows, err := kugouSongSearch(ctx, term)
	if err != nil {
		return "", err
	}
	var row *kugouSongRow
	for i := range rows {
		if nameMatchesTerm(rows[i].SongName, term) &&
			(rows[i].SingerName == "" || nameMatchesTerm(rows[i].SingerName, term)) {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		return "", nil
	}
	u := fmt.Sprintf("http://krcs.kugou.com/search?ver=1&man=yes&client=mobi&keyword=%s&duration=%d&hash=%s",
		url.QueryEscape(term), row.Duration*1000, row.Hash)
	var cand struct {
		Candidates []struct {
			ID        string `json:"id"`
			AccessKey string `json:"accesskey"`
		} `json:"candidates"`
	}
	if _, err := musicGetJSON(ctx, u, &cand); err != nil {
		return "", err
	}
	if len(cand.Candidates) == 0 {
		return "", nil
	}
	c := cand.Candidates[0]
	du := fmt.Sprintf("http://lyrics.kugou.com/download?ver=1&client=pc&id=%s&accesskey=%s&fmt=lrc&charset=utf8",
		c.ID, c.AccessKey)
	var dl struct {
		Content string `json:"content"`
	}
	if _, err := musicGetJSON(ctx, du, &dl); err != nil {
		return "", err
	}
	b, err := base64.StdEncoding.DecodeString(dl.Content)
	if err != nil {
		return "", nil
	}
	return string(b), nil
}

// --- QQ Music (QQ音乐） ---

func qqSearch(ctx context.Context, term string, t int) ([]map[string]any, error) {
	u := fmt.Sprintf("https://c.y.qq.com/soso/fcgi-bin/client_search_cp?ct=24&new_json=1&t=%d&p=1&n=10&w=%s&format=json&inCharset=utf8&outCharset=utf-8&platform=yqq.json&needNewCode=0",
		t, url.QueryEscape(term))
	var body struct {
		Data map[string]struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return nil, err
	}
	for _, v := range body.Data {
		if len(v.List) > 0 {
			return v.List, nil
		}
	}
	return nil, nil
}

func qqStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func qqAlbum(ctx context.Context, term string) (*musicHit, error) {
	return musicCached("qq-album|"+term, func() (*musicHit, error) {
		list, err := qqSearch(ctx, term, 8)
		if err != nil {
			return nil, err
		}
		for _, a := range list {
			name := qqStr(a, "albumName", "name")
			mid := qqStr(a, "albumMID", "albummid", "mid")
			if mid == "" || !nameMatchesTerm(name, term) {
				continue
			}
			return &musicHit{
				Artwork: "https://y.gtimg.cn/music/photo_new/T002R500x500M000" + mid + ".jpg",
				Artist:  qqStr(a, "singerName", "singername"),
				Source:  "qq"}, nil
		}
		return nil, nil
	})
}

func qqSongHit(ctx context.Context, term string) (*musicHit, error) {
	return musicCached("qq-song|"+term, func() (*musicHit, error) {
		list, err := qqSearch(ctx, term, 0)
		if err != nil {
			return nil, err
		}
		for _, s := range list {
			name := qqStr(s, "name", "songname")
			if !nameMatchesTerm(name, term) {
				continue
			}
			artist := ""
			if singers, ok := s["singer"].([]any); ok && len(singers) > 0 {
				if sg, ok := singers[0].(map[string]any); ok {
					artist = qqStr(sg, "name")
				}
			}
			if artist != "" && !nameMatchesTerm(artist, term) &&
				len(strings.Fields(term)) > 1 {
				continue
			}
			art := ""
			if al, ok := s["album"].(map[string]any); ok {
				if mid := qqStr(al, "mid", "albummid"); mid != "" {
					art = "https://y.gtimg.cn/music/photo_new/T002R500x500M000" + mid + ".jpg"
				}
			}
			var millis int64
			if iv, ok := s["interval"].(float64); ok {
				millis = int64(iv) * 1000
			}
			if art == "" && millis == 0 {
				continue
			}
			return &musicHit{Artwork: art, Artist: artist,
				Millis: millis, Source: "qq"}, nil
		}
		return nil, nil
	})
}

func qqArtistAvatar(ctx context.Context, artist string) (string, string) {
	list, err := qqSearch(ctx, artist, 9)
	if err != nil {
		return "", ""
	}
	for _, s := range list {
		name := qqStr(s, "singerName", "name")
		mid := qqStr(s, "singerMID", "singermid", "mid")
		if mid != "" && normMusicName(name) == normMusicName(artist) {
			return "https://y.gtimg.cn/music/photo_new/T001R500x500M000" + mid + ".jpg", "qq"
		}
	}
	return "", ""
}

func qqLyrics(ctx context.Context, artist, title string) (string, error) {
	list, err := qqSearch(ctx, artist+" "+title, 0)
	if err != nil {
		return "", err
	}
	mid := ""
	for _, s := range list {
		if nameMatchesTerm(qqStr(s, "name", "songname"), artist+" "+title) {
			mid = qqStr(s, "mid", "songmid")
			break
		}
	}
	if mid == "" {
		return "", nil
	}
	u := "https://c.y.qq.com/lyric/fcgi-bin/fcg_query_lyric_new.fcg?songmid=" +
		url.QueryEscape(mid) + "&format=json&nobase64=1&g_tk=5381&loginUin=0&hostUin=0&inCharset=utf8&outCharset=utf-8&notice=0&platform=yqq.json&needNewCode=0"
	var body struct {
		Lyric string `json:"lyric"`
	}
	if _, err := musicGetJSON(ctx, u, &body); err != nil {
		return "", err
	}
	return body.Lyric, nil
}

// domesticAlbumRace / domesticSongRace: 网易云+酷狗+QQ 并行竞速,
// honouring the per-source switches in 音乐设置.
func domesticAlbumRace(ctx context.Context, term string, cfg MusicSettings) (*musicHit, int, int) {
	var fns []musicSourceFn
	if cfg.NeteaseEnabled {
		fns = append(fns, func(c context.Context) (*musicHit, error) { return neteaseAlbum(c, term) })
	}
	if cfg.KugouEnabled {
		fns = append(fns, func(c context.Context) (*musicHit, error) { return kugouAlbum(c, term) })
	}
	if cfg.QQEnabled {
		fns = append(fns, func(c context.Context) (*musicHit, error) { return qqAlbum(c, term) })
	}
	if len(fns) == 0 {
		return nil, 0, 0
	}
	return raceMusicHit(ctx, fns...)
}

func domesticSongRace(ctx context.Context, term string, cfg MusicSettings) (*musicHit, int, int) {
	var fns []musicSourceFn
	if cfg.NeteaseEnabled {
		fns = append(fns, func(c context.Context) (*musicHit, error) { return neteaseSongHit(c, term) })
	}
	if cfg.KugouEnabled {
		fns = append(fns, func(c context.Context) (*musicHit, error) { return kugouSongHit(c, term) })
	}
	if cfg.QQEnabled {
		fns = append(fns, func(c context.Context) (*musicHit, error) { return qqSongHit(c, term) })
	}
	if len(fns) == 0 {
		return nil, 0, 0
	}
	return raceMusicHit(ctx, fns...)
}

// domesticLyrics races the three lyric sources; first synced
// text wins. ("", nil) = clean miss everywhere.
func domesticLyrics(ctx context.Context, artist, title string, cfg MusicSettings) (string, error) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type res struct {
		text string
		err  error
	}
	var fns []func(context.Context, string, string) (string, error)
	if cfg.NeteaseEnabled {
		fns = append(fns, neteaseLyrics)
	}
	if cfg.KugouEnabled {
		fns = append(fns, kugouLyrics)
	}
	if cfg.QQEnabled {
		fns = append(fns, qqLyrics)
	}
	if len(fns) == 0 {
		return "", nil
	}
	ch := make(chan res, len(fns))
	for _, fn := range fns {
		go func(fn func(context.Context, string, string) (string, error)) {
			// The receiver counts len(fns) results: always
			// send, even on panic.
			defer logx.Recover(nil, "music-domestic-lyrics")
			t, err := func() (t string, err error) {
				defer logx.Recover(nil, "music-domestic-lyrics-source")
				return fn(rctx, artist, title)
			}()
			ch <- res{t, err}
		}(fn)
	}
	var lastErr error
	for i := 0; i < len(fns); i++ {
		r := <-ch
		if r.text != "" {
			return r.text, nil
		}
		if r.err != nil && ctx.Err() == nil {
			lastErr = r.err
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", nil
}

// domesticAvatar races artist avatar sources.
func domesticAvatar(ctx context.Context, artist string, cfg MusicSettings) (string, string) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type res struct{ url, src string }
	var fns []func(context.Context, string) (string, string)
	if cfg.NeteaseEnabled {
		fns = append(fns, neteaseArtistAvatar)
	}
	if cfg.KugouEnabled {
		fns = append(fns, kugouArtistAvatar)
	}
	if cfg.QQEnabled {
		fns = append(fns, qqArtistAvatar)
	}
	if len(fns) == 0 {
		return "", ""
	}
	ch := make(chan res, len(fns))
	for _, fn := range fns {
		go func(fn func(context.Context, string) (string, string)) {
			defer logx.Recover(nil, "music-domestic-avatar")
			u, s := func() (u, s string) {
				defer logx.Recover(nil, "music-domestic-avatar-source")
				return fn(rctx, artist)
			}()
			ch <- res{u, s}
		}(fn)
	}
	for i := 0; i < len(fns); i++ {
		if r := <-ch; r.url != "" {
			return r.url, r.src
		}
	}
	return "", ""
}
