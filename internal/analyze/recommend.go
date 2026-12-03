package analyze

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"logsim/internal/model"
	"logsim/internal/scenario"
	"logsim/internal/sim"
)

// Change is one concrete configuration edit in a recommendation.
type Change struct {
	Kind   string `json:"kind"` // rate-limit | storage | isolation | memory-to-disk | forward
	Target string `json:"target"`
	Before string `json:"before"`
	After  string `json:"after"`
	Reason string `json:"reason"`
}

// Recommendation is the proposed target configuration plus the edit list.
type Recommendation struct {
	MachineID string              `json:"machineId"`
	Config    model.MachineConfig `json:"config"`
	Changes   []Change            `json:"changes"`
	Rationale []string            `json:"rationale"`
}

// MetricDiff is the before/after outcome of replaying the same scenario.
type MetricDiff struct {
	Offered int64 `json:"offered"`

	DroppedBefore  int64 `json:"droppedBefore"`
	DroppedAfter   int64 `json:"droppedAfter"`
	AcceptedBefore int64 `json:"acceptedBefore"`
	AcceptedAfter  int64 `json:"acceptedAfter"`

	HeadOffered        int64 `json:"headOffered"`
	HeadDroppedBefore  int64 `json:"headDroppedBefore"`
	HeadDroppedAfter   int64 `json:"headDroppedAfter"`
	HeadRetainedBefore int64 `json:"headRetainedBefore"`
	HeadRetainedAfter  int64 `json:"headRetainedAfter"`

	EvictedEventsBefore int64 `json:"evictedEventsBefore"`
	EvictedEventsAfter  int64 `json:"evictedEventsAfter"`
	WipedEventsBefore   int64 `json:"wipedEventsBefore"`
	WipedEventsAfter    int64 `json:"wipedEventsAfter"`

	MinLookbackBeforeSec int64 `json:"minLookbackBeforeSec"`
	MinLookbackAfterSec  int64 `json:"minLookbackAfterSec"`
	CritLookbackAfterSec int64 `json:"critLookbackAfterSec"`

	ForwardMaxQBefore   int64 `json:"forwardMaxQBefore"`
	ForwardMaxQAfter    int64 `json:"forwardMaxQAfter"`
	ForwardLagBeforeSec int64 `json:"forwardLagBeforeSec"`
	ForwardLagAfterSec  int64 `json:"forwardLagAfterSec"`
	ForwardDropBefore   int64 `json:"forwardDropBefore"`
	ForwardDropAfter    int64 `json:"forwardDropAfter"`

	IssuesBefore         int `json:"issuesBefore"`
	IssuesAfter          int `json:"issuesAfter"`
	CriticalIssuesBefore int `json:"criticalIssuesBefore"`
	CriticalIssuesAfter  int `json:"criticalIssuesAfter"`
}

// MachineCompare is the full single-machine before/after comparison.
type MachineCompare struct {
	MachineID      string             `json:"machineId"`
	MachineName    string             `json:"machineName"`
	Profile        string             `json:"profile"`
	Recommendation Recommendation     `json:"recommendation"`
	Before         *sim.MachineResult `json:"before"`
	After          *sim.MachineResult `json:"after"`
	Diff           MetricDiff         `json:"diff"`
	CheckBefore    MachineCheck       `json:"checkBefore"`
	CheckAfter     MachineCheck       `json:"checkAfter"`
}

type svcPlan struct {
	sp       model.ServiceSpec
	cells    []int32
	maxWin30 int64
	total    int64
	estBytes int64
	newBurst int
	oldRule  model.LimitRule
	oldDrop  int64
}

func cloneConfig(c model.MachineConfig) model.MachineConfig {
	c.Stores = append([]model.StoreConfig(nil), c.Stores...)
	for i := range c.Stores {
		c.Stores[i].Services = append([]string(nil), c.Stores[i].Services...)
	}
	c.RebootsSec = append([]int64(nil), c.RebootsSec...)
	if c.ServiceLimits != nil {
		m := make(map[string]model.LimitRule, len(c.ServiceLimits))
		for k, v := range c.ServiceLimits {
			m[k] = v
		}
		c.ServiceLimits = m
	}
	return c
}

// Recommend builds the remediation configuration for one machine from its
// baseline simulation result. The plan is deterministic given the scenario.
func Recommend(ms model.MachineScenario, base *sim.MachineResult) Recommendation {
	cfg := cloneConfig(ms.Machine)
	sim.NormalizeConfig(&cfg)

	plans := make([]svcPlan, 0, len(ms.Services))
	critNames := map[string]bool{}
	for _, sp := range ms.Services {
		if sp.Critical {
			critNames[sp.Name] = true
		}
	}
	for i, sp := range ms.Services {
		cells := scenario.BuildCells(sp)
		maxWin := MaxWindowOffered(cells, 30)
		var total int64
		var peakCell int64
		for _, c := range cells {
			total += int64(c)
			if int64(c) > peakCell {
				peakCell = int64(c)
			}
		}
		// Storm/error lines are much larger than ordinary lines.
		sizePerLine := sp.ByteMean
		if sp.IncDur > 0 {
			sizePerLine *= 1.7
		}
		estBytes := total * int64(sizePerLine)
		burst := int(math.Ceil(float64(maxWin)*1.3)) + 100
		if burst < 200 {
			burst = 200
		}
		oldRule := cfg.LimitFor(sp.Name)
		var oldDrop int64
		if i < len(base.ServiceResults) {
			oldDrop = base.ServiceResults[i].Dropped
		}
		plans = append(plans, svcPlan{
			sp: sp, cells: cells, maxWin30: maxWin, total: total,
			estBytes: estBytes, newBurst: burst, oldRule: oldRule, oldDrop: oldDrop,
		})
	}

	rec := Recommendation{MachineID: cfg.ID}

	// 1) Per-service rate limits sized to the observed peak window + 30%.
	cfg.DefaultLimit = model.LimitRule{IntervalSec: 30, Burst: 10000}
	cfg.ServiceLimits = make(map[string]model.LimitRule, len(plans))
	for _, p := range plans {
		cfg.ServiceLimits[p.sp.Name] = model.LimitRule{IntervalSec: 30, Burst: p.newBurst}
		if p.oldDrop > 0 || p.oldRule.Burst != p.newBurst || p.oldRule.IntervalSec != 30 {
			rec.Changes = append(rec.Changes, Change{
				Kind: "rate-limit", Target: p.sp.Name,
				Before: fmt.Sprintf("%ds 窗 / %d 条（仿真丢弃 %s 条）", p.oldRule.IntervalSec, p.oldRule.Burst, FormatCount(p.oldDrop)),
				After:  fmt.Sprintf("30s 窗 / %d 条（按峰值窗 %s ×1.3）", p.newBurst, FormatCount(p.maxWin30)),
				Reason: fmt.Sprintf("该服务最大 30s 来量 %s 条、全程来量 %s 条；统一小 burst 在故障时会丢掉绝大多数日志。",
					FormatCount(p.maxWin30), FormatCount(p.total)),
			})
		}
	}

	// 2) Storage: always a sized general disk store + a dedicated critical store.
	var critBytes, genBytes int64
	var peakCellSum int64
	for ci := int64(0); ci < model.CellCount; ci++ {
		var sum int64
		for _, p := range plans {
			sum += int64(p.cells[ci])
		}
		if sum > peakCellSum {
			peakCellSum = sum
		}
	}
	for _, p := range plans {
		if critNames[p.sp.Name] {
			critBytes += p.estBytes
		} else {
			genBytes += p.estBytes
		}
	}

	available := cfg.VolumeBytes - cfg.OtherUsedBytes
	budget := int64(float64(available) * 0.9)
	if budget < 256<<20 {
		budget = 256 << 20
	}
	critCap := int64(math.Max(2<<30, float64(critBytes)*2.25))
	genCap := int64(math.Max(1<<30, float64(genBytes)*2.25))
	needCrit, needGen := critCap, genCap
	volumeConstrained := critCap+genCap > budget
	if volumeConstrained {
		scale := float64(budget) / float64(critCap+genCap)
		critCap = int64(float64(critCap) * scale)
		genCap = int64(float64(genCap) * scale)
		rec.Changes = append(rec.Changes, Change{
			Kind: "storage-cap", Target: "volume",
			Before: fmt.Sprintf("卷 %s，非日志已用 %s，可用约 %s", FormatBytes(cfg.VolumeBytes), FormatBytes(cfg.OtherUsedBytes), FormatBytes(available)),
			After:  fmt.Sprintf("日志总上限暂时压缩到卷可用的 90%%（critical %s / general %s）", FormatBytes(critCap), FormatBytes(genCap)),
			Reason: "容量建议受卷空间约束，已按比例下调并优先保证关键存储；但压缩后仍达不到目标回看时长。",
		})
		rec.Changes = append(rec.Changes, Change{
			Kind: "disk-expand", Target: "volume",
			Before: fmt.Sprintf("按目标保留（通用≥72h、关键更久）共需日志空间约 %s（关键 %s + 普通 %s），当前卷可用仅 %s",
				FormatBytes(needCrit+needGen), FormatBytes(needCrit), FormatBytes(needGen), FormatBytes(available)),
			After:  fmt.Sprintf("扩容卷或清理非日志数据，使可用空间 ≥ %s（含 20%% 余量）", FormatBytes(int64(float64(needCrit+needGen)*1.2))),
			Reason: "限速调优消除的是“被丢弃”，无法替代存储空间；这台机器的故障头在现有卷上仍可能被整文件轮转，扩容后再用本工具重放即可验证。",
		})
	}

	oldDefault := findDefaultStore(cfg.Stores)
	oldCritical := findStoreByID(cfg.Stores, "critical")

	// Memory -> disk.
	for _, sc := range cfg.Stores {
		if sc.IsMemory() {
			rec.Changes = append(rec.Changes, Change{
				Kind: "memory-to-disk", Target: sc.ID,
				Before: fmt.Sprintf("memory(tmpfs) %s，上限 %s，重启即丢", sc.Path, FormatBytes(sc.MaxUseBytes)),
				After:  "disk 持久化目录 /var/log/logd，重启保留",
				Reason: "内存日志在机器重启（仿真中确实发生过重启）后全部消失，无法用于故障复盘。",
			})
		}
	}

	// Critical isolation.
	if oldCritical == nil {
		rec.Changes = append(rec.Changes, Change{
			Kind: "isolation", Target: "critical-store",
			Before: "关键服务与普通/吵闹服务共用 default 存储",
			After:  fmt.Sprintf("独立磁盘 store /var/log/logd/critical，上限 %s，仅绑定 %s", FormatBytes(critCap), joinNames(critNames)),
			Reason: "独立配额让吵闹服务刷满普通存储时，不会按最老整文件删除关键服务的故障头几分钟日志。",
		})
	} else {
		rec.Changes = append(rec.Changes, Change{
			Kind: "storage-cap", Target: "critical",
			Before: fmt.Sprintf("独立关键存储上限 %s", FormatBytes(oldCritical.MaxUseBytes)),
			After:  fmt.Sprintf("上限调整为 %s（按关键服务写入量 ×2.25）", FormatBytes(critCap)),
			Reason: "按故障风暴的真实写入量重新 sizing，保证整个时间窗不发生轮转删除。",
		})
	}

	// General store sizing.
	if oldDefault != nil {
		rec.Changes = append(rec.Changes, Change{
			Kind: "storage-cap", Target: "default",
			Before: fmt.Sprintf("%s %s，上限 %s，回看 %.1fh（仿真）", oldDefault.Backend, oldDefault.Path,
				FormatBytes(oldDefault.MaxUseBytes), float64(base.StoreResults[0].LookbackSec)/3600),
			After:  fmt.Sprintf("disk /var/log/logd，上限 %s（按全部普通服务写入量 ×2.25，约合 72h+）", FormatBytes(genCap)),
			Reason: "容量按实测曲线推算，而不是拍脑袋；目标回看得超过 1 天并留足故障余量。",
		})
	}

	critSeg := clampSeg(critCap, 16, 128<<20)
	genSeg := clampSeg(genCap, 16, 64<<20)

	critStore := model.StoreConfig{
		ID: "critical", Name: "critical services (dedicated disk)",
		Backend: "disk", Path: "/var/log/logd/critical",
		MaxUseBytes: critCap, SegmentMaxBytes: critSeg,
		Services: sortedCritNames(critNames),
	}
	genStore := model.StoreConfig{
		ID: "default", Name: "general services (disk)",
		Backend: "disk", Path: "/var/log/logd",
		MaxUseBytes: genCap, SegmentMaxBytes: genSeg, Default: true,
	}
	cfg.Stores = []model.StoreConfig{genStore, critStore}

	// 3) Forwarder: rate >= 1.2x peak accepted cell rate, 30s queue.
	newRate := int64(math.Max(5000, float64(peakCellSum)/float64(model.CellSec)*1.2))
	newBurst := newRate * 2
	if newBurst < 10000 {
		newBurst = 10000
	}
	newQueue := newRate * 30
	if cfg.Forward.QueueMaxEvents > newQueue {
		newQueue = cfg.Forward.QueueMaxEvents
	}
	if cfg.Forward.RatePerSec < newRate || base.Forward.QueueDropped > 0 || base.Forward.MaxLagSec > 30 {
		rec.Changes = append(rec.Changes, Change{
			Kind: "forward", Target: "collector-forward",
			Before: fmt.Sprintf("%d 条/秒，突发 %d，队列 %s；仿真最大积压 %s、延迟 %ds、队列丢弃 %s",
				cfg.Forward.RatePerSec, cfg.Forward.BurstEvents, FormatCount(cfg.Forward.QueueMaxEvents),
				FormatCount(base.Forward.MaxQueue), base.Forward.MaxLagSec, FormatCount(base.Forward.QueueDropped)),
			After:  fmt.Sprintf("%d 条/秒，突发 %d，队列 %s（≥30s 产量）", newRate, newBurst, FormatCount(newQueue)),
			Reason: "转发是独立限速通道；按故障期峰值入队速率配置，避免采集链路积压和队列溢出。",
		})
	}
	cfg.Forward = model.ForwardConfig{Enabled: true, RatePerSec: newRate, BurstEvents: newBurst, QueueMaxEvents: newQueue}

	rec.Config = cfg
	rec.Rationale = []string{
		"按服务分别设置限速：关键/高频服务的窗口 burst 按其真实峰值 ×1.3 给定，故障刷屏不再被整窗丢弃。",
		"关键服务迁移到独立磁盘存储并按写入量扩容，吵闹服务的轮转删除无法波及关键故障头。",
		"内存存储改为磁盘持久化，机器重启（含故障期间重启）不再清空日志。",
		"普通存储按曲线写入量 ×2.25 扩容，目标回看 ≥72 小时。",
		"转发限速按峰值入队 ×1.2 上调并加大队列，消除积压与溢出。",
	}
	if volumeConstrained {
		rec.Rationale = append(rec.Rationale,
			fmt.Sprintf("注意：该机器卷空间不足（可用 %s），配置已按卷容量压缩；重放后仍可能存在回看<24h 的残留风险，需先执行 disk-expand 扩容/清理。",
				FormatBytes(available)))
	}
	return rec
}

// CompareOne builds the recommendation, replays the identical scenario with
// the new config and computes the before/after diff plus re-checked issues.
func CompareOne(ms model.MachineScenario, base *sim.MachineResult) MachineCompare {
	rec := Recommend(ms, base)
	after := sim.RunMachine(model.MachineScenario{Machine: rec.Config, Services: ms.Services})
	checkBefore := CheckMachine(ms, base)
	afterScenario := model.MachineScenario{Machine: rec.Config, Services: ms.Services}
	checkAfter := CheckMachine(afterScenario, after)
	return MachineCompare{
		MachineID: ms.Machine.ID, MachineName: ms.Machine.Hostname, Profile: ms.Machine.Profile,
		Recommendation: rec, Before: base, After: after,
		Diff:        BuildDiff(base, after, checkBefore, checkAfter),
		CheckBefore: checkBefore, CheckAfter: checkAfter,
	}
}

// FleetCompareRow is the lightweight per-machine row for fleet views.
type FleetCompareRow struct {
	MachineID      string     `json:"machineId"`
	MachineName    string     `json:"machineName"`
	Profile        string     `json:"profile"`
	Diff           MetricDiff `json:"diff"`
	Changes        []Change   `json:"changes"`
	IssuesBefore   int        `json:"issuesBefore"`
	IssuesAfter    int        `json:"issuesAfter"`
	CriticalBefore int        `json:"criticalBefore"`
	CriticalAfter  int        `json:"criticalAfter"`
}

// FleetCompare replays every machine with its recommended config in parallel.
func FleetCompare(fleet *model.Fleet, base []*sim.MachineResult) []FleetCompareRow {
	recScenarios := make([]model.MachineScenario, len(fleet.Machines))
	recs := make([]Recommendation, len(fleet.Machines))
	for i, ms := range fleet.Machines {
		rec := Recommend(ms, base[i])
		recs[i] = rec
		recScenarios[i] = model.MachineScenario{Machine: rec.Config, Services: ms.Services}
	}
	afters := sim.RunScenarios(recScenarios)
	rows := make([]FleetCompareRow, len(fleet.Machines))
	for i, ms := range fleet.Machines {
		cb := CheckMachine(ms, base[i])
		ca := CheckMachine(recScenarios[i], afters[i])
		rows[i] = FleetCompareRow{
			MachineID: ms.Machine.ID, MachineName: ms.Machine.Hostname, Profile: ms.Machine.Profile,
			Diff: BuildDiff(base[i], afters[i], cb, ca), Changes: recs[i].Changes,
			IssuesBefore: len(cb.Issues), IssuesAfter: len(ca.Issues),
			CriticalBefore: cb.CriticalCount, CriticalAfter: ca.CriticalCount,
		}
	}
	return rows
}

// BuildDiff computes the metric delta between two runs.
func BuildDiff(before, after *sim.MachineResult, cb, ca MachineCheck) MetricDiff {
	d := MetricDiff{
		Offered:       before.Offered,
		DroppedBefore: before.LimiterDropped, DroppedAfter: after.LimiterDropped,
		AcceptedBefore: before.Accepted, AcceptedAfter: after.Accepted,
		HeadOffered:       before.HeadOffered,
		HeadDroppedBefore: before.HeadDropped, HeadDroppedAfter: after.HeadDropped,
		HeadRetainedBefore: sumHeadRetained(before), HeadRetainedAfter: sumHeadRetained(after),
		EvictedEventsBefore: sumEvicted(before), EvictedEventsAfter: sumEvicted(after),
		WipedEventsBefore: sumWiped(before), WipedEventsAfter: sumWiped(after),
		MinLookbackBeforeSec: minLookback(before), MinLookbackAfterSec: minLookback(after),
		ForwardMaxQBefore: before.Forward.MaxQueue, ForwardMaxQAfter: after.Forward.MaxQueue,
		ForwardLagBeforeSec: before.Forward.MaxLagSec, ForwardLagAfterSec: after.Forward.MaxLagSec,
		ForwardDropBefore: before.Forward.QueueDropped, ForwardDropAfter: after.Forward.QueueDropped,
		IssuesBefore: len(cb.Issues), IssuesAfter: len(ca.Issues),
		CriticalIssuesBefore: cb.CriticalCount, CriticalIssuesAfter: ca.CriticalCount,
	}
	for _, st := range after.StoreResults {
		if st.Config.ID == "critical" {
			d.CritLookbackAfterSec = st.LookbackSec
		}
	}
	return d
}

func sumHeadRetained(r *sim.MachineResult) int64 {
	var n int64
	for _, st := range r.StoreResults {
		for _, v := range st.HeadCriticalRetained {
			n += v
		}
	}
	return n
}

func sumEvicted(r *sim.MachineResult) int64 {
	var n int64
	for _, st := range r.StoreResults {
		n += st.EvictedEvents
	}
	return n
}

func sumWiped(r *sim.MachineResult) int64 {
	var n int64
	for _, st := range r.StoreResults {
		n += st.WipedEvents
	}
	return n
}

func minLookback(r *sim.MachineResult) int64 {
	var m int64 = -1
	for _, st := range r.StoreResults {
		if m < 0 || st.LookbackSec < m {
			m = st.LookbackSec
		}
	}
	if m < 0 {
		return 0
	}
	return m
}

func findDefaultStore(stores []model.StoreConfig) *model.StoreConfig {
	for i := range stores {
		if stores[i].Default {
			return &stores[i]
		}
	}
	if len(stores) > 0 {
		return &stores[0]
	}
	return nil
}

func findStoreByID(stores []model.StoreConfig, id string) *model.StoreConfig {
	for i := range stores {
		if stores[i].ID == id {
			return &stores[i]
		}
	}
	return nil
}

func clampSeg(capBytes int64, div int64, maxSeg int64) int64 {
	seg := capBytes / div
	if seg < 8<<20 {
		seg = 8 << 20
	}
	if seg > maxSeg {
		seg = maxSeg
	}
	return seg
}

func sortedCritNames(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func joinNames(m map[string]bool) string {
	return strings.Join(sortedCritNames(m), "、")
}
