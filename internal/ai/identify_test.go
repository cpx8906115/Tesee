package ai

import "testing"

func TestParseIdentifyResult(t *testing.T) {
	res, err := parseIdentifyResult(
		"<think>Stalker 是潜行者</think>\n```json\n" +
			`{"tmdb_id":1398,"media_type":"Movie","confidence":0.95,"search_titles":[],"reason":"英文名对应中文译名"}` +
			"\n```")
	if err != nil {
		t.Fatal(err)
	}
	if res.TMDBID != 1398 || res.MediaType != "movie" || res.Confidence != 0.95 {
		t.Fatalf("res = %+v", res)
	}
	res, err = parseIdentifyResult(
		`{"tmdb_id":0,"confidence":1.7,"search_titles":["a","b","c","d"],"reason":"x"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Confidence != 1 || len(res.SearchTitles) != 3 {
		t.Fatalf("clamp/cap failed: %+v", res)
	}
	if _, err := parseIdentifyResult("我不确定"); err == nil {
		t.Fatal("non-JSON should error")
	}
}
