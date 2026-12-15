package boolx

import "testing"

func TestParse(t *testing.T) {
	for _, s := range []string{"1", "true", "TRUE", " yes ", "y", "on", "t"} {
		if !Parse(s, false) {
			t.Errorf("Parse(%q) = false", s)
		}
	}
	for _, s := range []string{"0", "false", "no", "n", "off", "f"} {
		if Parse(s, true) {
			t.Errorf("Parse(%q) = true", s)
		}
	}
	if !Parse("", true) || Parse("", false) {
		t.Error("empty must fall back to default")
	}
	if !Parse("garbage", true) || Parse("garbage", false) {
		t.Error("garbage must fall back to default")
	}
	if !ParseAny(true, false) || ParseAny(0.0, true) || !ParseAny("on", false) {
		t.Error("ParseAny mismatch")
	}
}
