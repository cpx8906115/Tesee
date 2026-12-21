package tgbot

import "testing"

// public_url appends one Tesea link line to the archive notice;
// unset/invalid keeps the stock template untouched.
func TestAppendPublicURL(t *testing.T) {
	const text = "🎬 测试 已归档"
	if got := appendPublicURL(text, ""); got != text {
		t.Fatalf("empty public_url changed text: %q", got)
	}
	if got := appendPublicURL(text, "nas.example:8220"); got != text {
		t.Fatalf("schemeless public_url changed text: %q", got)
	}
	want := text + "\n🔗 Tesea：https://nas.example:8220"
	if got := appendPublicURL(text, "https://nas.example:8220/"); got != want {
		t.Fatalf("append = %q, want %q", got, want)
	}
	if got := appendPublicURL(text, " http://192.168.1.10:8220 "); got !=
		text+"\n🔗 Tesea：http://192.168.1.10:8220" {
		t.Fatalf("append http = %q", got)
	}
}
