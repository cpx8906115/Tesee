package radar

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestParseChannelImport(t *testing.T) {
	items, mode, skipped, err := parseChannelImport([]byte(
		`["@chan_a", {"channel":"https://t.me/chan_b","label":"乙","enabled":0}, "bad name!", "chan_a"]`))
	if err != nil || mode != "merge" {
		t.Fatalf("array import: mode=%s err=%v", mode, err)
	}
	if len(items) != 2 || items[0].Name != "chan_a" || !items[0].Enabled ||
		items[1].Name != "chan_b" || items[1].Label != "乙" || items[1].Enabled {
		t.Fatalf("items=%+v", items)
	}
	if len(skipped) != 2 {
		t.Fatalf("skipped=%v, want invalid+duplicate", skipped)
	}
	items, mode, _, err = parseChannelImport([]byte(
		`{"mode":"replace","channels":[{"name":"only_chan"}]}`))
	if err != nil || mode != "replace" || len(items) != 1 {
		t.Fatalf("object import: items=%+v mode=%s err=%v", items, mode, err)
	}
	if _, _, _, err := parseChannelImport([]byte(`{"mode":"wipe","channels":[]}`)); err == nil {
		t.Fatal("bad mode must error")
	}
	if _, _, _, err := parseChannelImport([]byte(`not json`)); err == nil {
		t.Fatal("bad json must error")
	}
}

func TestImportChannelsMergeReplace(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Options{Settings: settings})
	if err := settings.Set(ctx, KeyChannels,
		`[{"name":"chan_a","label":"旧","enabled":true}]`); err != nil {
		t.Fatal(err)
	}
	items, mode, _, err := parseChannelImport([]byte(
		`[{"name":"chan_a","label":"新"},{"name":"chan_b"}]`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.ImportChannels(ctx, items, mode)
	if err != nil || res.Added != 1 || res.Updated != 1 {
		t.Fatalf("merge: %+v err=%v", res, err)
	}
	channels := svc.Channels(ctx)
	if len(channels) != 2 || channels[0].Label != "新" {
		t.Fatalf("merged channels=%+v", channels)
	}
	items, mode, _, _ = parseChannelImport([]byte(
		`{"mode":"replace","channels":["only_chan"]}`))
	res, err = svc.ImportChannels(ctx, items, mode)
	if err != nil || res.Added != 1 {
		t.Fatalf("replace: %+v err=%v", res, err)
	}
	if channels = svc.Channels(ctx); len(channels) != 1 ||
		channels[0].Name != "only_chan" {
		t.Fatalf("replaced channels=%+v", channels)
	}
}
