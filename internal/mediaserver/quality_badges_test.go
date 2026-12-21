package mediaserver

import (
	"reflect"
	"testing"
)

func TestQualityBadgesFromStreams(t *testing.T) {
	cases := []struct {
		name    string
		streams []map[string]any
		want    []string
	}{
		{
			name: "4K HDR DD+",
			streams: []map[string]any{
				{"Type": "Video", "Codec": "hevc", "Width": float64(3840),
					"Height": float64(2160), "VideoRange": "HDR10"},
				{"Type": "Audio", "Codec": "eac3", "Channels": float64(6)},
			},
			want: []string{"4K", "HDR", "DD+"},
		},
		{
			name: "1080p DTS cropped height",
			streams: []map[string]any{
				{"Type": "Video", "Codec": "h264", "Width": float64(1920),
					"Height": float64(800), "VideoRange": "SDR"},
				{"Type": "Audio", "Codec": "dts", "Profile": "DTS-HD MA"},
			},
			want: []string{"1080p", "DTS"},
		},
		{
			name: "dolby vision truehd atmos caps at 4",
			streams: []map[string]any{
				{"Type": "Video", "Codec": "hevc", "Width": float64(3840),
					"Height": float64(2160), "VideoRange": "DolbyVision"},
				{"Type": "Audio", "Codec": "truehd",
					"DisplayTitle": "TrueHD Atmos 7.1"},
			},
			want: []string{"4K", "杜比视界", "TrueHD", "Atmos"},
		},
		{
			name: "atmos codec wins over commentary dts",
			streams: []map[string]any{
				{"Type": "Video", "Codec": "hevc", "Width": float64(3840),
					"Height": float64(2160), "VideoRange": "HDR10+"},
				{"Type": "Audio", "Codec": "dts"},
				{"Type": "Audio", "Codec": "eac3",
					"DisplayTitle": "DD+ Atmos 5.1"},
			},
			want: []string{"4K", "HDR", "DD+", "Atmos"},
		},
		{
			name: "720p ac3",
			streams: []map[string]any{
				{"Type": "Video", "Codec": "h264", "Width": float64(1280),
					"Height": float64(720)},
				{"Type": "Audio", "Codec": "ac3"},
			},
			want: []string{"720p", "DD"},
		},
		{
			name: "no badge data",
			streams: []map[string]any{
				{"Type": "Video", "Codec": "h264", "Width": float64(640),
					"Height": float64(360), "VideoRange": "SDR"},
				{"Type": "Audio", "Codec": "aac"},
				{"Type": "Subtitle", "Codec": "srt"},
			},
			want: nil,
		},
		{name: "empty", streams: nil, want: nil},
	}
	for _, c := range cases {
		if got := qualityBadgesFromStreams(c.streams); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestQualityBadgesFilenameFallback(t *testing.T) {
	cases := []struct {
		name string
		path string
		want []string
	}{
		{"2160p hdr ddp atmos",
			"/media/115open/sylink/某片 (2024) {tmdb-1}/某片.2024.2160p.WEB-DL.HDR.DDP5.1.Atmos.mkv.strm",
			[]string{"4K", "HDR", "DD+", "Atmos"}},
		{"1080p dts",
			"Movie.2023.1080p.BluRay.x264.DTS-HD.MA.5.1.mkv",
			[]string{"1080p", "DTS"}},
		{"4k dovi truehd",
			"/CloudNAS/115open/片名 4K Dolby Vision TrueHD.mkv",
			[]string{"4K", "杜比视界", "TrueHD"}},
		{"720p ac3", "Show.S01E01.720p.HDTV.AC3.mkv",
			[]string{"720p", "DD"}},
		{"no tokens", "/media/115open/sylink/普通片名 (2020)/普通片名.mkv.strm", nil},
		{"empty", "", nil},
	}
	for _, c := range cases {
		if got := qualityBadgesFromName(c.path); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}

	// Stream row wins over filename; absent/empty row falls back.
	raw := []byte(`[{"Type":"Video","Codec":"h264","Width":1920,"Height":1080},
		{"Type":"Audio","Codec":"dts"}]`)
	if got := qualityBadges(raw, "X.2160p.HDR.mkv"); !reflect.DeepEqual(got,
		[]string{"1080p", "DTS"}) {
		t.Errorf("stream wins: got %v", got)
	}
	if got := qualityBadges(nil, "", "X.2160p.HDR.DDP5.1.mkv"); !reflect.DeepEqual(got,
		[]string{"4K", "HDR", "DD+"}) {
		t.Errorf("fallback: got %v", got)
	}
	if got := qualityBadges([]byte(`[]`), "plain.mkv"); got != nil {
		t.Errorf("no data: got %v, want nil", got)
	}
}
