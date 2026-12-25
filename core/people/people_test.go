package people

import (
	"strings"
	"testing"
	"time"
)

// Pure DTO assembly extracted from mediaserver/people.go; the
// DB-backed loaders/endpoints stay covered by each repo's
// people_test.go integration test.
func TestViewIDRoundTrip(t *testing.T) {
	if got := ViewID(42); got != "person-42" {
		t.Fatalf("ViewID = %q", got)
	}
	if id, ok := ParseViewID("person-42"); !ok || id != 42 {
		t.Fatalf("ParseViewID = %d,%v", id, ok)
	}
	if _, ok := ParseViewID("lib-1"); ok {
		t.Fatal("lib- prefix must not parse as person")
	}
}

func TestDTOAndTag(t *testing.T) {
	out := DTO([]PersonCredit{
		{PersonID: 7, Name: "某演员", Role: "主角", PosterPath: "/a.jpg",
			UpdatedAt: time.Unix(0, 12345)},
		{PersonID: 8, Name: "导演甲", Kind: "Director"},
	})
	if len(out) != 2 {
		t.Fatalf("DTO len = %d", len(out))
	}
	first := out[0].(map[string]any)
	if first["Id"] != "person-7" || first["Type"] != "Actor" ||
		first["PrimaryImageTag"] == nil {
		t.Fatalf("DTO[0] = %v", first)
	}
	second := out[1].(map[string]any)
	if second["Type"] != "Director" || second["PrimaryImageTag"] != nil {
		t.Fatalf("DTO[1] = %v", second)
	}
	if Tag("/a.jpg", time.Unix(0, 255)) == Tag("/b.jpg", time.Unix(0, 255)) {
		t.Fatal("same-length different paths must differ")
	}
	tag1 := Tag("/a.jpg", time.Unix(0, 255))
	if tag2 := Tag("/a.jpg", time.Unix(0, 255)); tag1 != tag2 {
		t.Fatalf("Tag unstable: %q vs %q", tag1, tag2)
	}
}

func TestCombinedStreamsMergesSubtitles(t *testing.T) {
	info := &MediaStreamInfo{Streams: []map[string]any{
		{"Type": "Video", "Codec": "HEVC", "Index": float64(0)},
		{"Type": "Subtitle", "Codec": "srt", "Index": float64(2),
			"IsExternal": true, "Path": "/m.zh.srt"},
		{"Type": "Data", "Codec": "bin", "Index": float64(9)},
	}}
	subs := []ExternalSubtitle{
		{ID: 1, Path: "/m.zh.srt", Language: "chi", Codec: "srt", IndexNo: 2},
		{ID: 2, Path: "/m.en.ass", Language: "eng", Codec: ".ass", IndexNo: 3},
	}
	streams, mapping := CombinedStreams(99, info, subs, "tok")
	if len(streams) != 3 {
		t.Fatalf("streams = %v", streams)
	}
	video := streams[0].(map[string]any)
	if video["Codec"] != "hevc" || video["IsDefault"] != true {
		t.Fatalf("video = %v", video)
	}
	zh := streams[1].(map[string]any)
	if zh["Index"] != 2 || zh["Language"] != "chi" ||
		!strings.Contains(zh["DeliveryUrl"].(string),
			"/Videos/99/99/Subtitles/2/Stream.srt?api_key=tok") {
		t.Fatalf("zh = %v", zh)
	}
	en := streams[2].(map[string]any)
	if en["Index"] != 3 || en["Codec"] != "ass" {
		t.Fatalf("en = %v", en)
	}
	if mapping[2].ID != 1 || mapping[3].ID != 2 {
		t.Fatalf("mapping = %v", mapping)
	}
	// No probed streams: no invented h264 placeholder;
	// subtitles still merge on their own.
	streams, _ = CombinedStreams(5, nil, subs[:1], "")
	if len(streams) != 1 ||
		streams[0].(map[string]any)["Type"] != "Subtitle" {
		t.Fatalf("unprobed streams = %v, want subtitle only", streams)
	}
}

func TestNormalizeStreamsTrimsDetailFields(t *testing.T) {
	out := NormalizeStreams([]map[string]any{
		{"Type": "Video", "Codec": "H264", "Index": float64(0),
			"Width": float64(1920), "Height": float64(1080),
			"DisplayTitle": "1080p H264", "Profile": "High",
			"AverageFrameRate": 25.0, "AspectRatio": "16:9",
			"BitRate": float64(1638000), "BitDepth": float64(8),
			"Path": "/CloudNAS/x/E06.mp4"},
		{"Type": "Audio", "Codec": "AAC", "Index": float64(1),
			"Channels": float64(2), "ChannelLayout": "stereo",
			"SampleRate": float64(48000), "Language": "chi",
			"DisplayTitle": "AAC stereo"},
	})
	if len(out) != 2 {
		t.Fatalf("out = %v", out)
	}
	for _, k := range []string{"DisplayTitle", "Profile",
		"AverageFrameRate", "AspectRatio", "BitRate", "BitDepth"} {
		if _, ok := out[0][k]; ok {
			t.Fatalf("video still carries %s: %v", k, out[0])
		}
	}
	if out[0]["Width"] == nil || out[0]["Codec"] != "h264" {
		t.Fatalf("video key fields lost: %v", out[0])
	}
	if _, ok := out[1]["SampleRate"]; ok {
		t.Fatalf("audio still carries SampleRate: %v", out[1])
	}
	if out[1]["Channels"] == nil || out[1]["Language"] != "chi" {
		t.Fatalf("audio key fields lost: %v", out[1])
	}
	// CombinedStreams strips Path before clients see it.
	streams, _ := CombinedStreams(1, &MediaStreamInfo{Streams: []map[string]any{
		{"Type": "Video", "Codec": "h264", "Index": float64(0),
			"Path": "/CloudNAS/x/E06.mp4"},
	}}, nil, "")
	if _, ok := streams[0].(map[string]any)["Path"]; ok {
		t.Fatalf("stream Path leaked: %v", streams[0])
	}
}

func TestNormalizeStreamsFixesSwappedDimensions(t *testing.T) {
	out := NormalizeStreams([]map[string]any{
		// Legacy Emby import: 2160p stored as 2160x3840.
		{"Type": "Video", "Codec": "hevc", "Index": float64(0),
			"Width": float64(2160), "Height": float64(3840),
			"AspectRatio": "16:9"},
		// True portrait stays portrait.
		{"Type": "Video", "Codec": "h264", "Index": float64(0),
			"Width": float64(1080), "Height": float64(1920),
			"AspectRatio": "9:16"},
		// Correct landscape untouched.
		{"Type": "Video", "Codec": "h264", "Index": float64(0),
			"Width": float64(3840), "Height": float64(2160),
			"AspectRatio": "16:9"},
	})
	want := [][2]float64{{3840, 2160}, {1080, 1920}, {3840, 2160}}
	for i, w := range want {
		if out[i]["Width"] != w[0] || out[i]["Height"] != w[1] {
			t.Fatalf("out[%d] = %vx%v, want %vx%v",
				i, out[i]["Width"], out[i]["Height"], w[0], w[1])
		}
	}
}

func TestNormalizeLanguageISO(t *testing.T) {
	cases := map[string]string{
		"zh": "chi", "zh-CN": "chi", "zh_CN": "chi", "chs": "chi",
		"简体": "chi", "zho": "chi", "chi": "chi",
		"zh-TW": "cht", "cht": "cht", "繁体": "cht",
		"en": "eng", "en-US": "eng", "eng": "eng", "english": "eng",
		"ja": "jpn", "ko": "kor", "fr": "fra", "de": "deu",
		"": "", "und": "", "unknown": "",
		"xx": "xx", // unknown passes through, never fabricated
	}
	for in, want := range cases {
		if got := NormalizeLanguageISO(in); got != want {
			t.Errorf("NormalizeLanguageISO(%q) = %q, want %q", in, got, want)
		}
	}
	// Probed stream languages normalise too.
	out := NormalizeStreams([]map[string]any{
		{"Type": "Audio", "Codec": "aac", "Index": float64(1), "Language": "zh-CN"},
		{"Type": "Subtitle", "Codec": "srt", "Index": float64(2), "Language": "en"},
	})
	if out[0]["Language"] != "chi" || out[1]["Language"] != "eng" {
		t.Fatalf("stream languages = %v / %v", out[0]["Language"], out[1]["Language"])
	}
}
