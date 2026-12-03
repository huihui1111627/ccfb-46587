// Command logsim is a host log-service simulation and configuration audit
// tool. It generates a deterministic synthetic fleet, runs an event-by-event
// pipeline simulation, audits machine configurations, compares against a
// disk-space-only check, replays recommended configurations, and serves a web
// dashboard.
//
// Usage:
//
//	logsim demo [-out out]   # run the whole analysis and write report files
//	logsim check             # print configuration findings for the fleet
//	logsim verify            # run the line-vs-deduction reconciliation fleet-wide
//	logsim serve [-addr :8090]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"logsim/internal/analyze"
	"logsim/internal/model"
	"logsim/internal/scenario"
	"logsim/internal/sim"
	"logsim/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "demo":
		err = cmdDemo(os.Args[2:])
	case "check":
		err = cmdCheck(os.Args[2:])
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "gen":
		err = cmdGen(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `logsim — host log service simulation & config audit

commands:
  demo   generate fleet, simulate, audit, recommend+replay, write out/ report
  check  run configuration checks and print the issue list
  verify run line-engine vs window-deduction reconciliation for the fleet
  gen    write the generated fleet definition (fleet.json)
  serve  start the web dashboard (default :8090)

flags for demo/gen:  -out <dir>   output directory (default ./out)
flags for serve:     -addr <addr> listen address (default :8090)
`)
}

func cmdGen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ContinueOnError)
	out := fs.String("out", "out", "output directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	fleet := scenario.GenerateFleet()
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	path := filepath.Join(*out, "fleet.json")
	data, _ := json.MarshalIndent(fleet, "", "  ")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s (%d machines, %d services)\n", path, len(fleet.Machines), countServices(fleet))
	return nil
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	fleet := scenario.GenerateFleet()
	results := sim.RunFleet(fleet)
	bad := 0
	totalWindows := 0
	for _, r := range results {
		totalWindows += r.ReconcileWindows
		if !r.ReconcileOK {
			bad++
			fmt.Printf("MISMATCH %s: %+v\n", r.MachineID, r.ReconcileMismatches[:min3(len(r.ReconcileMismatches))])
		}
	}
	fmt.Printf("reconciliation: %d machines, %d limiter windows checked, %d mismatching machines\n",
		len(results), totalWindows, bad)
	if bad > 0 {
		return fmt.Errorf("reconciliation failed on %d machines", bad)
	}
	fmt.Println("OK: 逐条事件仿真与窗口推演在所有服务、所有窗口上计数完全一致")
	return nil
}

func cmdCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	fleet := scenario.GenerateFleet()
	results := sim.RunFleet(fleet)
	checks := runChecks(fleet, results)
	printIssueTable(checks)
	return nil
}

func cmdDemo(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	out := fs.String("out", "out", "output directory")
	noCompare := fs.Bool("no-compare", false, "skip recommendation replay")
	if err := fs.Parse(args); err != nil {
		return err
	}

	fmt.Println("[1/4] 生成测试舰队（确定性种子）...")
	fleet := scenario.GenerateFleet()
	fmt.Printf("      %d 台机器 / %d 个服务 / 时间轴 %dh，故障起点 t=%dh，关键头窗口 %dmin\n",
		len(fleet.Machines), countServices(fleet), model.HorizonSec/3600,
		model.IncidentStartSec/3600, model.HeadSec/60)

	fmt.Println("[2/4] 逐条事件仿真（限速→存储段→轮转删除→转发）...")
	results := sim.RunFleet(fleet)
	var totOff, totDrop, totAcc int64
	reconcileBad := 0
	for _, r := range results {
		totOff += r.Offered
		totDrop += r.LimiterDropped
		totAcc += r.Accepted
		if !r.ReconcileOK {
			reconcileBad++
		}
	}
	fmt.Printf("      总日志来量 %s 条，限速丢弃 %s 条 (%.1f%%)，通过 %s 条；对账异常机器 %d\n",
		analyze.FormatCount(totOff), analyze.FormatCount(totDrop), 100*float64(totDrop)/float64(totOff),
		analyze.FormatCount(totAcc), reconcileBad)

	fmt.Println("[3/4] 配置检查 + 朴素磁盘剩余对照...")
	checks := runChecks(fleet, results)
	naiveCmp := buildNaiveComparison(checks)
	printIssueTable(checks)
	fmt.Printf("      我们的检查标记 %d 台（critical/high）；只看磁盘剩余的朴素检查标记 %d 台；朴素检查漏掉 %d 台\n",
		naiveCmp.OurFlagged, naiveCmp.NaiveFlagged, naiveCmp.MissedByNaive)

	fmt.Println("[4/4] 生成配置建议并用同一故障曲线重放...")
	var rows []analyze.FleetCompareRow
	if !*noCompare {
		rows = analyze.FleetCompare(fleet, results)
		printCompareSummary(rows)
	}

	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(*out, "fleet.json"), fleet); err != nil {
		return err
	}
	report := buildReport(fleet, results, checks, naiveCmp, rows)
	if err := writeJSON(filepath.Join(*out, "report.json"), report); err != nil {
		return err
	}
	md := renderMarkdown(report)
	if err := os.WriteFile(filepath.Join(*out, "report.md"), []byte(md), 0o644); err != nil {
		return err
	}
	fmt.Printf("\n已写出:\n  %s\n  %s\n  %s\n",
		filepath.Join(*out, "fleet.json"), filepath.Join(*out, "report.json"), filepath.Join(*out, "report.md"))
	fmt.Println("运行 `go run ./cmd/logsim serve` 查看 Web 页面。")
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", ":8090", "listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	fleet := scenario.GenerateFleet()
	results := sim.RunFleet(fleet)
	checks := runChecks(fleet, results)
	srv := web.NewServer(fleet, results, checks)
	fmt.Printf("logsim dashboard: http://localhost%s\n", *addr)
	return srv.ListenAndServe(*addr)
}

// ---- shared helpers --------------------------------------------------------

func countServices(fleet *model.Fleet) int {
	n := 0
	for _, m := range fleet.Machines {
		n += len(m.Services)
	}
	return n
}

func runChecks(fleet *model.Fleet, results []*sim.MachineResult) []analyze.MachineCheck {
	checks := make([]analyze.MachineCheck, len(fleet.Machines))
	for i, ms := range fleet.Machines {
		checks[i] = analyze.CheckMachine(ms, results[i])
	}
	return checks
}

type naiveRow struct {
	MachineID   string               `json:"machineId"`
	MachineName string               `json:"machineName"`
	Profile     string               `json:"profile"`
	Naive       analyze.NaiveVerdict `json:"naive"`
	OurRisk     bool                 `json:"ourRisk"`
	IssueCount  int                  `json:"issueCount"`
	TopRules    []string             `json:"topRules"`
}

type naiveComparison struct {
	Rows          []naiveRow `json:"rows"`
	NaiveFlagged  int        `json:"naiveFlagged"`
	OurFlagged    int        `json:"ourFlagged"`
	MissedByNaive int        `json:"missedByNaive"`
	// MissedExamples are machines the naive check calls healthy but we find
	// critical/high risks on.
	MissedExamples []naiveRow `json:"missedExamples"`
}

func buildNaiveComparison(checks []analyze.MachineCheck) naiveComparison {
	cmp := naiveComparison{}
	for _, c := range checks {
		row := naiveRow{
			MachineID: c.MachineID, MachineName: c.MachineName, Profile: c.Profile,
			Naive: c.Naive, OurRisk: c.OurRisk, IssueCount: len(c.Issues),
		}
		seen := map[string]bool{}
		for _, is := range c.Issues {
			if !seen[is.Rule] {
				seen[is.Rule] = true
				row.TopRules = append(row.TopRules, is.Rule)
			}
		}
		sort.Strings(row.TopRules)
		cmp.Rows = append(cmp.Rows, row)
		if c.Naive.Flagged {
			cmp.NaiveFlagged++
		}
		if c.OurRisk {
			cmp.OurFlagged++
		}
		if c.OurRisk && !c.Naive.Flagged {
			cmp.MissedByNaive++
			cmp.MissedExamples = append(cmp.MissedExamples, row)
		}
	}
	sort.Slice(cmp.MissedExamples, func(i, j int) bool {
		return cmp.MissedExamples[i].IssueCount > cmp.MissedExamples[j].IssueCount
	})
	if len(cmp.MissedExamples) > 12 {
		cmp.MissedExamples = cmp.MissedExamples[:12]
	}
	return cmp
}

func printIssueTable(checks []analyze.MachineCheck) {
	var rows []analyze.Issue
	for _, c := range checks {
		rows = append(rows, c.Issues...)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		sevRank := map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3}
		if sevRank[rows[i].Severity] != sevRank[rows[j].Severity] {
			return sevRank[rows[i].Severity] < sevRank[rows[j].Severity]
		}
		return rows[i].MachineID < rows[j].MachineID
	})
	fmt.Printf("\n%-4s %-9s %-13s %-22s %s\n", "machine", "severity", "rule", "target", "title")
	fmt.Println(strings.Repeat("-", 110))
	for _, is := range rows {
		target := is.Service
		if target == "" {
			target = is.StoreID
		}
		title := is.Title
		if len([]rune(title)) > 46 {
			title = string([]rune(title)[:46]) + "…"
		}
		fmt.Printf("%-8s %-9s %-19s %-22s %s\n", is.MachineID, is.Severity, is.Rule, truncate(target, 22), title)
	}
	fmt.Printf("\n共 %d 条问题\n", len(rows))
}

func printCompareSummary(rows []analyze.FleetCompareRow) {
	var d analyze.MetricDiff
	for _, r := range rows {
		d.DroppedBefore += r.Diff.DroppedBefore
		d.DroppedAfter += r.Diff.DroppedAfter
		d.HeadRetainedBefore += r.Diff.HeadRetainedBefore
		d.HeadRetainedAfter += r.Diff.HeadRetainedAfter
		d.HeadDroppedBefore += r.Diff.HeadDroppedBefore
		d.HeadDroppedAfter += r.Diff.HeadDroppedAfter
		d.ForwardDropBefore += r.Diff.ForwardDropBefore
		d.ForwardDropAfter += r.Diff.ForwardDropAfter
		d.IssuesBefore += r.IssuesBefore
		d.IssuesAfter += r.IssuesAfter
		d.CriticalIssuesBefore += r.CriticalBefore
		d.CriticalIssuesAfter += r.CriticalAfter
	}
	fmt.Printf("      全舰队修改前→修改后：限速丢弃 %s→%s；故障头关键日志保留 %s→%s（头丢弃 %s→%s）；转发丢弃 %s→%s；问题 %d→%d（严重 %d→%d）\n",
		analyze.FormatCount(d.DroppedBefore), analyze.FormatCount(d.DroppedAfter),
		analyze.FormatCount(d.HeadRetainedBefore), analyze.FormatCount(d.HeadRetainedAfter),
		analyze.FormatCount(d.HeadDroppedBefore), analyze.FormatCount(d.HeadDroppedAfter),
		analyze.FormatCount(d.ForwardDropBefore), analyze.FormatCount(d.ForwardDropAfter),
		d.IssuesBefore, d.IssuesAfter, d.CriticalIssuesBefore, d.CriticalIssuesAfter)
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func min3(n int) int {
	if n < 3 {
		return n
	}
	return 3
}
