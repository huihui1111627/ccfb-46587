// Package analyze turns simulation results into configuration findings,
// a naive disk-space-only comparison, and concrete remediation plans whose
// effect is verified by re-running the same scenario with the new config.
package analyze

import (
	"fmt"
	"sort"
	"strings"

	"logsim/internal/model"
	"logsim/internal/scenario"
	"logsim/internal/sim"
)

// Severity levels.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
)

// Rule identifiers.
const (
	RuleRateTight      = "rate_tight"
	RuleMemoryStorage  = "memory_storage"
	RuleRetentionShort = "retention_short"
	RuleForwardBacklog = "forward_backlog"
	RuleCriticalShared = "critical_not_isolated"
	RuleCapOverVolume  = "cap_over_volume"
	RuleReconcile      = "reconcile_failed"
)

// Issue is one configuration/risk finding on one machine.
type Issue struct {
	ID          string         `json:"id"`
	Rule        string         `json:"rule"`
	Severity    string         `json:"severity"`
	MachineID   string         `json:"machineId"`
	MachineName string         `json:"machineName"`
	Profile     string         `json:"profile"`
	Service     string         `json:"service,omitempty"`
	StoreID     string         `json:"storeId,omitempty"`
	Title       string         `json:"title"`
	Detail      string         `json:"detail"`
	Evidence    map[string]any `json:"evidence,omitempty"`
	FixHint     string         `json:"fixHint"`
}

// NaiveVerdict is the strawman check that only looks at remaining disk space.
type NaiveVerdict struct {
	Flagged          bool    `json:"flagged"`
	Reason           string  `json:"reason,omitempty"`
	VolumeBytes      int64   `json:"volumeBytes"`
	OtherUsedBytes   int64   `json:"otherUsedBytes"`
	LogUsedDiskBytes int64   `json:"logUsedDiskBytes"`
	FreeBytes        int64   `json:"freeBytes"`
	FreePct          float64 `json:"freePct"`
}

// MachineCheck bundles findings + naive verdict for one host.
type MachineCheck struct {
	MachineID     string       `json:"machineId"`
	MachineName   string       `json:"machineName"`
	Profile       string       `json:"profile"`
	Issues        []Issue      `json:"issues"`
	CriticalCount int          `json:"criticalCount"`
	HighCount     int          `json:"highCount"`
	MediumCount   int          `json:"mediumCount"`
	LowCount      int          `json:"lowCount"`
	Naive         NaiveVerdict `json:"naive"`
	OurRisk       bool         `json:"ourRisk"` // has critical/high issue
}

// CheckMachine runs every rule against one machine's scenario+result.
func CheckMachine(ms model.MachineScenario, res *sim.MachineResult) MachineCheck {
	cfg := ms.Machine
	mc := MachineCheck{MachineID: cfg.ID, MachineName: cfg.Hostname, Profile: cfg.Profile, Naive: NaiveDiskCheck(cfg, res)}
	add := func(is Issue) {
		if is.ID == "" {
			is.ID = fmt.Sprintf("%s:%s:%s:%s", cfg.ID, is.Rule, is.Service, is.StoreID)
		}
		is.MachineID = cfg.ID
		is.MachineName = cfg.Hostname
		is.Profile = cfg.Profile
		mc.Issues = append(mc.Issues, is)
		switch is.Severity {
		case SeverityCritical:
			mc.CriticalCount++
		case SeverityHigh:
			mc.HighCount++
		case SeverityMedium:
			mc.MediumCount++
		case SeverityLow:
			mc.LowCount++
		}
	}

	if !res.ReconcileOK {
		add(Issue{
			Rule: RuleReconcile, Severity: SeverityCritical,
			Title:   "仿真对账失败：逐条仿真与窗口推演不一致",
			Detail:  fmt.Sprintf("有 %d 个窗口的计数对不上，仿真结果不可信。", len(res.ReconcileMismatches)),
			FixHint: "检查限速窗口对齐与曲线单元格。",
		})
	}

	checkRateLimits(ms, res, add)
	checkStorage(cfg, res, add)
	checkForward(cfg, res, add)
	checkCriticalIsolation(ms, res, add)
	checkVolumeFit(cfg, res, add)

	mc.OurRisk = mc.CriticalCount > 0 || mc.HighCount > 0
	sortIssues(mc.Issues)
	return mc
}

func sortIssues(issues []Issue) {
	rank := map[string]int{SeverityCritical: 0, SeverityHigh: 1, SeverityMedium: 2, SeverityLow: 3}
	sort.SliceStable(issues, func(i, j int) bool {
		if rank[issues[i].Severity] != rank[issues[j].Severity] {
			return rank[issues[i].Severity] < rank[issues[j].Severity]
		}
		return issues[i].Rule < issues[j].Rule
	})
}

// NaiveDiskCheck implements the comparison baseline: alert only when the
// filesystem has little free space. It has no visibility into rate drops,
// volatile storage, retention churn or forward backlog.
func NaiveDiskCheck(cfg model.MachineConfig, res *sim.MachineResult) NaiveVerdict {
	var logUsed int64
	for _, st := range res.StoreResults {
		if st.Config.Backend == "disk" {
			logUsed += st.RetainedBytes
		}
	}
	free := cfg.VolumeBytes - cfg.OtherUsedBytes - logUsed
	if free < 0 {
		free = 0
	}
	pct := 0.0
	if cfg.VolumeBytes > 0 {
		pct = 100 * float64(free) / float64(cfg.VolumeBytes)
	}
	v := NaiveVerdict{
		VolumeBytes:      cfg.VolumeBytes,
		OtherUsedBytes:   cfg.OtherUsedBytes,
		LogUsedDiskBytes: logUsed,
		FreeBytes:        free,
		FreePct:          pct,
	}
	if pct < 10 {
		v.Flagged = true
		v.Reason = fmt.Sprintf("磁盘剩余 %.1f%%（%s）低于 10%%", pct, FormatBytes(free))
	} else if free < 1<<30 {
		v.Flagged = true
		v.Reason = fmt.Sprintf("磁盘剩余 %s 小于 1GiB", FormatBytes(free))
	}
	return v
}

func checkRateLimits(ms model.MachineScenario, res *sim.MachineResult, add func(Issue)) {
	for i, sp := range ms.Services {
		sr := res.ServiceResults[i]
		if sr.Dropped == 0 {
			continue
		}
		ratio := 0.0
		if sr.Offered > 0 {
			ratio = float64(sr.Dropped) / float64(sr.Offered)
		}
		rule := sr.Limit
		sustainable := float64(rule.Burst) / float64(rule.IntervalSec)
		cells := scenario.BuildCells(sp)
		maxWin := MaxWindowOffered(cells, int64(rule.IntervalSec))
		peakPerSec := float64(MaxCellOffered(cells)) / float64(model.CellSec)

		kind := "storm-overload"
		title := fmt.Sprintf("服务 %s 的日志被限速丢弃 %s 条（%.1f%%）", sp.Name, FormatCount(sr.Dropped), 100*ratio)
		detail := fmt.Sprintf("限速规则 %d 秒窗 / %d 条（可持续 %.0f 条/秒）；该服务实际峰值约 %.0f 条/秒、最大限速窗来量 %s 条。",
			rule.IntervalSec, rule.Burst, sustainable, peakPerSec, FormatCount(maxWin))
		if sustainable < peakPerSec*0.5 && ratio >= 0.05 {
			kind = "tight-config"
			title = fmt.Sprintf("限速过紧：%s 仅允许 %.0f 条/秒，而实际峰值 %.0f 条/秒", sp.Name, sustainable, peakPerSec)
			detail = fmt.Sprintf("配置 %d 秒窗最多 %d 条，远低于该服务的正常/故障输出曲线；36h 内丢弃 %s 条（占来量 %.1f%%），其中故障头 5 分钟丢弃 %s 条。",
				rule.IntervalSec, rule.Burst, FormatCount(sr.Dropped), 100*ratio, FormatCount(sr.HeadDropped))
		} else if sp.Critical && sr.HeadDropped > 0 {
			title = fmt.Sprintf("关键服务 %s 在故障头几分钟被限速丢弃 %s 条", sp.Name, FormatCount(sr.HeadDropped))
			detail = fmt.Sprintf("默认/当前 %d 秒窗 %d 条的上限挡不住故障刷屏：故障头 5 分钟来量 %s 条、丢弃 %s 条，仅 %s 条通过限速。",
				rule.IntervalSec, rule.Burst, FormatCount(sr.HeadOffered), FormatCount(sr.HeadDropped),
				FormatCount(sr.HeadOffered-sr.HeadDropped))
		}

		sev := SeverityMedium
		switch {
		case sp.Critical && sr.HeadDropped > 0:
			sev = SeverityCritical
		case kind == "tight-config" && ratio >= 0.5:
			sev = SeverityHigh
		case ratio >= 0.1 || sr.Dropped >= 1_000_000:
			sev = SeverityHigh
		case ratio >= 0.01 || sr.Dropped >= 10_000:
			sev = SeverityMedium
		}

		add(Issue{
			Rule: RuleRateTight, Severity: sev, Service: sp.Name,
			Title: title, Detail: detail,
			Evidence: map[string]any{
				"kind": kind, "intervalSec": rule.IntervalSec, "burst": rule.Burst,
				"sustainablePerSec": round1(sustainable), "peakPerSec": round1(peakPerSec),
				"maxWindowOffered": maxWin, "offered": sr.Offered, "dropped": sr.Dropped,
				"accepted": sr.Accepted, "dropRatio": round4(ratio),
				"headOffered": sr.HeadOffered, "headDropped": sr.HeadDropped,
				"critical": sp.Critical,
			},
			FixHint: fmt.Sprintf("为 %s 单独配置限速：窗口 30s、burst 按其最大窗口来量 ×1.3（约 %d 条/窗），不要沿用全机统一的小 burst。",
				sp.Name, int64(float64(maxWin)*1.3)+300),
		})
	}
}

func checkStorage(cfg model.MachineConfig, res *sim.MachineResult, add func(Issue)) {
	for _, st := range res.StoreResults {
		sc := st.Config
		if sc.IsMemory() {
			rebootEvents := st.WipedEvents
			add(Issue{
				Rule: RuleMemoryStorage, Severity: SeverityCritical, StoreID: sc.ID,
				Title: fmt.Sprintf("日志存储 %s 放在内存（%s），重启即丢", sc.ID, sc.Path),
				Detail: fmt.Sprintf("该存储上限 %s、段文件 %s；仿真中内存段被轮转删除 %s 条事件，重启清空 %s 条事件（%s）。当前磁盘上最早日志仅能回看 %.2f 小时。",
					FormatBytes(sc.MaxUseBytes), FormatBytes(sc.SegmentMaxBytes),
					FormatCount(st.EvictedEvents), FormatCount(rebootEvents), FormatBytes(st.WipedBytes),
					float64(st.LookbackSec)/3600),
				Evidence: map[string]any{
					"backend": "memory", "path": sc.Path, "maxUseBytes": sc.MaxUseBytes,
					"lookbackSec": st.LookbackSec, "wipedEvents": st.WipedEvents, "wipedBytes": st.WipedBytes,
					"evictedEvents": st.EvictedEvents,
				},
				FixHint: "把日志后端改为磁盘目录（如 /var/log/logd）并按保留时长设置 MaxUse；内存 tmpfs 只能做易失缓存。",
			})
			// Memory stores with short coverage also trigger retention below.
		}

		if st.LookbackSec < int64(24*3600) {
			sev := SeverityHigh
			if st.LookbackSec < 6*3600 {
				sev = SeverityCritical
			}
			reason := "容量上限太小，整文件轮转把最老的段删掉了"
			if sc.IsMemory() {
				reason = "内存上限 + 重启清空共同导致覆盖时间很短"
			}
			add(Issue{
				Rule: RuleRetentionShort, Severity: sev, StoreID: sc.ID,
				Title: fmt.Sprintf("存储 %s 只能回看 %.1f 小时，达不到 1 天", sc.ID, float64(st.LookbackSec)/3600),
				Detail: fmt.Sprintf("%s。上限 %s，当前保留 %s；36h 内整文件删除了 %d 个段、%s 条事件（%s）。故障发生在 t=24h，关键头几分钟所在段已不在保留集合内。",
					reason, FormatBytes(sc.MaxUseBytes), FormatBytes(st.RetainedBytes),
					len(st.RemovedSegments), FormatCount(st.EvictedEvents+st.WipedEvents),
					FormatBytes(st.EvictedBytes+st.WipedBytes)),
				Evidence: map[string]any{
					"backend": sc.Backend, "maxUseBytes": sc.MaxUseBytes,
					"lookbackSec": st.LookbackSec, "lookbackHours": round2(float64(st.LookbackSec) / 3600),
					"retainedBytes": st.RetainedBytes, "removedSegments": len(st.RemovedSegments),
					"evictedEvents": st.EvictedEvents, "wipedEvents": st.WipedEvents,
					"headCriticalRetained": st.HeadCriticalRetained,
				},
				FixHint: "按实测写入速率 × 目标保留时长（建议通用 ≥72h、关键服务 ≥7d）调大 MaxUse，并让关键服务使用独立存储。",
			})
		}

		if st.OverCapBytes > 0 {
			add(Issue{
				Rule: RuleCapOverVolume, Severity: SeverityLow, StoreID: sc.ID,
				Title:    fmt.Sprintf("存储 %s 的活动段已超过 MaxUse %s", sc.ID, FormatBytes(st.OverCapBytes)),
				Detail:   "段文件大小上限与容量上限配置不匹配，删除最老段后仍超上限。",
				Evidence: map[string]any{"overCapBytes": st.OverCapBytes},
				FixHint:  "保证 MaxUse 至少是 SegmentMaxBytes 的 8 倍以上。",
			})
		}
	}
}

func checkForward(cfg model.MachineConfig, res *sim.MachineResult, add func(Issue)) {
	f := res.Forward
	if !cfg.Forward.Enabled {
		return
	}
	sev := ""
	title := ""
	detail := ""
	switch {
	case f.QueueDropped > 0:
		sev = SeverityHigh
		title = fmt.Sprintf("转发限速导致队列溢出，丢弃 %s 条", FormatCount(f.QueueDropped))
		detail = fmt.Sprintf("转发限速 %d 条/秒（突发 %d）、队列上限 %s 条；故障期入队峰值 %d 条/10s，队列最高堆积 %s 条、最老日志延迟 %d 秒，期间 %s 条因队列满被丢，重启另丢 %s 条。",
			cfg.Forward.RatePerSec, cfg.Forward.BurstEvents, FormatCount(cfg.Forward.QueueMaxEvents),
			f.PeakCellIn, FormatCount(f.MaxQueue), f.MaxLagSec, FormatCount(f.QueueDropped), FormatCount(f.RebootLost))
	case f.MaxLagSec > 60 || f.MaxQueue > 50_000:
		sev = SeverityMedium
		title = fmt.Sprintf("转发链路积压：最大延迟 %ds、队列峰值 %s", f.MaxLagSec, FormatCount(f.MaxQueue))
		detail = fmt.Sprintf("转发限速 %d 条/秒；仿真中队列最高 %s 条、最老日志延迟 %d 秒，故障高峰期采集侧会看到明显滞后。",
			cfg.Forward.RatePerSec, FormatCount(f.MaxQueue), f.MaxLagSec)
	case f.MaxLagSec > 20:
		sev = SeverityLow
		title = fmt.Sprintf("转发有轻微积压（最大延迟 %ds）", f.MaxLagSec)
		detail = fmt.Sprintf("当前限速 %d 条/秒基本够用，但余量不大。", cfg.Forward.RatePerSec)
	}
	if sev != "" {
		add(Issue{
			Rule: RuleForwardBacklog, Severity: sev,
			Title: title, Detail: detail,
			Evidence: map[string]any{
				"ratePerSec": cfg.Forward.RatePerSec, "burstEvents": cfg.Forward.BurstEvents,
				"queueMaxEvents": cfg.Forward.QueueMaxEvents, "maxQueue": f.MaxQueue,
				"maxLagSec": f.MaxLagSec, "queueDropped": f.QueueDropped,
				"rebootLost": f.RebootLost, "peakCellIn": f.PeakCellIn,
				"endQueue": f.EndQueue,
			},
			FixHint: "把转发限速提到不低于峰值入队速率的 1.2 倍，并把队列缓冲放到 ≥30 秒产量；必要时为关键日志走独立采集通道。",
		})
	}
}

func checkCriticalIsolation(ms model.MachineScenario, res *sim.MachineResult, add func(Issue)) {
	var crit []string
	for _, sp := range ms.Services {
		if sp.Critical {
			crit = append(crit, sp.Name)
		}
	}
	if len(crit) == 0 {
		return
	}
	// A dedicated critical store is a disk store whose explicit service list
	// contains at least one critical service and is not the catch-all default.
	dedicated := false
	for _, sc := range ms.Machine.Stores {
		if sc.Default || sc.IsMemory() {
			continue
		}
		for _, name := range sc.Services {
			for _, c := range crit {
				if name == c {
					dedicated = true
				}
			}
		}
	}
	if dedicated {
		return
	}
	// Where do critical lines actually land?
	loc := map[string]string{}
	for _, c := range crit {
		if sc := ms.Machine.StoreFor(c); sc != nil {
			loc[c] = fmt.Sprintf("%s(%s,%s)", sc.ID, sc.Backend, FormatBytes(sc.MaxUseBytes))
		}
	}
	add(Issue{
		Rule: RuleCriticalShared, Severity: SeverityHigh,
		Title: fmt.Sprintf("%d 个关键服务与普通/吵闹服务共用存储，故障时会被连带轮转", len(crit)),
		Detail: fmt.Sprintf("关键服务 %s 当前落在共享存储：%s。吵闹服务和故障刷屏会占满上限，按最老整文件删除时关键日志的头几分钟会被一起删掉。",
			strings.Join(crit, "、"), formatLoc(loc)),
		Evidence: map[string]any{"criticalServices": crit, "locations": loc},
		FixHint:  "为关键服务单独建一个磁盘 store（独立路径 + 独立 MaxUse，建议 ≥7 天写入量），并给关键服务单独的限速。",
	})
}

func checkVolumeFit(cfg model.MachineConfig, res *sim.MachineResult, add func(Issue)) {
	available := cfg.VolumeBytes - cfg.OtherUsedBytes
	for _, sc := range cfg.Stores {
		if sc.IsMemory() {
			continue
		}
		if sc.MaxUseBytes > available && available > 0 {
			add(Issue{
				Rule: RuleCapOverVolume, Severity: SeverityMedium, StoreID: sc.ID,
				Title: fmt.Sprintf("日志上限 %s 超过卷可用空间 %s", FormatBytes(sc.MaxUseBytes), FormatBytes(available)),
				Detail: fmt.Sprintf("卷容量 %s，非日志已用 %s；仅日志 MaxUse 就 %s，配置上可能把磁盘写满并影响整机。",
					FormatBytes(cfg.VolumeBytes), FormatBytes(cfg.OtherUsedBytes), FormatBytes(sc.MaxUseBytes)),
				Evidence: map[string]any{
					"volumeBytes": cfg.VolumeBytes, "otherUsedBytes": cfg.OtherUsedBytes,
					"availableBytes": available, "maxUseBytes": sc.MaxUseBytes,
				},
				FixHint: "下调 MaxUse 或扩容卷；建议日志总上限 ≤ 卷可用空间的 70%。",
			})
		}
	}
}

func formatLoc(loc map[string]string) string {
	parts := make([]string, 0, len(loc))
	for k, v := range loc {
		parts = append(parts, fmt.Sprintf("%s→%s", k, v))
	}
	sort.Strings(parts)
	return strings.Join(parts, "；")
}

// MaxWindowOffered returns the largest offered count inside any window of the
// given interval (aligned to the grid).
func MaxWindowOffered(cells []int32, intervalSec int64) int64 {
	perWin := intervalSec / model.CellSec
	var max int64
	for w := int64(0); w+perWin <= int64(len(cells)); w += perWin {
		var sum int64
		for k := int64(0); k < perWin; k++ {
			sum += int64(cells[w+k])
		}
		if sum > max {
			max = sum
		}
	}
	return max
}

// MaxCellOffered returns the largest 10s cell count.
func MaxCellOffered(cells []int32) int64 {
	var max int64
	for _, c := range cells {
		if int64(c) > max {
			max = int64(c)
		}
	}
	return max
}

// ---- formatting helpers (also used by report) ------------------------------

// FormatCount renders large counts with K/M/B/T suffixes.
func FormatCount(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	units := []string{"", "K", "M", "B", "T"}
	v := float64(n)
	u := 0
	for v >= 1000 && u < len(units)-1 {
		v /= 1000
		u++
	}
	return fmt.Sprintf("%.1f%s", v, units[u])
}

// FormatBytes renders byte counts with binary units.
func FormatBytes(b int64) string {
	if b <= 0 {
		return "0B"
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	v := float64(b)
	u := 0
	for v >= 1024 && u < len(units)-1 {
		v /= 1024
		u++
	}
	if u == 0 {
		return fmt.Sprintf("%dB", b)
	}
	return fmt.Sprintf("%.1f%s", v, units[u])
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }
func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }
func round4(v float64) float64 { return float64(int64(v*10000+0.5)) / 10000 }
