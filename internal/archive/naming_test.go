package archive

import (
	"strings"
	"testing"
)

// The default template set must render byte-identically to
// DefaultNamer across the shapes production actually plans:
// tv/movie, year present/absent, nil season/episode, nested and
// empty category subdirs, illegal title characters, ext with and
// without the dot, subtitle compound ext.
func TestTemplateNamerDefaultEquivalence(t *testing.T) {
	s2, e3 := 2, 3
	s0, e194 := 0, 194
	cases := []struct {
		m           Match
		season, ep  *int
		ext, subdir string
	}{
		{Match{ID: 42, Title: "示例剧", Year: 2024, MediaType: "tv"}, &s2, &e3, ".mkv", "电视剧"},
		{Match{ID: 42, Title: "示例剧", Year: 0, MediaType: "tv"}, &s2, &e3, ".mkv", "电视剧"},
		{Match{ID: 42, Title: "示例剧", Year: 2024, MediaType: "tv"}, nil, nil, "mkv", "动漫"},
		{Match{ID: 888, Title: "遮天", Year: 2026, MediaType: "tv"}, &s0, &e194, ".mp4", "国产剧"},
		{Match{ID: 7, Title: "示例电影", Year: 2023, MediaType: "movie"}, nil, nil, ".mkv", "电影"},
		{Match{ID: 7, Title: "示例电影", Year: 0, MediaType: "movie"}, nil, nil, ".mkv", "电影"},
		{Match{ID: 7, Title: "A/B: C?", Year: 0, MediaType: "movie"}, nil, nil, ".mkv", "电影"},
		{Match{ID: 9, Title: "嵌套分类", Year: 2025, MediaType: "tv"}, &s2, &e3, ".zh.srt", "电视剧/国产剧"},
		{Match{ID: 9, Title: "无分类", Year: 2025, MediaType: "movie"}, nil, nil, ".mkv", ""},
		{Match{ID: 9, Title: "  多  空格  ", Year: 2025, MediaType: "tv"}, &s2, &e3, ".MKV", "电视剧"},
	}
	for _, tc := range cases {
		want := DefaultNamer{}.Relpath(tc.m, tc.season, tc.ep, tc.ext, tc.subdir)
		for _, tmpl := range []NamingTemplates{{}, DefaultNamingTemplates()} {
			got := TemplateNamer{Templates: tmpl}.Relpath(tc.m, tc.season, tc.ep, tc.ext, tc.subdir)
			if got != want {
				t.Errorf("templates %+v match %+v: got %q want %q", tmpl, tc.m, got, want)
			}
		}
		p := PreviewNaming(NamingTemplates{}, tc.m, tc.season, tc.ep, tc.ext, tc.subdir)
		if !p.Valid || !p.Equivalent || p.Relpath != want {
			t.Errorf("preview %+v: %+v want rel %q", tc.m, p, want)
		}
		if !strings.HasSuffix(p.StrmRelpath, ".strm") {
			t.Errorf("strm relpath %q", p.StrmRelpath)
		}
	}
}

func TestTemplateNamerCustomAndConditional(t *testing.T) {
	s1, e5 := 1, 5
	m := Match{ID: 101, Title: "示例剧", Year: 2024, MediaType: "tv"}
	tmpl := NamingTemplates{
		Folder: "{title} [{year}] {tmdb_tag}",
		Season: "S{season2}",
		TVFile: "{title} - {season_episode}{ext}",
	}
	got := TemplateNamer{Templates: tmpl}.Relpath(m, &s1, &e5, ".mkv", "国产剧")
	want := "国产剧/示例剧 [2024] {tmdb-101}/S01/示例剧 - S01E05.mkv"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// Conditional segment drops out cleanly when year is unknown.
	m.Year = 0
	tmpl.Folder = "{title}{?year: ({year})} {tmdb_tag}"
	got = TemplateNamer{Templates: tmpl}.Relpath(m, &s1, &e5, ".mkv", "国产剧")
	if !strings.Contains(got, "示例剧 {tmdb-101}") || strings.Contains(got, "()") {
		t.Fatalf("conditional year: %q", got)
	}
	// Escaped braces are literal.
	tmpl.Folder = "{{{title}}} {tmdb_tag}"
	got = TemplateNamer{Templates: tmpl}.Relpath(m, &s1, &e5, ".mkv", "国产剧")
	if !strings.Contains(got, "{示例剧} {tmdb-101}") {
		t.Fatalf("escaped braces: %q", got)
	}
}

func TestValidateNamingTemplates(t *testing.T) {
	bad := []struct {
		name string
		tmpl NamingTemplates
		want string
	}{
		{"unknown var", NamingTemplates{Folder: "{title} {bogus} {tmdb_tag}"}, "未知变量"},
		{"unclosed", NamingTemplates{Folder: "{title {tmdb_tag}"}, "语法无效"},
		{"folder without tmdb", NamingTemplates{Folder: "{title} ({year})"}, "tmdb_tag"},
		{"tv file without episode", NamingTemplates{TVFile: "{title}{ext}"}, "集号"},
		{"file without ext", NamingTemplates{MovieFile: "{title} ({year})"}, "{ext}"},
		{"season without season var", NamingTemplates{Season: "Season"}, "{season}"},
		{"episode var in movie", NamingTemplates{MovieFile: "{title} {episode}{ext}"}, "不能使用"},
		{"season var in folder", NamingTemplates{Folder: "{title} S{season} {tmdb_tag}"}, "不能使用"},
		{"separator", NamingTemplates{Folder: "{title}/{year} {tmdb_tag}"}, "分隔符"},
		{"illegal literal", NamingTemplates{Folder: "{title}: {tmdb_tag}"}, "非法字符"},
		{"conditional unknown guard", NamingTemplates{Folder: "{title}{?bogus: x} {tmdb_tag}"}, "未知变量"},
	}
	for _, tc := range bad {
		errs := ValidateNamingTemplates(tc.tmpl)
		joined := strings.Join(errs, ";")
		if !strings.Contains(joined, tc.want) {
			t.Errorf("%s: errs %v, want substring %q", tc.name, errs, tc.want)
		}
	}
	if errs := ValidateNamingTemplates(NamingTemplates{}); len(errs) != 0 {
		t.Errorf("empty (all defaults) must validate: %v", errs)
	}
	if errs := ValidateNamingTemplates(DefaultNamingTemplates()); len(errs) != 0 {
		t.Errorf("defaults must validate: %v", errs)
	}
	// Every registry variable is accepted in its scope.
	for _, v := range NamingVariables {
		var tmpl NamingTemplates
		switch v.Scope {
		case "tv":
			tmpl.Season = "Season {season} {" + v.Name + "}"
		case "tv_file":
			tmpl.TVFile = "{title} {" + v.Name + "}{ext}"
		case "file":
			tmpl.MovieFile = "{title} {" + v.Name + "}"
			if v.Name != "ext" {
				tmpl.MovieFile += "{ext}"
			}
		default:
			tmpl.Folder = "{title} {" + v.Name + "} {tmdb_tag}"
		}
		if errs := ValidateNamingTemplates(tmpl); len(errs) != 0 {
			t.Errorf("variable %s in scope %s rejected: %v", v.Name, v.Scope, errs)
		}
	}
}

// An invalid set must never render into a real plan: execution
// falls back to the default scheme (validation errors surface at
// preview/save time instead).
func TestTemplateNamerInvalidFallsBackToDefault(t *testing.T) {
	s1, e1 := 1, 1
	m := Match{ID: 1, Title: "示例", Year: 2024, MediaType: "tv"}
	bad := NamingTemplates{Folder: "{bogus}", TVFile: "no-ext"}
	got := TemplateNamer{Templates: bad}.Relpath(m, &s1, &e1, ".mkv", "电视剧")
	want := DefaultNamer{}.Relpath(m, &s1, &e1, ".mkv", "电视剧")
	if got != want {
		t.Fatalf("got %q want default %q", got, want)
	}
	p := PreviewNaming(bad, m, &s1, &e1, ".mkv", "电视剧")
	if p.Valid || len(p.Errors) == 0 {
		t.Fatalf("preview must report invalid: %+v", p)
	}
}
