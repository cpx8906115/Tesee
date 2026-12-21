package migrate

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/cpx8906115/Tesee/internal/backup"
	"github.com/cpx8906115/Tesee/internal/config"
	"github.com/cpx8906115/Tesee/internal/store"
)

// RunCLI implements `tesea import-tesee`:
//
//	tesea import-tesee --source /path/mymedia.db [--source-key secret.key]
//	                   [--json]                      # preview (default)
//	tesea import-tesee --source ... --execute --confirm
//
// Preview never writes. Execute needs both flags so a bare or
// half-typed invocation cannot write. The source database and key
// are opened read-only; write-path gates are not imported.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("import-tesee", flag.ContinueOnError)
	fs.SetOutput(stderr)
	source := fs.String("source", "", "Tesee mymedia.db 路径（只读）")
	sourceKey := fs.String("source-key", "", "Tesee secret.key 路径（默认取源库同目录）")
	execute := fs.Bool("execute", false, "执行导入（默认仅预览）")
	confirm := fs.Bool("confirm", false, "确认执行（与 --execute 同时给出才写入）")
	allowMissing := fs.Bool("allow-missing-secrets", false,
		"允许跳过无法解密的 secret 继续执行")
	asJSON := fs.Bool("json", false, "以 JSON 输出报告")
	onlyPeople := fs.Bool("only-people-media", false,
		"只导入人物/人物关系/媒体流/外挂字幕（切换后补导，不覆盖条目与设置）")
	onlyExtra := fs.Bool("only-extra", false,
		"只导入订阅规则/字幕补全记录/PT 下载台账（切换后补导，不覆盖现数据）")
	onlyArchiveTasks := fs.Bool("only-archive-tasks", false,
		"只导入归档 watch 任务（切换后补导，任务默认禁用，不覆盖现数据）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *source == "" {
		fmt.Fprintln(stderr, "import-tesee: --source 必填")
		fs.Usage()
		return 2
	}
	if *execute && !*confirm {
		fmt.Fprintln(stderr,
			"import-tesee: --execute 需同时给出 --confirm 才写入；先不带 --execute 看预览")
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, "import-tesee:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	dbCtx, dbCancel := context.WithTimeout(ctx, 10*time.Minute)
	st, err := store.OpenWithHook(dbCtx, cfg.DatabaseURL, cfg.DBMaxConns,
		backup.PermanentBackupHook(cfg.DataDir, "", nil))
	dbCancel()
	if err != nil {
		fmt.Fprintln(stderr, "import-tesee: store:", err)
		return 1
	}
	defer st.Close()
	settings, err := store.NewSettings(st, cfg.SecretKeyB64, cfg.SecretKeyPath())
	if err != nil {
		fmt.Fprintln(stderr, "import-tesee: settings:", err)
		return 1
	}
	im := &Importer{Store: st, Settings: settings}
	opts := Options{
		SourcePath: *source, SourceKeyPath: *sourceKey,
		AllowMissingSecrets: *allowMissing, OnlyPeopleMedia: *onlyPeople,
		OnlyExtra: *onlyExtra, OnlyArchiveTasks: *onlyArchiveTasks,
	}
	var rep *Report
	if *execute {
		rep, err = im.Execute(ctx, opts, *confirm)
	} else {
		rep, err = im.Preview(ctx, opts)
	}
	if rep != nil {
		printReport(stdout, rep, *asJSON)
	}
	if err != nil {
		fmt.Fprintln(stderr, "import-tesee:", err)
		return 1
	}
	return 0
}

func printReport(w io.Writer, rep *Report, asJSON bool) {
	if asJSON {
		out, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(w, string(out))
		return
	}
	mode := "执行"
	if rep.DryRun {
		mode = "预览（未写入）"
	}
	fmt.Fprintf(w, "Tesee 导入%s：%s（WAL 已合并 %d 帧）\n", mode, rep.Source, rep.WALFrames)
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "源表\t目标表\t源行数\t新增\t合并\t覆盖\t跳过")
	for _, t := range rep.Tables {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\n",
			t.Source, t.Target, t.SourceRows, t.Insert, t.Merge, t.Overwrite, t.Skip)
	}
	fmt.Fprintf(tw, "合计\t\t%d\t%d\t%d\t%d\t%d\n",
		rep.Totals.SourceRows, rep.Totals.Insert, rep.Totals.Merge,
		rep.Totals.Overwrite, rep.Totals.Skip)
	tw.Flush()
	fmt.Fprintf(w, "secret 解密成功 %d，失败 %d\n", rep.SecretsOK, rep.SecretsFailed)
	for _, s := range rep.SkippedTables {
		fmt.Fprintf(w, "未导入表 %s（%d 行）：%s\n", s.Table, s.Rows, s.Reason)
	}
	for _, warn := range rep.Warnings {
		fmt.Fprintln(w, "警告：", warn)
	}
	if rep.DryRun {
		fmt.Fprintln(w, "确认无误后加 --execute --confirm 执行。")
	}
}
