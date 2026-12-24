package mediaserver

import "testing"

// 8360 music search guards: %/_ search literally, pure-CJK
// queries get the name_chars pre-filter, ASCII/mixed do not.
func TestEscapeLikeAndNameCharsCond(t *testing.T) {
	if got := EscapeLike(`100%_x\y`); got != `100\%\_x\\y` {
		t.Fatalf("EscapeLike=%q", got)
	}
	cond, arg, ok := NameCharsCond("牧神记", 3)
	if !ok || arg != "牧,神,记" || cond == "" {
		t.Fatalf("NameCharsCond CJK: %q %q %v", cond, arg, ok)
	}
	if _, _, ok := NameCharsCond("abc", 3); ok {
		t.Fatal("ASCII query must not get name_chars cond")
	}
	if _, _, ok := NameCharsCond("牧a", 3); ok {
		t.Fatal("mixed query must not get name_chars cond")
	}
}
