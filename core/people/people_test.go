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
	if Tag("/a.jpg", time.Unix(0, 255)) != "ff-6" {
		t.Fatalf("Tag = %q", Tag("/a.jpg", time.Unix(0, 255)))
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
	// No probed streams: h264 placeholder + subtitles still merge.
	streams, _ = CombinedStreams(5, nil, subs[:1], "")
	if len(streams) != 2 ||
		streams[0].(map[string]any)["Codec"] != "h264" {
		t.Fatalf("placeholder streams = %v", streams)
	}
}
