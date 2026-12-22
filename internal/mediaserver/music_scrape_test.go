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
