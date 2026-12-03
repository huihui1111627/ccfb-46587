package sim

import "logsim/internal/model"

// NormalizeConfig fills defaults and constrains limiter intervals to the
// 10s curve grid so window deduction and the line engine share alignment.
func NormalizeConfig(cfg *model.MachineConfig) {
	if cfg.DefaultLimit.IntervalSec <= 0 {
		cfg.DefaultLimit.IntervalSec = 30
	}
	if cfg.DefaultLimit.Burst <= 0 {
		cfg.DefaultLimit.Burst = 10000
	}
	cfg.DefaultLimit.IntervalSec = alignInterval(cfg.DefaultLimit.IntervalSec)
	if cfg.ServiceLimits != nil {
		for name, r := range cfg.ServiceLimits {
			if r.IntervalSec <= 0 {
				r.IntervalSec = 30
			}
			if r.Burst <= 0 {
				r.Burst = 10000
			}
			r.IntervalSec = alignInterval(r.IntervalSec)
			cfg.ServiceLimits[name] = r
		}
	}
	for i := range cfg.Stores {
		s := &cfg.Stores[i]
		if s.MaxUseBytes <= 0 {
			s.MaxUseBytes = 1 << 30
		}
		if s.SegmentMaxBytes <= 0 {
			s.SegmentMaxBytes = 64 << 20
		}
		if s.Backend == "" {
			s.Backend = "disk"
		}
	}
	if cfg.Forward.RatePerSec <= 0 {
		cfg.Forward.RatePerSec = 5000
	}
	if cfg.Forward.BurstEvents <= 0 {
		cfg.Forward.BurstEvents = cfg.Forward.RatePerSec
	}
	if cfg.Forward.QueueMaxEvents < 0 {
		cfg.Forward.QueueMaxEvents = 200000
	}
}

func alignInterval(sec int) int {
	if sec < int(model.CellSec) {
		return int(model.CellSec)
	}
	// Round to a multiple of CellSec (10s).
	return (sec + int(model.CellSec) - 1) / int(model.CellSec) * int(model.CellSec)
}

// DeduceWindows is the independent aggregate "推演" path. Given the exact 10s
// curve cells and a fixed-window limit rule it computes, window by window,
// how many lines are offered/accepted/dropped using the closed form
//
//	accepted = min(offered, burst); dropped = max(0, offered - burst)
//
// Because every limiter interval is a multiple of CellSec and windows are
// aligned to the timeline origin, each window is an exact union of cells.
func DeduceWindows(rule model.LimitRule, cells []int32) []WindowStat {
	interval := int64(rule.IntervalSec)
	nWin := model.HorizonSec / interval
	out := make([]WindowStat, nWin)
	for wi := int64(0); wi < nWin; wi++ {
		ws := wi * interval
		we := ws + interval
		c0 := ws / model.CellSec
		c1 := we / model.CellSec
		var offered int64
		for ci := c0; ci < c1 && ci < int64(len(cells)); ci++ {
			offered += int64(cells[ci])
		}
		w := WindowStat{StartSec: ws, EndSec: we, Offered: offered}
		if offered > int64(rule.Burst) {
			w.Accepted = int64(rule.Burst)
			w.Dropped = offered - int64(rule.Burst)
		} else {
			w.Accepted = offered
		}
		out[wi] = w
	}
	return out
}

// DeduceServiceTotal returns just the totals, convenient for the checker.
func DeduceServiceTotal(rule model.LimitRule, cells []int32) (offered, dropped int64) {
	for _, w := range DeduceWindows(rule, cells) {
		offered += w.Offered
		dropped += w.Dropped
	}
	return
}
