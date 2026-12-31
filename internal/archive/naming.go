package archive

// Template naming (P0 B1): a user-editable alternative to
// DefaultNamer, split into the four path components the default
// scheme actually varies:
//
//	folder:  {title}{?year: ({year})} {tmdb_tag}
//	season:  Season {season}                        (tv only)
//	tv file: {title}.{season_episode}{ext}
//	movie:   {title}{?year:({year})}{ext}
//
// Those defaults render byte-identically to DefaultNamer (pinned
// by TestTemplateNamerDefaultEquivalence), so switching a task to
// templates without editing them changes nothing on disk.
//
// Syntax: {var} substitutes a registered variable (see
// NamingVariables); {?var:literal} renders literal (which may
// itself contain {var}s) only when var is non-empty/non-zero —
// that is how the optional year segment stays optional instead of
// leaving "()" behind. {{ and }} are literal braces. There is no
// expression language on purpose: a template that cannot be
// validated statically must never reach a cloud rename.
//
// Persistence (schema v55): archive_tasks.naming_templates
// JSONB, '{}' = default naming. The task CRUD validates +
// normalizes (Normalized) and diffs/audits it like every other
// task field; archiveexec.loadTasks fills
// Task.NamingTemplates and planner() honours it. Templates do
// not ride in category_rules (a rule array the planner parses
// strictly) nor in settings keyed by task id (new tasks have
// no id until saved, deleted tasks would orphan keys, and the
// settings surface would expose per-task config outside the
// task's own audit/diff gate).

import (
	"fmt"
	"strconv"
	"strings"
)

// NamingTemplates is one task's naming template set. An empty
// field means "use the default for that component", so a caller
// can override just the file name and keep the default folder.
type NamingTemplates struct {
	Folder    string `json:"folder,omitempty"`
	Season    string `json:"season,omitempty"`
	TVFile    string `json:"tv_file,omitempty"`
	MovieFile string `json:"movie_file,omitempty"`
}

// IsZero reports whether no component is overridden (the task
// then plans exactly like DefaultNamer).
func (t NamingTemplates) IsZero() bool {
	return strings.TrimSpace(t.Folder) == "" &&
		strings.TrimSpace(t.Season) == "" &&
		strings.TrimSpace(t.TVFile) == "" &&
		strings.TrimSpace(t.MovieFile) == ""
}

// Normalized trims each component and drops components equal
// to the default, so the stored form is minimal: an all-default
// set normalizes to the zero value ('{}' in the DB) and a form
// re-saving the defaults verbatim is not a phantom diff.
func (t NamingTemplates) Normalized() NamingTemplates {
	d := DefaultNamingTemplates()
	keep := func(v, def string) string {
		v = strings.TrimSpace(v)
		if v == def {
			return ""
		}
		return v
	}
	return NamingTemplates{
		Folder:    keep(t.Folder, d.Folder),
		Season:    keep(t.Season, d.Season),
		TVFile:    keep(t.TVFile, d.TVFile),
		MovieFile: keep(t.MovieFile, d.MovieFile),
	}
}

// WithDefaults fills empty components from DefaultNamingTemplates.
func (t NamingTemplates) WithDefaults() NamingTemplates {
	d := DefaultNamingTemplates()
	if strings.TrimSpace(t.Folder) == "" {
		t.Folder = d.Folder
	}
	if strings.TrimSpace(t.Season) == "" {
		t.Season = d.Season
	}
	if strings.TrimSpace(t.TVFile) == "" {
		t.TVFile = d.TVFile
	}
	if strings.TrimSpace(t.MovieFile) == "" {
		t.MovieFile = d.MovieFile
	}
	return t
}

// DefaultNamingTemplates renders identically to DefaultNamer.
func DefaultNamingTemplates() NamingTemplates {
	return NamingTemplates{
		Folder:    "{title}{?year: ({year})} {tmdb_tag}",
		Season:    "Season {season}",
		TVFile:    "{title}.{season_episode}{ext}",
		MovieFile: "{title}{?year:({year})}{ext}",
	}
}

// NamingVariable is one registered template variable. Scope says
// which components may use it: "all", "tv" (season/tv_file) or
// "file" (tv_file/movie_file). The registry is the single source
// for validation, the preview API and the form's variable
// buttons, so the three cannot drift.
type NamingVariable struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Example string `json:"example"`
	Scope   string `json:"scope"`
}

// NamingVariables is the variable registry, in display order.
var NamingVariables = []NamingVariable{
	{Name: "title", Label: "标题", Example: "示例剧", Scope: "all"},
	{Name: "year", Label: "年份", Example: "2024", Scope: "all"},
	{Name: "year_paren", Label: "年份（带括号）", Example: "(2024)", Scope: "all"},
	{Name: "tmdb_id", Label: "TMDB 编号", Example: "42", Scope: "all"},
	{Name: "tmdb_tag", Label: "TMDB 标记", Example: "{tmdb-42}", Scope: "all"},
	{Name: "media_type", Label: "类型", Example: "tv", Scope: "all"},
	{Name: "season", Label: "季号", Example: "2", Scope: "tv"},
	{Name: "season2", Label: "季号（两位）", Example: "02", Scope: "tv"},
	{Name: "episode", Label: "集号", Example: "3", Scope: "tv_file"},
	{Name: "episode2", Label: "集号（两位）", Example: "03", Scope: "tv_file"},
	{Name: "season_episode", Label: "季集标记", Example: "S02E03", Scope: "tv_file"},
	{Name: "ext", Label: "扩展名", Example: ".mkv", Scope: "file"},
}

func namingVariable(name string) (NamingVariable, bool) {
	for _, v := range NamingVariables {
		if v.Name == name {
			return v, true
		}
	}
	return NamingVariable{}, false
}

// namingValues builds the substitution map for one plan. Title is
// cleaned exactly like DefaultNamer; year 0 renders empty (and
// {?year:...} segments drop out); nil season/episode default to
// 1 for TV, matching DefaultNamer.
func namingValues(m Match, season, episode *int, ext string) map[string]string {
	ext = strings.ToLower(strings.TrimSpace(ext))
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	s, e := 1, 1
	if season != nil {
		s = *season
	}
	if episode != nil {
		e = *episode
	}
	year, yearParen := "", ""
	if m.Year != 0 {
		year = strconv.Itoa(m.Year)
		yearParen = fmt.Sprintf("(%d)", m.Year)
	}
	return map[string]string{
		"title":          CleanTitle(m.Title),
		"year":           year,
		"year_paren":     yearParen,
		"tmdb_id":        strconv.FormatInt(m.ID, 10),
		"tmdb_tag":       fmt.Sprintf("{tmdb-%d}", m.ID),
		"media_type":     m.MediaType,
		"season":         strconv.Itoa(s),
		"season2":        fmt.Sprintf("%02d", s),
		"episode":        strconv.Itoa(e),
		"episode2":       fmt.Sprintf("%02d", e),
		"season_episode": fmt.Sprintf("S%02dE%02d", s, e),
		"ext":            ext,
	}
}

// renderNamingTemplate substitutes vars into one component
// template. Callers validate first; an unknown variable renders
// empty rather than leaking "{bogus}" into a real path.
func renderNamingTemplate(tmpl string, vars map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(tmpl); {
		c := tmpl[i]
		if c != '{' && c != '}' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 < len(tmpl) && tmpl[i+1] == c {
			b.WriteByte(c) // {{ or }} escape
			i += 2
			continue
		}
		if c == '}' {
			// Unmatched close brace: validation rejects it;
			// render nothing rather than a stray brace.
			i++
			continue
		}
		end := namingTokenEnd(tmpl, i)
		if end < 0 {
			break // unclosed; validation rejects, render prefix
		}
		inner := tmpl[i+1 : end]
		if strings.HasPrefix(inner, "?") {
			name, literal, ok := strings.Cut(inner[1:], ":")
			if ok && vars[strings.TrimSpace(name)] != "" &&
				vars[strings.TrimSpace(name)] != "0" {
				b.WriteString(renderNamingTemplate(literal, vars))
			}
		} else {
			b.WriteString(vars[strings.TrimSpace(inner)])
		}
		i = end + 1
	}
	return b.String()
}

// namingTokenEnd returns the index of the '}' closing the token
// opened at start, honouring one level of nested {var} inside a
// {?var:...} conditional. -1 when unclosed.
func namingTokenEnd(tmpl string, start int) int {
	depth := 0
	for i := start; i < len(tmpl); i++ {
		switch tmpl[i] {
		case '{':
			if i+1 < len(tmpl) && tmpl[i+1] == '{' {
				i++
				continue
			}
			depth++
		case '}':
			if i+1 < len(tmpl) && tmpl[i+1] == '}' && depth == 1 {
				// Could be an escaped }} inside a conditional
				// literal or the close followed by a literal }.
				// Treat the first } as the close: templates
				// needing a literal } right after a token can
				// write } } with a separator. (Validation and
				// rendering share this rule, so they agree.)
				return i
			}
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// namingTokens lists the variable names a template references,
// including conditional guards and variables inside conditional
// literals. ok=false on malformed syntax.
func namingTokens(tmpl string) (names []string, ok bool) {
	for i := 0; i < len(tmpl); {
		c := tmpl[i]
		if c == '{' || c == '}' {
			if i+1 < len(tmpl) && tmpl[i+1] == c {
				i += 2
				continue
			}
			if c == '}' {
				return names, false
			}
			end := namingTokenEnd(tmpl, i)
			if end < 0 {
				return names, false
			}
			inner := tmpl[i+1 : end]
			if strings.HasPrefix(inner, "?") {
				name, literal, hasColon := strings.Cut(inner[1:], ":")
				if !hasColon {
					return names, false
				}
				names = append(names, strings.TrimSpace(name))
				innerNames, innerOK := namingTokens(literal)
				if !innerOK {
					return names, false
				}
				names = append(names, innerNames...)
			} else {
				name := strings.TrimSpace(inner)
				if name == "" || strings.ContainsAny(name, " \t:?") {
					return names, false
				}
				names = append(names, name)
			}
			i = end + 1
			continue
		}
		i++
	}
	return names, true
}

func namingHasVar(names []string, wants ...string) bool {
	for _, n := range names {
		for _, w := range wants {
			if n == w {
				return true
			}
		}
	}
	return false
}

// ValidateNamingTemplates statically checks a template set and
// returns every problem found (empty = valid). Rules beyond
// syntax exist because these strings become cloud paths:
//
//   - folder must carry {tmdb_tag} or {tmdb_id}: the scrape
//     identity hint lives in the folder name; dropping it
//     re-creates the same-name mis-scrape class the identity
//     work eliminated.
//   - tv_file must carry an episode variable, or every episode
//     of a season collides onto one name (skipped_conflict).
//   - file templates must end with {ext} (subtitle sidecars
//     reuse the namer with a compound ext like .zh.srt).
//   - season/episode variables are rejected where they have no
//     meaning (movie_file, folder, season-dir episode vars), so
//     a template cannot silently render S01E01 for a movie.
//   - no path separators, "..", or path-illegal characters in
//     literals: one template is one path component. The
//     category subdir (which may nest) comes from category
//     rules, not from the folder template.
func ValidateNamingTemplates(t NamingTemplates) []string {
	t = t.WithDefaults()
	var errs []string
	check := func(label, tmpl, scope string) []string {
		if len([]rune(tmpl)) > 200 {
			errs = append(errs, label+"模板过长（最多 200 字）")
		}
		if strings.ContainsAny(tmpl, "/\\") {
			errs = append(errs, label+"模板不能包含路径分隔符（一个模板只是一层目录/文件名）")
		}
		names, ok := namingTokens(tmpl)
		if !ok {
			errs = append(errs, label+"模板语法无效（检查 {变量} 与 {?变量:…} 是否闭合）")
			return names
		}
		for _, n := range names {
			v, known := namingVariable(n)
			if !known {
				errs = append(errs, fmt.Sprintf("%s模板含未知变量 {%s}", label, n))
				continue
			}
			if !namingScopeAllows(v.Scope, scope) {
				errs = append(errs, fmt.Sprintf("%s模板不能使用变量 {%s}（%s）", label, n, v.Label))
			}
		}
		// Illegal literal characters (outside tokens): render
		// with empty vars and inspect what remains, minus the
		// braces of conditional syntax already consumed.
		literal := renderNamingTemplate(tmpl, map[string]string{})
		if illegalChars.MatchString(literal) {
			errs = append(errs, label+"模板含路径非法字符（: * ? \" < > | 等）")
		}
		if strings.Trim(literal, " .") == "" && len(names) == 0 {
			errs = append(errs, label+"模板不能为空")
		}
		return names
	}
	folder := check("目录", t.Folder, "folder")
	if !namingHasVar(folder, "tmdb_tag", "tmdb_id") {
		errs = append(errs, "目录模板必须包含 {tmdb_tag} 或 {tmdb_id}（刮削身份标记，缺了会重名误配）")
	}
	season := check("季目录", t.Season, "season")
	if !namingHasVar(season, "season", "season2") {
		errs = append(errs, "季目录模板必须包含 {season} 或 {season2}（否则各季撞目录）")
	}
	tvFile := check("剧集文件", t.TVFile, "tv_file")
	if !namingHasVar(tvFile, "episode", "episode2", "season_episode") {
		errs = append(errs, "剧集文件模板必须包含集号变量 {episode}/{episode2}/{season_episode}（否则各集撞名）")
	}
	if !strings.HasSuffix(strings.TrimSpace(t.TVFile), "{ext}") {
		errs = append(errs, "剧集文件模板必须以 {ext} 结尾")
	}
	check("电影文件", t.MovieFile, "movie_file")
	if !strings.HasSuffix(strings.TrimSpace(t.MovieFile), "{ext}") {
		errs = append(errs, "电影文件模板必须以 {ext} 结尾")
	}
	return errs
}

// namingScopeAllows maps a variable's registry scope onto the
// component being validated.
func namingScopeAllows(varScope, component string) bool {
	switch varScope {
	case "all":
		return true
	case "tv":
		return component == "season" || component == "tv_file"
	case "tv_file":
		return component == "tv_file"
	case "file":
		return component == "tv_file" || component == "movie_file"
	}
	return false
}

// TemplateNamer is the Namer backed by NamingTemplates. An
// invalid set falls back to DefaultNamer per plan rather than
// rendering a broken path into a cloud rename: validation is
// surfaced at save/preview time, execution stays safe.
type TemplateNamer struct {
	Templates NamingTemplates
}

func (n TemplateNamer) Relpath(m Match, season, episode *int, ext, subdir string) string {
	if errs := ValidateNamingTemplates(n.Templates); len(errs) > 0 {
		return DefaultNamer{}.Relpath(m, season, episode, ext, subdir)
	}
	t := n.Templates.WithDefaults()
	vars := namingValues(m, season, episode, ext)
	parts := []string{}
	if sd := strings.Trim(strings.TrimSpace(subdir), "/"); sd != "" {
		parts = append(parts, sd)
	}
	folder := cleanNamingComponent(renderNamingTemplate(t.Folder, vars))
	parts = append(parts, folder)
	if m.MediaType == "tv" {
		parts = append(parts,
			cleanNamingComponent(renderNamingTemplate(t.Season, vars)),
			cleanNamingComponent(renderNamingTemplate(t.TVFile, vars)))
	} else {
		parts = append(parts,
			cleanNamingComponent(renderNamingTemplate(t.MovieFile, vars)))
	}
	return strings.Join(parts, "/")
}

// cleanNamingComponent collapses whitespace left by empty
// variables and trims trailing dots/spaces (Windows-hostile and
// scanner-hostile), mirroring CleanTitle's hygiene without
// eating intentional separators inside the name.
func cleanNamingComponent(s string) string {
	s = multiSpace.ReplaceAllString(s, " ")
	s = strings.Trim(s, " ")
	s = strings.TrimRight(s, " .")
	if s == "" {
		return "未命名"
	}
	return s
}

// NamingPreview is the rendered result for one sample match,
// shared by the preview API and tests.
type NamingPreview struct {
	Relpath     string   `json:"relpath"`
	StrmRelpath string   `json:"strm_relpath"`
	DefaultRel  string   `json:"default_relpath"`
	Equivalent  bool     `json:"equivalent_to_default"`
	Valid       bool     `json:"valid"`
	Errors      []string `json:"errors"`
}

// PreviewNaming renders templates against a sample match and
// reports validity plus whether the result equals the default
// scheme for that sample. Pure: no I/O, no persistence.
func PreviewNaming(t NamingTemplates, m Match, season, episode *int, ext, subdir string) NamingPreview {
	errs := ValidateNamingTemplates(t)
	rel := TemplateNamer{Templates: t}.Relpath(m, season, episode, ext, subdir)
	def := DefaultNamer{}.Relpath(m, season, episode, ext, subdir)
	if errs == nil {
		errs = []string{}
	}
	return NamingPreview{
		Relpath:     rel,
		StrmRelpath: StrmRelpath(rel),
		DefaultRel:  def,
		Equivalent:  rel == def,
		Valid:       len(errs) == 0,
		Errors:      errs,
	}
}
