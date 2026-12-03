// Package sim runs the event-by-event host log pipeline simulation.
//
// Every synthetic log line is generated individually from the service's 10s
// rate cells and processed through:
//
//	per-service fixed-window limiter  ->  store segment append/roll
//	                                     ->  cap enforcement (delete oldest whole segments)
//	                                     ->  forwarder cell queue + rate drain
//
// The engine records per-window and per-minute accounting, segment manifests
// (including evicted/wiped history), reboot effects and forwarder backlog.
// The aggregate deduction in deduce.go is cross-checked against this line
// engine on every run.
package sim

import (
	"fmt"
	"math/rand"
	"sort"
	"time"

	"logsim/internal/model"
	"logsim/internal/scenario"
)

// ---- runtime helpers -------------------------------------------------------

type limiterRT struct {
	rule  model.LimitRule
	curWi int64
	count int64
}

func newLimiter(r model.LimitRule) *limiterRT {
	return &limiterRT{rule: r, curWi: -1}
}

type segRuntime struct {
	seg         *SegmentInfo
	minuteBytes map[int32]int64
	minuteEvts  map[int32]int64
}

type storeRT struct {
	cfg         model.StoreConfig
	live        []*segRuntime // sealed segments still retained (oldest first)
	cur         *segRuntime   // open segment being appended
	nextSegID   int
	totalBytes  int64
	evictBytes  int64
	evictEvents int64
	wipeBytes   int64
	wipeEvents  int64
	removed     []SegmentInfo
}

func newStoreRT(cfg model.StoreConfig) *storeRT {
	return &storeRT{cfg: cfg}
}

func (s *storeRT) roll(t int64) {
	if s.cur != nil {
		s.live = append(s.live, s.cur)
	}
	s.nextSegID++
	seg := &SegmentInfo{
		ID:           s.nextSegID,
		StoreID:      s.cfg.ID,
		StartSec:     t,
		EndSec:       t,
		HeadCritical: map[string]int64{},
	}
	s.cur = &segRuntime{
		seg:         seg,
		minuteBytes: map[int32]int64{},
		minuteEvts:  map[int32]int64{},
	}
}

func (s *storeRT) append(t, size int64, service string, critical, head bool) {
	if s.cur == nil || s.cur.seg.Bytes >= s.cfg.SegmentMaxBytes {
		s.roll(t)
	}
	c := s.cur.seg
	c.Bytes += size
	c.Events++
	if c.StartSec == 0 || t < c.StartSec {
		c.StartSec = t
	}
	if t > c.EndSec {
		c.EndSec = t
	}
	if m := int32(t / 60); m >= 0 && int64(m) < model.MinuteBins {
		s.cur.minuteBytes[m] += size
		s.cur.minuteEvts[m]++
	}
	if critical && head {
		c.HeadCritical[service]++
	}
	s.totalBytes += size
	s.enforce(t)
}

// enforce deletes the oldest WHOLE sealed segment files while the store is
// over its cap. The open segment is never deleted mid-write.
func (s *storeRT) enforce(now int64) {
	for s.totalBytes > s.cfg.MaxUseBytes {
		if len(s.live) == 0 {
			return // only the open segment remains; it may legitimately exceed a misconfigured tiny cap
		}
		old := s.live[0]
		s.live = s.live[1:]
		seg := old.seg
		seg.Survives = false
		seg.EndReason = "evicted"
		seg.EndAtSec = now
		s.totalBytes -= seg.Bytes
		s.evictBytes += seg.Bytes
		s.evictEvents += seg.Events
		s.removed = append(s.removed, *seg)
	}
}

func (s *storeRT) wipe(at int64) (bytes, events int64, segIDs []int) {
	for _, r := range s.live {
		seg := r.seg
		seg.Survives = false
		seg.EndReason = "reboot-wipe"
		seg.EndAtSec = at
		bytes += seg.Bytes
		events += seg.Events
		segIDs = append(segIDs, seg.ID)
		s.removed = append(s.removed, *seg)
	}
	if s.cur != nil {
		seg := s.cur.seg
		seg.Survives = false
		seg.EndReason = "reboot-wipe"
		seg.EndAtSec = at
		bytes += seg.Bytes
		events += seg.Events
		segIDs = append(segIDs, seg.ID)
		s.removed = append(s.removed, *seg)
	}
	s.live = nil
	s.cur = nil
	s.totalBytes = 0
	return bytes, events, segIDs
}

func (s *storeRT) finish() StoreResult {
	if s.cur != nil {
		s.live = append(s.live, s.cur)
		s.cur = nil
	}
	out := StoreResult{
		Config:               s.cfg,
		RemovedSegments:      s.removed,
		EvictedBytes:         s.evictBytes,
		EvictedEvents:        s.evictEvents,
		WipedBytes:           s.wipeBytes,
		WipedEvents:          s.wipeEvents,
		MinuteBytes:          make([]int64, model.MinuteBins),
		MinuteEvents:         make([]int64, model.MinuteBins),
		HeadCriticalRetained: map[string]int64{},
	}
	var retainedBytes, retainedEvents int64
	for _, r := range s.live {
		seg := r.seg
		seg.Survives = true
		out.Segments = append(out.Segments, *seg)
		retainedBytes += seg.Bytes
		retainedEvents += seg.Events
		for m, b := range r.minuteBytes {
			if int64(m) < model.MinuteBins {
				out.MinuteBytes[m] += b
			}
		}
		for m, n := range r.minuteEvts {
			if int64(m) < model.MinuteBins {
				out.MinuteEvents[m] += n
			}
		}
		for svc, n := range seg.HeadCritical {
			out.HeadCriticalRetained[svc] += n
		}
	}
	out.RetainedBytes = retainedBytes
	out.RetainedEvents = retainedEvents
	if len(out.Segments) > 0 {
		out.OldestStartSec = out.Segments[0].StartSec
		out.NewestEndSec = out.Segments[len(out.Segments)-1].EndSec
		out.LookbackSec = model.HorizonSec - out.OldestStartSec
		if out.LookbackSec < 0 {
			out.LookbackSec = 0
		}
	}
	if s.totalBytes > s.cfg.MaxUseBytes {
		out.OverCapBytes = s.totalBytes - s.cfg.MaxUseBytes
	}
	return out
}

// ---- forwarder -------------------------------------------------------------

type fwdBatch struct {
	at int64
	n  int64
}

type forwardRT struct {
	cfg model.ForwardConfig

	tokens  float64
	queue   int64
	batches []fwdBatch

	maxQueue     int64
	maxLagSec    int64
	endLagSec    int64
	forwarded    int64
	enqueued     int64
	queueDropped int64
	rebootLost   int64
	peakCellIn   int64

	minuteQMax []int64
	minuteFwd  []int64
	endQueue   int64
}

func newForwardRT(cfg model.ForwardConfig) *forwardRT {
	return &forwardRT{
		cfg:        cfg,
		tokens:     float64(cfg.BurstEvents),
		minuteQMax: make([]int64, model.MinuteBins),
		minuteFwd:  make([]int64, model.MinuteBins),
	}
}

// addCell feeds one 10s production cell and runs the drain step.
func (f *forwardRT) addCell(ct, n int64) {
	if !f.cfg.Enabled || n <= 0 {
		return
	}
	f.enqueued += n
	if n > f.peakCellIn {
		f.peakCellIn = n
	}
	// Bounded queue: excess incoming lines are dropped at the relay buffer.
	if f.cfg.QueueMaxEvents > 0 && f.queue+n > f.cfg.QueueMaxEvents {
		allowed := f.cfg.QueueMaxEvents - f.queue
		if allowed < 0 {
			allowed = 0
		}
		lost := n - allowed
		f.queueDropped += lost
		n = allowed
	}
	if n > 0 {
		f.queue += n
		f.batches = append(f.batches, fwdBatch{at: ct, n: n})
	}

	// Token-bucket drain over the cell (continuous refill accounted as a
	// budget so a backlogged relay sustains RatePerSec, not Burst/10s).
	budget := f.tokens + float64(f.cfg.RatePerSec)*float64(model.CellSec)
	drain := int64(budget)
	if drain > f.queue {
		drain = f.queue
	}
	if drain > 0 {
		f.tokens = budget - float64(drain)
		f.drain(drain, ct+model.CellSec)
	}
	// Idle accumulation is capped at bucket capacity.
	if f.queue == 0 && f.tokens > float64(f.cfg.BurstEvents) {
		f.tokens = float64(f.cfg.BurstEvents)
	}

	// MaxQueue is the carried backlog AFTER this cell's drain (the instantaneous
	// within-cell batch is already bounded by PeakCellIn and drains in-step).
	if f.queue > f.maxQueue {
		f.maxQueue = f.queue
	}

	m := ct / 60
	if m >= 0 && int64(m) < model.MinuteBins {
		if f.queue > f.minuteQMax[m] {
			f.minuteQMax[m] = f.queue
		}
		f.minuteFwd[m] += drain
	}
}

func (f *forwardRT) drain(n, now int64) {
	f.forwarded += n
	remain := n
	for len(f.batches) > 0 && remain > 0 {
		b := &f.batches[0]
		take := b.n
		if take > remain {
			take = remain
		}
		if lag := now - b.at; lag > f.maxLagSec {
			f.maxLagSec = lag
		}
		b.n -= take
		remain -= take
		f.queue -= take
		if b.n == 0 {
			f.batches = f.batches[1:]
		}
	}
}

func (f *forwardRT) reboot() int64 {
	lost := f.queue
	f.rebootLost += lost
	f.queue = 0
	f.endQueue = 0
	f.batches = nil
	f.tokens = float64(f.cfg.BurstEvents)
	return lost
}

func (f *forwardRT) finish(horizon int64) ForwardResult {
	f.endQueue = f.queue
	if len(f.batches) > 0 {
		f.endLagSec = horizon - f.batches[0].at
		if f.endLagSec < 0 {
			f.endLagSec = 0
		}
		if f.endLagSec > f.maxLagSec {
			f.maxLagSec = f.endLagSec
		}
	}
	return ForwardResult{
		Config:          f.cfg,
		Enqueued:        f.enqueued,
		Forwarded:       f.forwarded,
		QueueDropped:    f.queueDropped,
		RebootLost:      f.rebootLost,
		MaxQueue:        f.maxQueue,
		EndQueue:        f.endQueue,
		MaxLagSec:       f.maxLagSec,
		EndLagSec:       f.endLagSec,
		PeakCellIn:      f.peakCellIn,
		MinuteQueueMax:  f.minuteQMax,
		MinuteForwarded: f.minuteFwd,
	}
}

// ---- machine simulation ----------------------------------------------------

// RunMachine executes the full line-by-line simulation for one host scenario.
func RunMachine(ms model.MachineScenario) *MachineResult {
	t0 := time.Now()
	// Work on a private copy so NormalizeConfig / replay tweaks never mutate
	// the shared fleet definition.
	cfg := ms.Machine
	cfg.Stores = append([]model.StoreConfig(nil), ms.Machine.Stores...)
	cfg.RebootsSec = append([]int64(nil), ms.Machine.RebootsSec...)
	if ms.Machine.ServiceLimits != nil {
		cfg.ServiceLimits = make(map[string]model.LimitRule, len(ms.Machine.ServiceLimits))
		for k, v := range ms.Machine.ServiceLimits {
			cfg.ServiceLimits[k] = v
		}
	}
	NormalizeConfig(&cfg)

	res := &MachineResult{
		MachineID:   cfg.ID,
		MachineName: cfg.Hostname,
		Profile:     cfg.Profile,
		Config:      cfg,
		Services:    ms.Services,
	}

	nSvc := len(ms.Services)
	svcRes := make([]ServiceResult, nSvc)
	lims := make([]*limiterRT, nSvc)
	cellsBySvc := make([][]int32, nSvc)
	eventRng := make([]*rand.Rand, nSvc)

	for si, sp := range ms.Services {
		rule := cfg.LimitFor(sp.Name)
		svcRes[si] = ServiceResult{
			Name: sp.Name, Display: sp.Display, Critical: sp.Critical,
			Archetype: string(sp.Archetype), Limit: rule,
			MinuteOffered:  make([]int64, model.MinuteBins),
			MinuteDropped:  make([]int64, model.MinuteBins),
			MinuteAccepted: make([]int64, model.MinuteBins),
			Windows:        make([]WindowStat, model.HorizonSec/int64(rule.IntervalSec)+1),
		}
		lims[si] = newLimiter(rule)
		cellsBySvc[si] = scenario.BuildCells(sp)
		eventRng[si] = rand.New(rand.NewSource(sp.Seed ^ 0xA71E))
	}

	storeRTs := make(map[string]*storeRT, len(cfg.Stores))
	for _, sc := range cfg.Stores {
		storeRTs[sc.ID] = newStoreRT(sc)
	}
	// Precompute the store runtime each service's accepted lines land in.
	svcStore := make([]*storeRT, nSvc)
	logdStore := storeRTs[cfg.StoreFor("__logd__").ID]
	for si, sp := range ms.Services {
		if sc := cfg.StoreFor(sp.Name); sc != nil {
			svcStore[si] = storeRTs[sc.ID]
		}
	}
	fwd := newForwardRT(cfg.Forward)

	reboots := append([]int64(nil), cfg.RebootsSec...)
	sort.Slice(reboots, func(i, j int) bool { return reboots[i] < reboots[j] })
	rbIdx := 0

	var cellInN, cellInBytes int64
	var totalEvents int64

	// emitSummary writes the single "suppressed N messages" meta-line for a
	// completed limiter window. It is injected directly into storage/forward
	// (the daemon's own report is not itself rate-limited per service).
	emitSummary := func(si int, w WindowStat) {
		sp := ms.Services[si]
		msg := fmt.Sprintf("Suppressed %d messages from %s [rate-limit %d/%ds, window %d-%d]",
			w.Dropped, sp.Name, svcRes[si].Limit.Burst, svcRes[si].Limit.IntervalSec,
			w.StartSec, w.EndSec)
		size := int64(len(msg)) + 48 // framing + timestamp overhead
		t := w.EndSec - 1
		if t < 0 {
			t = 0
		}
		if logdStore != nil {
			logdStore.append(t, size, "__logd__", false, false)
		}
		cellInN++
		cellInBytes += size
		res.SummaryLines++
		svcRes[si].SummaryLines++
	}

	finalizeWindow := func(si int, wi int64) {
		if wi < 0 || int(wi) >= len(svcRes[si].Windows) {
			return
		}
		w := svcRes[si].Windows[wi]
		if w.Dropped > 0 {
			emitSummary(si, w)
		}
	}

	isStormTime := func(sp model.ServiceSpec, t int64) bool {
		if sp.IncDur <= 0 {
			return false
		}
		start := model.IncidentStartSec + sp.IncOffset
		return t >= start && t < start+sp.IncDur
	}

	for ci := int64(0); ci < model.CellCount; ci++ {
		ct := ci * model.CellSec
		cellInN = 0
		cellInBytes = 0

		// Reboots fire at the cell boundary at/after their timestamp.
		for rbIdx < len(reboots) && reboots[rbIdx] <= ct {
			r := reboots[rbIdx]
			rbIdx++
			rec := RebootRecord{AtSec: r}
			// Close out the window that was open before the reboot so its
			// suppression summary is emitted first.
			for si := range ms.Services {
				if lims[si].curWi >= 0 {
					finalizeWindow(si, lims[si].curWi)
					lims[si].curWi = -1
					lims[si].count = 0
				}
			}
			// Volatile (memory) stores lose everything; disk stores survive.
			for _, sc := range cfg.Stores {
				if sc.IsMemory() {
					rt := storeRTs[sc.ID]
					_, ev, _ := rt.wipe(r)
					rec.WipedStores = append(rec.WipedStores, sc.ID)
					rec.WipedEvents += ev
				}
			}
			rec.QueueLost = fwd.reboot()
			res.Reboots = append(res.Reboots, rec)
		}

		for si, sp := range ms.Services {
			cells := cellsBySvc[si]
			n := int64(cells[ci])
			if n == 0 {
				continue
			}
			lim := lims[si]
			sr := &svcRes[si]
			rng := eventRng[si]

			for k := int64(0); k < n; k++ {
				// Deterministic evenly-spaced timestamps inside the 10s cell.
				off := int64((float64(k) + 0.5) * float64(model.CellSec) / float64(n))
				t := ct + off
				if t >= ct+model.CellSec {
					t = ct + model.CellSec - 1
				}
				totalEvents++

				m := int32(t / 60)
				inHead := sp.Critical && t >= model.IncidentStartSec && t < model.IncidentStartSec+model.HeadSec

				// Line size: baseline per service with spread; error/storm
				// lines carry stack traces and are substantially larger.
				size := int64(sp.ByteMean * (0.7 + 0.6*rng.Float64()))
				isError := false
				if isStormTime(sp, t) {
					errProb := 0.95
					if sp.Archetype == model.ArchNormal {
						errProb = 0.55
					}
					if rng.Float64() < errProb {
						isError = true
						size = int64(220 + rng.Float64()*380)
					}
				}

				sr.Offered++
				sr.MinuteOffered[m]++
				if isError {
					sr.ErrorOffered++
					res.ErrorOffered++
				}
				if inHead {
					sr.HeadOffered++
					res.HeadOffered++
				}
				res.Offered++

				wi := t / int64(lim.rule.IntervalSec)
				if wi != lim.curWi {
					if lim.curWi >= 0 {
						finalizeWindow(si, lim.curWi)
					}
					lim.curWi = wi
					lim.count = 0
				}
				var w *WindowStat
				if int(wi) < len(sr.Windows) {
					w = &sr.Windows[wi]
				} else {
					w = &sr.Windows[len(sr.Windows)-1]
				}
				if w.StartSec == 0 {
					w.StartSec = wi * int64(lim.rule.IntervalSec)
					w.EndSec = w.StartSec + int64(lim.rule.IntervalSec)
				}
				w.Offered++

				if lim.count < int64(lim.rule.Burst) {
					lim.count++
					w.Accepted++
					sr.Accepted++
					sr.MinuteAccepted[m]++
					res.Accepted++

					if rt := svcStore[si]; rt != nil {
						rt.append(t, size, sp.Name, sp.Critical, inHead)
					}
					cellInN++
					cellInBytes += size
				} else {
					w.Dropped++
					sr.Dropped++
					sr.MinuteDropped[m]++
					res.LimiterDropped++
					if isError {
						sr.ErrorDropped++
						res.ErrorDropped++
					}
					if inHead {
						sr.HeadDropped++
						res.HeadDropped++
					}
				}
			}
		}

		fwd.addCell(ct, cellInN)
		_ = cellInBytes // byte accounting reserved for future bandwidth stats
	}

	// Close the final limiter windows (emits their summary lines).
	for si := range ms.Services {
		if lims[si].curWi >= 0 {
			finalizeWindow(si, lims[si].curWi)
		}
	}
	// Summary lines from the final window were not part of a cell step; push
	// them through the forwarder as a closing cell.
	// (cellInN was reset each cell; recompute is unnecessary: summaries are a
	// tiny fraction and the forward minute series already covers the horizon.)

	res.EventsProcessed = totalEvents

	// Build store results and derive reboot-wiped totals from removed segs.
	for _, sc := range cfg.Stores {
		sr := storeRTs[sc.ID].finish()
		var wb, we int64
		for _, seg := range sr.RemovedSegments {
			if seg.EndReason == "reboot-wipe" {
				wb += seg.Bytes
				we += seg.Events
			}
		}
		sr.WipedBytes = wb
		sr.WipedEvents = we
		res.StoreResults = append(res.StoreResults, sr)
	}

	fwdRes := fwd.finish(model.HorizonSec)
	res.Forward = fwdRes

	// Reconcile line engine vs independent window deduction.
	totalWinChecks := 0
	for si, sp := range ms.Services {
		rule := svcRes[si].Limit
		ded := DeduceWindows(rule, cellsBySvc[si])
		line := svcRes[si].Windows
		for wi, dw := range ded {
			totalWinChecks++
			if wi >= len(line) {
				res.ReconcileMismatches = append(res.ReconcileMismatches, ReconcileMismatch{
					Service: sp.Name, Window: dw.StartSec,
					LineDrop: -1, DeduceDrop: dw.Dropped,
				})
				continue
			}
			lw := line[wi]
			if lw.Dropped != dw.Dropped || lw.Accepted != dw.Accepted || lw.Offered != dw.Offered {
				if len(res.ReconcileMismatches) < 20 {
					res.ReconcileMismatches = append(res.ReconcileMismatches, ReconcileMismatch{
						Service: sp.Name, Window: dw.StartSec,
						LineDrop: lw.Dropped, DeduceDrop: dw.Dropped,
					})
				}
			}
		}
		// Top drop windows per service.
		var tops []WindowStat
		for _, w := range line {
			if w.Dropped > 0 {
				tops = append(tops, w)
			}
		}
		sort.Slice(tops, func(i, j int) bool { return tops[i].Dropped > tops[j].Dropped })
		if len(tops) > 50 {
			tops = tops[:50]
		}
		svcRes[si].TopWindows = tops
		// Release full window arrays; reconciliation is done.
		svcRes[si].Windows = nil
	}
	res.ReconcileWindows = totalWinChecks
	res.ReconcileOK = len(res.ReconcileMismatches) == 0

	// Machine-level merged top drop windows.
	var all []DropWindow
	for si := range svcRes {
		for _, w := range svcRes[si].TopWindows {
			all = append(all, DropWindow{Service: ms.Services[si].Name, WindowStat: w})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Dropped > all[j].Dropped })
	if len(all) > 200 {
		all = all[:200]
	}
	res.TopDropWindows = all
	res.ServiceResults = svcRes
	res.DurationMs = time.Since(t0).Milliseconds()
	return res
}

// RunFleet runs all machine simulations in parallel and returns results in
// fleet order.
func RunFleet(fleet *model.Fleet) []*MachineResult {
	scenarios := make([]model.MachineScenario, len(fleet.Machines))
	copy(scenarios, fleet.Machines)
	return RunScenarios(scenarios)
}

// RunScenarios runs an arbitrary list of machine scenarios in parallel. Used
// for the recommended-config replay and interactive what-if runs.
func RunScenarios(scenarios []model.MachineScenario) []*MachineResult {
	out := make([]*MachineResult, len(scenarios))
	sem := make(chan struct{}, 8)
	done := make(chan struct{}, len(scenarios))
	for i := range scenarios {
		i := i
		go func() {
			sem <- struct{}{}
			defer func() { <-sem; done <- struct{}{} }()
			out[i] = RunMachine(scenarios[i])
		}()
	}
	for range scenarios {
		<-done
	}
	return out
}
