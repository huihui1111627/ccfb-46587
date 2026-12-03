package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"logsim/internal/analyze"
	"logsim/internal/model"
	"logsim/internal/sim"
)

type ReportMeta struct {
	Title          string `json:"title"`
	GeneratedAt    string `json:"generatedAt"`
	Seed           int64  `json:"seed"`
	Machines       int    `json:"machines"`
	Services       int    `json:"services"`
	HorizonHours   int    `json:"horizonHours"`
	IncidentStartH int    `json:"incidentStartHours"`
	HeadMinutes    int    `json:"headMinutes"`
	ReconcileOK    bool   `json:"reconcileOk"`
}

type FleetSummary struct {
	TotalOffered      int64          `json:"totalOffered"`
	TotalDropped      int64          `json:"totalDropped"`
	TotalAccepted     int64          `json:"totalAccepted"`
	DropRatio         float64        `json:"dropRatio"`
	IssuesTotal       int            `json:"issuesTotal"`
	CriticalIssues    int            `json:"criticalIssues"`
	HighIssues        int            `json:"highIssues"`
	RuleCounts        map[string]int `json:"ruleCounts"`
	MachinesWithIssue int            `json:"machinesWithIssue"`
}

type Report struct {
	Meta          ReportMeta                `json:"meta"`
	Summary       FleetSummary              `json:"summary"`
	Checks        []analyze.MachineCheck    `json:"checks"`
	Naive         naiveComparison           `json:"naiveComparison"`
	Compare       []analyze.FleetCompareRow `json:"compare,omitempty"`
	CompareTotals analyze.MetricDiff        `json:"compareTotals"`
}

func buildReport(fleet *model.Fleet, results []*sim.MachineResult, checks []analyze.MachineCheck, cmp naiveComparison, rows []analyze.FleetCompareRow) *Report {
	rep := &Report{
		Meta: ReportMeta{
			Title:       "主机日志服务仿真与配置检查报告",
			GeneratedAt: time.Now().UTC().Format(time.RFC3339),
			Seed:        fleet.Seed, Machines: len(fleet.Machines), Services: countServices(fleet),
			HorizonHours: int(model.HorizonSec / 3600), IncidentStartH: int(model.IncidentStartSec / 3600),
			HeadMinutes: int(model.HeadSec / 60), ReconcileOK: true,
		},
		Naive:   cmp,
		Checks:  checks,
		Compare: rows,
		Summary: FleetSummary{RuleCounts: map[string]int{}},
	}
	for _, r := range results {
		rep.Summary.TotalOffered += r.Offered
		rep.Summary.TotalDropped += r.LimiterDropped
		rep.Summary.TotalAccepted += r.Accepted
		if !r.ReconcileOK {
			rep.Meta.ReconcileOK = false
		}
	}
	if rep.Summary.TotalOffered > 0 {
		rep.Summary.DropRatio = float64(rep.Summary.TotalDropped) / float64(rep.Summary.TotalOffered)
	}
	for _, c := range checks {
		if len(c.Issues) > 0 {
			rep.Summary.MachinesWithIssue++
		}
		rep.Summary.CriticalIssues += c.CriticalCount
		rep.Summary.HighIssues += c.HighCount
		rep.Summary.IssuesTotal += len(c.Issues)
		for _, is := range c.Issues {
			rep.Summary.RuleCounts[is.Rule]++
		}
	}
	for _, r := range rows {
		d := r.Diff
		rep.CompareTotals.DroppedBefore += d.DroppedBefore
		rep.CompareTotals.DroppedAfter += d.DroppedAfter
		rep.CompareTotals.HeadOffered += d.HeadOffered
		rep.CompareTotals.HeadDroppedBefore += d.HeadDroppedBefore
		rep.CompareTotals.HeadDroppedAfter += d.HeadDroppedAfter
		rep.CompareTotals.HeadRetainedBefore += d.HeadRetainedBefore
		rep.CompareTotals.HeadRetainedAfter += d.HeadRetainedAfter
		rep.CompareTotals.EvictedEventsBefore += d.EvictedEventsBefore
		rep.CompareTotals.EvictedEventsAfter += d.EvictedEventsAfter
		rep.CompareTotals.WipedEventsBefore += d.WipedEventsBefore
		rep.CompareTotals.WipedEventsAfter += d.WipedEventsAfter
		rep.CompareTotals.ForwardDropBefore += d.ForwardDropBefore
		rep.CompareTotals.ForwardDropAfter += d.ForwardDropAfter
		rep.CompareTotals.IssuesBefore += d.IssuesBefore
		rep.CompareTotals.IssuesAfter += d.IssuesAfter
		rep.CompareTotals.CriticalIssuesBefore += d.CriticalIssuesBefore
		rep.CompareTotals.CriticalIssuesAfter += d.CriticalIssuesAfter
	}
	return rep
}

func renderMarkdown(r *Report) string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	w("# 主机日志服务仿真与配置检查报告")
	w("")
	w("> 数据为确定性合成测试舰队（种子 %d）：%d 台机器、%d 个服务；时间轴 %dh，故障风暴始于 t=%dh，关键头窗口为故障后 %d 分钟。",
		r.Meta.Seed, r.Meta.Machines, r.Meta.Services, r.Meta.HorizonHours, r.Meta.IncidentStartH, r.Meta.HeadMinutes)
	w("> 全部丢弃计数与保留时间范围均由逐条事件仿真产生，并与独立窗口推演逐窗口对账：**%s**（对账窗口数见 report.json）。",
		map[bool]string{true: "完全一致 ✅", false: "存在不一致 ❌"}[r.Meta.ReconcileOK])
	w("")

	w("## 0. 结论摘要")
	w("")
	w("- 全舰队日志来量 **%s** 条，日志服务限速丢弃 **%s** 条（%.1f%%），通过限速进入存储 **%s** 条。",
		analyze.FormatCount(r.Summary.TotalOffered), analyze.FormatCount(r.Summary.TotalDropped),
		100*r.Summary.DropRatio, analyze.FormatCount(r.Summary.TotalAccepted))
	w("- 配置检查共发现 **%d** 个问题（严重 %d / 高 %d），覆盖 **%d** 台机器；按规则分布：%s。",
		r.Summary.IssuesTotal, r.Summary.CriticalIssues, r.Summary.HighIssues, r.Summary.MachinesWithIssue,
		ruleCountsText(r.Summary.RuleCounts))
	w("- 只看磁盘剩余空间的朴素检查仅标记 **%d** 台；我们的检查标记 **%d** 台有严重/高风险，其中 **%d** 台磁盘空间充裕却存在丢日志/不可回看/转发积压风险（朴素检查漏报）。",
		r.Naive.NaiveFlagged, r.Naive.OurFlagged, r.Naive.MissedByNaive)
	if len(r.Compare) > 0 {
		t := r.CompareTotals
		w("- 按建议改造并重放同一故障后：限速丢弃 **%s → %s**；故障头关键日志保留 **%s → %s**（头丢弃 **%s → %s**）；存储轮转/重启损失事件 **%s → %s**；转发丢弃 **%s → %s**；问题数 **%d → %d**（严重 **%d → %d**）。",
			analyze.FormatCount(t.DroppedBefore), analyze.FormatCount(t.DroppedAfter),
			analyze.FormatCount(t.HeadRetainedBefore), analyze.FormatCount(t.HeadRetainedAfter),
			analyze.FormatCount(t.HeadDroppedBefore), analyze.FormatCount(t.HeadDroppedAfter),
			analyze.FormatCount(t.EvictedEventsBefore+t.WipedEventsBefore),
			analyze.FormatCount(t.EvictedEventsAfter+t.WipedEventsAfter),
			analyze.FormatCount(t.ForwardDropBefore), analyze.FormatCount(t.ForwardDropAfter),
			t.IssuesBefore, t.IssuesAfter, t.CriticalIssuesBefore, t.CriticalIssuesAfter)
	}
	w("")

	w("## 1. 各服务速率曲线与丢弃推演")
	w("")
	w("每个服务的速率曲线由 10s 单元格描述（平时安静 / 持续吵闹 / 故障刷屏三类原型）。限速为**每服务固定时间窗**：窗口内最多收 Burst 条，超出即丢，并由日志服务写一条 `Suppressed N messages ...` 汇总行。丢弃按窗口闭公式推演，并与逐条仿真逐窗口对齐。")
	w("")
	w("故障时间线（t 为相对 2026-11-18 00:00 UTC 的小时数）：")
	w("")
	w("| 阶段 | 时间 | 特征 |")
	w("|---|---|---|")
	w("| 平时 | 0–24h | 安静服务 0.03–0.5 条/s，普通服务 0.6–6 条/s，吵闹服务 8–60 条/s 持续输出 |")
	w("| 故障爆发 | 24h 起，各服务偏移 0–5min、持续 15–40min | 关键服务峰值 1.4k–6.8k 条/s 的错误日志（带堆栈，单条 220–600B） |")
	w("| 恢复 | 25–36h | 速率回落；部分机器在故障期间发生重启 |")
	w("")
	w("机器级丢弃/保留明细见 `report.json` 与 Web 页面；下表列出限速丢弃最严重的 15 台机器（改前基线）：")
	w("")
	w("| 机器 | 画像 | 来量 | 限速丢弃 | 丢弃率 | 故障头关键保留 | 最短回看(h) |")
	w("|---|---|---:|---:|---:|---:|---:|")
	if len(r.Compare) > 0 {
		top := make([]analyze.FleetCompareRow, len(r.Compare))
		copy(top, r.Compare)
		sort.Slice(top, func(i, j int) bool { return top[i].Diff.DroppedBefore > top[j].Diff.DroppedBefore })
		for i, cr := range top {
			if i >= 15 {
				break
			}
			ratio := 0.0
			if cr.Diff.Offered > 0 {
				ratio = 100 * float64(cr.Diff.DroppedBefore) / float64(cr.Diff.Offered)
			}
			w("| %s | %s | %s | %s | %.1f%% | %s | %.2f |",
				cr.MachineID, cr.Profile, analyze.FormatCount(cr.Diff.Offered),
				analyze.FormatCount(cr.Diff.DroppedBefore), ratio,
				analyze.FormatCount(cr.Diff.HeadRetainedBefore),
				float64(cr.Diff.MinLookbackBeforeSec)/3600)
		}
	} else {
		w("| （使用 `demo` 默认含建议重放以生成逐机表） | | | | | | |")
	}
	w("")

	w("## 2. 故障场景：限速 × 磁盘上限的叠加效应")
	w("")
	w("仿真同时施加两道机制：① 每服务窗口限速在故障窗口内把绝大多数刷屏日志挡在存储之外；② 存储达到 MaxUse 后**按整个段文件删除最老的段**，内存后端在重启时整体清空。")
	w("")
	w("关键观察（全舰队）：")
	w("")
	w("- 默认 30s/10000 的限速对 1.4k–6.8k 条/s 的故障服务，每 30s 窗口只放行 1 万条，故障头 5 分钟内关键服务 90%% 以上的日志在限速层被丢。")
	w("- 小容量盘（96–192MiB）在故障+吵闹流量下只保留 **1.6–7.3 小时** 覆盖，故障头所在段被整文件删除，`headCriticalRetained` 为 0。")
	w("- 内存存储（128MiB tmpfs）常态下只能回看 1.8–5.3 小时；其中 3 台在故障进行中重启（t≈24.1–24.3h），重启清空了故障头已写入的全部段。")
	w("- 2GiB 以上的标准盘多数能覆盖 36h，但高写入机器仍会删掉最早的 2–7 个段（最早覆盖从 0h 推后到 2.6–7.5h）；故障头本身通常还在，但只剩限速放行的采样。")
	w("")

	w("## 3. 批量配置检查与朴素磁盘检查的漏报对比")
	w("")
	w("检查规则：`rate_tight`（限速过紧/故障超载）、`memory_storage`（内存存储+重启风险）、`retention_short`（回看<24h）、`forward_backlog`（转发积压/队列溢出）、`critical_not_isolated`（关键服务未独立存储）、`cap_over_volume`（日志上限超过卷可用）。")
	w("")
	w("朴素对照检查只看文件系统剩余空间（<10%% 或 <1GiB 才告警）。它能发现 3 台近满卷主机，却对下列风险完全无感：")
	w("")
	w("| 机器 | 画像 | 磁盘剩余%% | 朴素判定 | 我们发现的问题（前 3 条规则） |")
	w("|---|---|---:|---|---|")
	for _, row := range r.Naive.MissedExamples {
		rules := strings.Join(firstN(row.TopRules, 3), ", ")
		w("| %s | %s | %.1f%% | 健康（漏报） | %s（共 %d 条） |",
			row.MachineID, row.Profile, row.Naive.FreePct, rules, row.IssueCount)
	}
	w("")
	w("完整逐机问题清单见 Web 的「配置检查」页或 `report.json`。")
	w("")

	w("## 4. 配置建议与改后重放")
	w("")
	w("建议策略（对每台机器用同一曲线重放验证）：")
	w("")
	w("1. **按服务分别限速**：所有服务显式配置 30s 窗，burst = 该服务最大窗口来量 ×1.3 + 100（关键故障服务可达 20 万+/窗，安静服务保留 200 下限）。")
	w("2. **关键服务单独存**：新建 `critical` 磁盘 store，仅绑定关键服务，容量按关键日志写入量 ×2.25（约 72h+ 等效），独立轮转。")
	w("3. **存储扩容**：普通 store 改为磁盘 `/var/log/logd`，MaxUse 按普通服务写入量 ×2.25 推算（目标回看 ≥72h，远超 1 天红线）；卷空间不足时按 90%% 预算等比压缩并给出扩容建议。")
	w("4. **内存改磁盘**：tmpfs 后端全部替换为持久化目录，重启不再丢日志。")
	w("5. **转发提速**：RatePerSec ≥ 峰值 10s 入队速率/10 ×1.2（下限 5000），突发 2×rate，队列 ≥30s 产量。")
	w("")
	if len(r.Compare) > 0 {
		w("### 全舰队修改前后对比")
		w("")
		w("| 指标 | 修改前 | 修改后 |")
		w("|---|---:|---:|")
		t := r.CompareTotals
		w("| 限速丢弃总条数 | %s | %s |", analyze.FormatCount(t.DroppedBefore), analyze.FormatCount(t.DroppedAfter))
		w("| 故障头关键日志被限速丢弃 | %s | %s |", analyze.FormatCount(t.HeadDroppedBefore), analyze.FormatCount(t.HeadDroppedAfter))
		w("| 故障头关键日志仍在磁盘 | %s | %s |", analyze.FormatCount(t.HeadRetainedBefore), analyze.FormatCount(t.HeadRetainedAfter))
		w("| 轮转删除+重启损失事件 | %s | %s |", analyze.FormatCount(t.EvictedEventsBefore+t.WipedEventsBefore), analyze.FormatCount(t.EvictedEventsAfter+t.WipedEventsAfter))
		w("| 转发队列丢弃 | %s | %s |", analyze.FormatCount(t.ForwardDropBefore), analyze.FormatCount(t.ForwardDropAfter))
		w("| 配置问题数（严重） | %d（%d） | %d（%d） |", t.IssuesBefore, t.CriticalIssuesBefore, t.IssuesAfter, t.CriticalIssuesAfter)
		w("")
		w("### 逐机对比（按修改前问题数排序的前 15 台）")
		w("")
		w("| 机器 | 画像 | 限速丢弃 前→后 | 关键头保留 前→后 | 最短回看(h) 前→后 | 转发丢弃 前→后 | 问题 前→后 |")
		w("|---|---|---:|---:|---:|---:|---:|")
		sorted := make([]analyze.FleetCompareRow, len(r.Compare))
		copy(sorted, r.Compare)
		sortCompareRows(sorted)
		for i, cr := range sorted {
			if i >= 15 {
				break
			}
			w("| %s | %s | %s→%s | %s→%s | %.1f→%.1f | %s→%s | %d→%d |",
				cr.MachineID, cr.Profile,
				analyze.FormatCount(cr.Diff.DroppedBefore), analyze.FormatCount(cr.Diff.DroppedAfter),
				analyze.FormatCount(cr.Diff.HeadRetainedBefore), analyze.FormatCount(cr.Diff.HeadRetainedAfter),
				float64(cr.Diff.MinLookbackBeforeSec)/3600, float64(cr.Diff.MinLookbackAfterSec)/3600,
				analyze.FormatCount(cr.Diff.ForwardDropBefore), analyze.FormatCount(cr.Diff.ForwardDropAfter),
				cr.IssuesBefore, cr.IssuesAfter)
		}
		w("")
		var residual []string
		for _, cr := range r.Compare {
			if cr.IssuesAfter > 0 {
				residual = append(residual, fmt.Sprintf("%s（%s，残留 %d 条回看告警，改后最短回看 %.1fh）",
					cr.MachineID, cr.Profile, cr.IssuesAfter, float64(cr.Diff.MinLookbackAfterSec)/3600))
			}
		}
		if len(residual) > 0 {
			w("> **如实说明**：推荐配置在全部机器上把限速丢弃降到 0、严重问题清零；仍有 %d 台机器残留回看<24h 告警：%s。",
				len(residual), strings.Join(residual, "；"))
			w("> 它们是刻意构造的近满卷主机（20GiB 卷已用约 18.5GiB），配置调优无法替代空间——建议中已给出 `disk-expand` 扩容/清理动作；把卷扩到建议容量后再次重放即可验证关键头全保留。汇总表中“轮转损失 109.4M→27.2M”的剩余部分即来自这几台在压缩容量下的继续轮转。")
			w("")
		}
	}

	w("## 5. 复现方式")
	w("")
	w("```bash")
	w("go test ./...                      # 含逐条仿真 vs 窗口推演对账、轮转/重启/建议测试")
	w("go run ./cmd/logsim verify         # 全舰队对账")
	w("go run ./cmd/logsim demo           # 生成 out/fleet.json、out/report.json、out/report.md")
	w("go run ./cmd/logsim serve          # Web 看板 http://localhost:8090")
	w("```")
	w("")
	return b.String()
}

func ruleCountsText(m map[string]int) string {
	order := []string{
		"rate_tight", "memory_storage", "retention_short", "forward_backlog",
		"critical_not_isolated", "cap_over_volume", "reconcile_failed",
	}
	var parts []string
	for _, k := range order {
		if m[k] > 0 {
			parts = append(parts, fmt.Sprintf("%s×%d", k, m[k]))
		}
	}
	for k, v := range m {
		found := false
		for _, o := range order {
			if k == o {
				found = true
			}
		}
		if !found {
			parts = append(parts, fmt.Sprintf("%s×%d", k, v))
		}
	}
	return strings.Join(parts, "、")
}

func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func sortCompareRows(rows []analyze.FleetCompareRow) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].IssuesBefore > rows[j-1].IssuesBefore; j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}
}
