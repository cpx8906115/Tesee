package tools

import (
	"errors"
	"strings"
	"testing"
)

// Only OpenSubtitles is a real provider; any other stored value
// (including legacy placeholder values) must fail loudly with a
// fix-it message instead of a fake "reserved, not implemented"
// entry point.
func TestValidateSubtitleProvider(t *testing.T) {
	for _, ok := range []string{"", "opensubtitles", "OpenSubtitles", " opensubtitles "} {
		if err := validateSubtitleProvider(ok); err != nil {
			t.Errorf("provider %q: unexpected error %v", ok, err)
		}
	}
	for _, bad := range []string{"shooter", "assrt", "unknown"} {
		err := validateSubtitleProvider(bad)
		var pe *providerError
		if !errors.As(err, &pe) || pe.status != 400 {
			t.Errorf("provider %q: err = %v, want providerError 400", bad, err)
			continue
		}
		if !strings.Contains(pe.msg, "只支持 opensubtitles") {
			t.Errorf("provider %q: msg %q does not name the supported provider", bad, pe.msg)
		}
	}
}
