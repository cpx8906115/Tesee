package mediaserver

import "testing"

func TestIsCompilationAlbum(t *testing.T) {
	comp := []string{
		"群星《2019网络流行歌曲速递(113)》十倍音效 MP3",
		"第3季 051-100",
		"流行合集  中国好声音12.9 无损5.1",
		"DJ 奔驰车震 1.12 无损5.1",
		"完美男声《HIFI试音极品Ⅱ》 UPDTS-WAV分轨",
		"车载音乐合辑",
	}
	for _, n := range comp {
		if !IsCompilationAlbum(n, 0) {
			t.Errorf("want compilation: %s", n)
		}
	}
	single := []string{
		"叶倩文 - 国语精选17首(1997)",
		"专辑 刘晓 绝唱 无损5.1 2.5",
		"王诗安2019全新创作《月》十倍音效 [WAV]",
		"周杰伦 - 叶惠美",
	}
	for _, n := range single {
		if IsCompilationAlbum(n, 1) {
			t.Errorf("want single-artist: %s", n)
		}
	}
	if !IsCompilationAlbum("无名专辑", 4) {
		t.Error("distinct artists >=4 should be compilation")
	}
	if IsCompilationAlbum("无名专辑", 3) {
		t.Error("distinct artists 3 should not be compilation by count")
	}
}

func TestCleanAlbumTerm(t *testing.T) {
	if got := cleanAlbumTerm("群星《2019网络流行歌曲速递(113)》十倍音效 MP3"); got != "2019网络流行歌曲速递(113)" {
		t.Errorf("clean = %q", got)
	}
	if got := cleanAlbumTerm("王诗安2019全新创作《月》十倍音效 [WAV]"); got != "王诗安2019全新创作 月" {
		t.Errorf("clean = %q", got)
	}
}

func TestParseTrackArtistTitle(t *testing.T) {
	a, ti, ok := ParseTrackArtistTitle("周杰伦 - 01. 晴天")
	if !ok || a != "周杰伦" || ti != "晴天" {
		t.Errorf("parse = %q %q %v", a, ti, ok)
	}
	if _, _, ok := ParseTrackArtistTitle("晴天"); ok {
		t.Error("no artist should not parse")
	}
}

func TestMusicSettingsSourceGates(t *testing.T) {
	cfg := DefaultMusicSettings()
	if !cfg.domesticOn() || !cfg.foreignOn() {
		t.Fatal("defaults should enable both sides")
	}
	cfg.NeteaseEnabled, cfg.QQEnabled, cfg.KugouEnabled = false, false, false
	if cfg.domesticOn() {
		t.Error("all domestic sources off should close domestic side")
	}
	cfg = DefaultMusicSettings()
	cfg.ItunesEnabled, cfg.DeezerEnabled, cfg.MusicBrainzOn = false, false, false
	if cfg.foreignOn() {
		t.Error("all foreign sources off should close foreign side")
	}
	// All sources off: cover chain stays retryable, no network.
	cfg.DomesticEnabled = false
	if hit, transient := scrapeAlbumCover(t.Context(), "x", nil, cfg); hit != nil || !transient {
		t.Errorf("sources off = %v,%v want nil,true", hit, transient)
	}
}

func TestMusicScrapeLogRing(t *testing.T) {
	musicRunMu.Lock()
	saved := musicLogRing
	musicLogRing = nil
	musicRunMu.Unlock()
	defer func() {
		musicRunMu.Lock()
		musicLogRing = saved
		musicRunMu.Unlock()
	}()
	for i := 0; i < 35; i++ {
		recordMusicScrapeLog(MusicScrapeLogEntry{At: int64(i), Trigger: "manual"})
	}
	_, log := MusicScrapeStatus()
	if len(log) != 30 || log[0].At != 34 || log[29].At != 5 {
		t.Errorf("ring len=%d first=%d last=%d", len(log), log[0].At, log[len(log)-1].At)
	}
}
