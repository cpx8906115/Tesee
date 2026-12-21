package imagex

import "testing"

// tmdb_image_base_url: default stays image.tmdb.org, a mirror
// base rewrites poster + redirect URLs, invalid falls back.
func TestTMDBImageBaseURLSetting(t *testing.T) {
	t.Cleanup(func() { _ = SetTMDBImageBaseURL("") })

	if got := TMDBImageURL("w500", "/abc.jpg"); got !=
		"https://image.tmdb.org/t/p/w500/abc.jpg" {
		t.Fatalf("default poster = %q", got)
	}
	if got := RedirectURL("/abc.jpg"); got !=
		"https://image.tmdb.org/t/p/w500/abc.jpg" {
		t.Fatalf("default redirect = %q", got)
	}

	if err := SetTMDBImageBaseURL("https://tmdb-img.example.com/"); err != nil {
		t.Fatal(err)
	}
	if got := TMDBImageURL("w185", "/abc.jpg"); got !=
		"https://tmdb-img.example.com/t/p/w185/abc.jpg" {
		t.Fatalf("mirror poster = %q", got)
	}
	if got := RedirectURLFor("/abc.jpg", SizeReq{W: 300}); got !=
		"https://tmdb-img.example.com/t/p/w342/abc.jpg" {
		t.Fatalf("mirror redirect = %q", got)
	}
	// Absolute URLs and non-TMDB paths are untouched.
	if got := TMDBImageURL("w500", "https://cdn.example.com/x.jpg"); got !=
		"https://cdn.example.com/x.jpg" {
		t.Fatalf("absolute passthrough = %q", got)
	}
	if got := TMDBImageURL("w500", "relative.jpg"); got != "" {
		t.Fatalf("relative path = %q, want empty", got)
	}

	// A base already ending in /t/p must not double it.
	if err := SetTMDBImageBaseURL("https://mirror.example.com/t/p"); err != nil {
		t.Fatal(err)
	}
	if got := TMDBImageURL("w500", "/abc.jpg"); got !=
		"https://mirror.example.com/t/p/w500/abc.jpg" {
		t.Fatalf("/t/p-suffixed base = %q", got)
	}

	// Invalid values fall back to the default and report.
	for _, bad := range []string{"not-a-url", "ftp://example.com", "https://"} {
		if err := SetTMDBImageBaseURL(bad); err == nil {
			t.Fatalf("SetTMDBImageBaseURL(%q) must error", bad)
		}
		if got := TMDBImageURL("w500", "/abc.jpg"); got !=
			"https://image.tmdb.org/t/p/w500/abc.jpg" {
			t.Fatalf("after bad %q poster = %q, want default", bad, got)
		}
	}

	// Clearing restores the default.
	if err := SetTMDBImageBaseURL("https://tmdb-img.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := SetTMDBImageBaseURL(""); err != nil {
		t.Fatal(err)
	}
	if got := TMDBImageURL("w500", "/abc.jpg"); got !=
		"https://image.tmdb.org/t/p/w500/abc.jpg" {
		t.Fatalf("after clear poster = %q", got)
	}
}
