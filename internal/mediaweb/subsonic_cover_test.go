package mediaweb

import (
	"bytes"
	"image/png"
	"testing"
)

func TestNormalizeCoverID(t *testing.T) {
	for in, want := range map[string]string{
		"al-123":    "al-123",
		"al-al-123": "al-123",
		"mf-456":    "so-456",
		"al-123_0":  "al-123",
		"123":       "123",
		"ar-ar-xyz": "ar-xyz",
		"pl-abc":    "pl-abc",
	} {
		if got := normalizeCoverID(in); got != want {
			t.Errorf("normalizeCoverID(%q)=%q want %q", in, got, want)
		}
	}
}

func TestCoverPlaceholderIsRealImage(t *testing.T) {
	cfg, err := png.DecodeConfig(bytes.NewReader(coverPlaceholderPNG))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 600 || cfg.Height != 600 {
		t.Fatalf("placeholder %dx%d, want 600x600", cfg.Width, cfg.Height)
	}
}
