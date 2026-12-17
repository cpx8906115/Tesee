package web

import "testing"

func TestMergeLogRows(t *testing.T) {
	rows := []recordRow{
		{ID: 3, Kind: "job", Title: "qb-archive", Status: "failed", Detail: "qB 网络失败"},
		{ID: 2, Kind: "job", Title: "qb-archive", Status: "failed", Detail: "qB 网络失败"},
		{ID: 1, Kind: "scan", Title: "库 1", Status: "done", Detail: "发现 10"},
	}
	out := mergeLogRows(rows, 100)
	if len(out) != 2 || out[0].ID != 3 || out[0].Detail != "qB 网络失败 （×2）" {
		t.Fatalf("merge = %+v", out)
	}
	if got := mergeLogRows(rows, 1); len(got) != 1 {
		t.Fatalf("limit = %d", len(got))
	}
}
