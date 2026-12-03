// Package scenario builds the deterministic synthetic test fleet: dozens of
// hosts with hundreds of services, each service described by a piecewise rate
// curve over a 36h timeline that contains a fleet-wide error storm at t=24h.
package scenario

import (
	"fmt"
	"math/rand"
	"time"

	"logsim/internal/model"
)

// FleetSeed is the fixed master seed so every run (and every replay) sees the
// exact same log production curves.
const FleetSeed int64 = 20261204

var zones = []string{"cn-north-1", "cn-east-2", "cn-south-1", "ap-southeast-1"}

var criticalNames = []string{
	"api-gateway", "order-svc", "payment-svc", "auth-svc",
	"user-svc", "inventory-svc", "checkout-svc", "settlement-svc",
}

var noisyNames = []string{
	"metrics-collector", "node-exporter", "audit-log", "nginx-access",
	"kafka-consumer", "sync-worker", "cache-warm", "log-shipper",
}

var normalNames = []string{
	"product-api", "search-api", "cart-api", "notify-svc",
	"scheduler", "worker-pool", "db-writer", "cache-proxy",
	"message-bus", "report-svc",
}

var quietNames = []string{
	"sshd", "cron", "systemd-resolved", "kubelet",
	"cert-manager", "config-watcher", "backup-agent", "otel-collector",
}

var incidentExtraNames = []string{
	"retry-worker", "dead-letter-processor", "fallback-svc", "timeout-scanner",
}

// profileCounts defines the 40-machine fleet composition.
var profileCounts = map[string]int{
	"standard":     14, // realistic defaults, healthy
	"hardened":     4,  // critical services on their own large disk store
	"tight-limit":  6,  // per-window caps far below real peaks
	"memory-box":   6,  // logs in volatile tmpfs, some reboot during incident
	"tiny-disk":    5,  // very small log cap on a big (plenty-free) disk
	"slow-forward": 3,  // collector relay rate far below accepted burst
	"mixed-bad":    2,  // tight limit + tiny disk + slow forward
}

// profileOrder makes slot construction deterministic (map iteration alone is
// randomised by Go).
var profileOrder = []string{
	"standard", "hardened", "tight-limit", "memory-box",
	"tiny-disk", "slow-forward", "mixed-bad",
}

// GenerateFleet builds the whole synthetic fleet deterministically.
func GenerateFleet() *model.Fleet {
	root := rand.New(rand.NewSource(FleetSeed))
	fleet := &model.Fleet{
		Seed:        FleetSeed,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
	}

	type slot struct {
		profile string
		idx     int
	}
	var slots []slot
	for _, p := range profileOrder {
		for i := 0; i < profileCounts[p]; i++ {
			slots = append(slots, slot{p, i})
		}
	}
	// Shuffle the deterministic slot list so profiles are spread across host
	// numbers. The shuffle itself is seeded and therefore reproducible.
	root.Shuffle(len(slots), func(i, j int) { slots[i], slots[j] = slots[j], slots[i] })

	for mi, sl := range slots {
		ms := buildMachine(mi, sl.profile, sl.idx, root)
		fleet.Machines = append(fleet.Machines, ms)
	}
	return fleet
}

func buildMachine(mi int, profile string, pidx int, root *rand.Rand) model.MachineScenario {
	rng := rand.New(rand.NewSource(FleetSeed + int64(mi)*7919 + int64(pidx)*131))
	zone := zones[mi%len(zones)]
	hostID := fmt.Sprintf("host-%s-%02d", zoneShort(zone), mi+1)
	role := roleFor(profile, pidx, rng)

	cfg := model.MachineConfig{
		ID:             fmt.Sprintf("m-%02d", mi+1),
		Hostname:       hostID,
		Role:           role,
		Zone:           zone,
		Profile:        profile,
		VolumeBytes:    100 * 1024 * 1024 * 1024, // 100 GiB
		OtherUsedBytes: int64(18+rng.Intn(25)) * 1024 * 1024 * 1024,
		DefaultLimit:   model.DefaultLimit(),
		Forward:        model.DefaultForward(),
	}

	crit1 := criticalNames[(mi+pidx)%len(criticalNames)]
	crit2 := criticalNames[(mi+pidx+3)%len(criticalNames)]
	if crit2 == crit1 {
		crit2 = criticalNames[(mi+pidx+5)%len(criticalNames)]
	}

	switch profile {
	case "standard":
		cfg.Stores = []model.StoreConfig{defaultDiskStore("default", "/var/log/logd", 2<<30, 64<<20, true)}
		if mi%5 == 0 {
			// A couple of ordinary hosts were rebooted during the quiet period.
			cfg.RebootsSec = []int64{43200} // t=12h
		}
	case "hardened":
		cfg.Stores = []model.StoreConfig{
			defaultDiskStore("default", "/var/log/logd", 2<<30, 64<<20, true),
			{
				ID: "critical", Name: "critical services (dedicated)",
				Backend: "disk", Path: "/var/log/logd/critical",
				MaxUseBytes: 4 << 30, SegmentMaxBytes: 64 << 20,
				Services: []string{crit1, crit2},
			},
		}
		cfg.Forward.RatePerSec = 8000
		cfg.Forward.BurstEvents = 16000
	case "tight-limit":
		if pidx%2 == 0 {
			cfg.DefaultLimit = model.LimitRule{IntervalSec: 10, Burst: 120} // 12 lines/s sustained
		} else {
			cfg.DefaultLimit = model.LimitRule{IntervalSec: 60, Burst: 300} // 5 lines/s sustained
		}
		cfg.Stores = []model.StoreConfig{defaultDiskStore("default", "/var/log/logd", 1<<30, 32<<20, true)}
		// One noisy service gets an even tighter override on some hosts.
		if pidx%3 == 0 {
			cfg.ServiceLimits = map[string]model.LimitRule{
				"nginx-access": {IntervalSec: 10, Burst: 40},
			}
		}
	case "memory-box":
		cfg.Stores = []model.StoreConfig{{
			ID: "volatile", Name: "tmpfs runtime journal",
			Backend: "memory", Path: "/run/log/logd",
			MaxUseBytes:     128 << 20,
			SegmentMaxBytes: 8 << 20,
			Default:         true,
		}}
		cfg.Forward.QueueMaxEvents = 50000
		switch pidx {
		case 0, 1:
			cfg.RebootsSec = []int64{21600} // t=6h, quiet
		case 2:
			cfg.RebootsSec = []int64{43200} // t=12h
		case 3:
			cfg.RebootsSec = []int64{model.IncidentStartSec + 600} // t=25h10m, storm ongoing
		case 4:
			cfg.RebootsSec = []int64{model.IncidentStartSec + 1200} // t=25h20m, storm ongoing
		case 5:
			cfg.RebootsSec = []int64{21600, model.IncidentStartSec + 900}
		}
	case "tiny-disk":
		cap := []int64{96 << 20, 128 << 20, 192 << 20}[pidx%3]
		cfg.Stores = []model.StoreConfig{defaultDiskStore("default", "/var/log/logd", cap, 16<<20, true)}
		cfg.VolumeBytes = 50 << 30
		cfg.OtherUsedBytes = int64(6+rng.Intn(8)) << 30
	case "slow-forward":
		cfg.Stores = []model.StoreConfig{defaultDiskStore("default", "/var/log/logd", 2<<30, 64<<20, true)}
		cfg.Forward = model.ForwardConfig{Enabled: true, RatePerSec: 120 + int64(pidx*30), BurstEvents: 240, QueueMaxEvents: 20000}
	case "mixed-bad":
		cfg.DefaultLimit = model.LimitRule{IntervalSec: 10, Burst: 80}
		cfg.Stores = []model.StoreConfig{defaultDiskStore("default", "/var/log/logd", 128<<20, 16<<20, true)}
		cfg.Forward = model.ForwardConfig{Enabled: true, RatePerSec: 200, BurstEvents: 400, QueueMaxEvents: 10000}
	}

	services := buildServices(mi, rng, crit1, crit2, profile, pidx)

	// A few hosts sit on a small, nearly-full filesystem (unrelated data +
	// logs). The naive "only check free disk space" rule will flag these —
	// and only these — while missing the rate/memory/retention/forward risks.
	switch mi {
	case 6, 19, 31:
		cfg.VolumeBytes = 20 << 30
		cfg.OtherUsedBytes = 18<<30 + 512<<20 // ~18.5 GiB used by non-log data
	}

	return model.MachineScenario{Machine: cfg, Services: services}
}

func defaultDiskStore(id, path string, maxUse, seg int64, def bool) model.StoreConfig {
	return model.StoreConfig{
		ID: id, Name: "persistent disk store", Backend: "disk", Path: path,
		MaxUseBytes: maxUse, SegmentMaxBytes: seg, Default: def,
	}
}

func zoneShort(z string) string {
	switch z {
	case "cn-north-1":
		return "n"
	case "cn-east-2":
		return "e"
	case "cn-south-1":
		return "s"
	default:
		return "a"
	}
}

func roleFor(profile string, pidx int, rng *rand.Rand) string {
	roles := []string{"web", "api", "gateway", "order", "payment", "user", "worker", "cache", "db", "batch"}
	if profile == "memory-box" {
		return roles[pidx%len(roles)] + "-edge"
	}
	return roles[rng.Intn(len(roles))]
}

func buildServices(mi int, rng *rand.Rand, crit1, crit2, profile string, pidx int) []model.ServiceSpec {
	var out []model.ServiceSpec
	seedBase := FleetSeed + int64(mi)*100003

	mk := func(name string, arch model.Archetype, critical bool, base float64, mean float64, ord int) model.ServiceSpec {
		return model.ServiceSpec{
			Name: name, Display: name, Critical: critical, Archetype: arch,
			BaseRate: base, ByteMean: mean,
			Seed: seedBase + int64(ord)*97 + int64(len(out)),
		}
	}

	// 1) Primary critical service: the one that screams during the incident.
	primaryPeak := 1400 + rng.Float64()*2600 // 1.4k-4k lines/s
	if mi%11 == 0 {
		primaryPeak = 5200 + rng.Float64()*1600 // a few mega-storm hosts
	}
	primary := mk(crit1, model.ArchIncidentCritical, true, 0.4+rng.Float64()*1.6, 200+rng.Float64()*120, 0)
	primary.IncOffset = int64(rng.Intn(180))
	primary.IncDur = int64(900 + rng.Intn(1500)) // 15-40 min
	primary.IncPeak = primaryPeak
	out = append(out, primary)

	// 2) Second critical service: quiet-ish, mild incident amplification.
	second := mk(crit2, model.ArchNormal, true, 0.6+rng.Float64()*2.2, 150+rng.Float64()*100, 1)
	second.IncPeak = second.BaseRate * (4 + rng.Float64()*4)
	second.IncDur = int64(600 + rng.Intn(900))
	second.IncOffset = int64(rng.Intn(240))
	out = append(out, second)

	// 3-4) Always-noisy services.
	for k := 0; k < 2; k++ {
		name := noisyNames[(mi+k*2+pidx)%len(noisyNames)]
		rate := 8 + rng.Float64()*42
		if profile == "tight-limit" && k == 0 {
			rate = 30 + rng.Float64()*30 // make tight limits visibly bite
		}
		s := mk(name, model.ArchNoisy, false, rate, 110+rng.Float64()*110, 2+k)
		out = append(out, s)
	}

	// 5-7) Ordinary services.
	for k := 0; k < 3; k++ {
		name := normalNames[(mi*3+k+pidx)%len(normalNames)]
		rate := 0.6 + rng.Float64()*4.2
		s := mk(name, model.ArchNormal, false, rate, 120+rng.Float64()*130, 4+k)
		s.IncPeak = rate * (2.5 + rng.Float64()*3.5)
		s.IncDur = int64(600 + rng.Intn(1200))
		s.IncOffset = int64(rng.Intn(300))
		out = append(out, s)
	}

	// 8-10) Quiet services.
	for k := 0; k < 3; k++ {
		name := quietNames[(mi+k+pidx)%len(quietNames)]
		rate := 0.03 + rng.Float64()*0.45
		s := mk(name, model.ArchQuiet, false, rate, 80+rng.Float64()*80, 7+k)
		out = append(out, s)
	}

	// A few hosts carry an extra incident-prone service (retry/dead-letter).
	if mi%3 == 0 || profile == "mixed-bad" {
		name := incidentExtraNames[mi%len(incidentExtraNames)]
		s := mk(name, model.ArchIncidentNormal, false, 0.5+rng.Float64()*1.5, 180+rng.Float64()*120, 10)
		s.IncOffset = int64(60 + rng.Intn(180))
		s.IncDur = int64(480 + rng.Intn(720))
		s.IncPeak = 400 + rng.Float64()*1100
		out = append(out, s)
	}

	// Occasionally one extra normal service for 11-12 service hosts.
	if mi%4 == 0 {
		name := normalNames[(mi+7)%len(normalNames)]
		s := mk(name, model.ArchNormal, false, 1+rng.Float64()*3, 130+rng.Float64()*100, 11)
		s.IncPeak = s.BaseRate * 3
		s.IncDur = 900
		s.IncOffset = 120
		out = append(out, s)
	}

	// Guarantee unique service names on a host: the small name pools can
	// otherwise hand the same unit name to two different curves, which would
	// collide in per-service limit maps and the UI selection state.
	seen := map[string]int{}
	for i := range out {
		name := out[i].Name
		if count, ok := seen[name]; ok {
			seen[name] = count + 1
			out[i].Name = fmt.Sprintf("%s-%d", name, count+1) // 2nd occurrence → name-2
			out[i].Display = out[i].Name
		} else {
			seen[name] = 1
		}
	}
	return out
}

// RateAt returns the intended production rate (lines/s) of a service at
// offset t seconds into the timeline. It is the single rate function used by
// the curve-cell builder.
func RateAt(s model.ServiceSpec, t int64) float64 {
	rate := s.BaseRate
	switch s.Archetype {
	case model.ArchNoisy:
		// Mild slow wobble so curves are not flat.
		rate *= 1 + 0.12*sinish(t/3600+int64(s.Seed%7))
	case model.ArchQuiet:
		wob := int((t/60 + s.Seed) % 5)
		if wob < 0 {
			wob += 5
		}
		rate *= 0.8 + 0.4*float64(wob)/4
	}

	incStart := model.IncidentStartSec + s.IncOffset
	if s.IncDur > 0 && t >= incStart && t < incStart+s.IncDur {
		el := t - incStart
		dur := s.IncDur
		shape := 1.0
		rampUp := int64(20)
		rampDown := int64(30)
		if el < rampUp {
			shape = float64(el)/float64(rampUp) + 0.05
		} else if el > dur-rampDown {
			shape = float64(dur-el) / float64(rampDown)
		}
		if shape < 0 {
			shape = 0
		}
		// Plateau has a little churn.
		shape *= 0.92 + 0.08*sinish(el/13+int64(s.Seed%11))
		storm := s.IncPeak * shape
		// Incident storm dominates the baseline.
		rate = storm + s.BaseRate
	}
	return rate
}

// sinish is a cheap deterministic pseudo-sine in [-1,1] without math import
// overhead in hot loops (math.Sin is fine too, but this keeps curves stable).
func sinish(x int64) float64 {
	v := x * 2654435761 % 1000
	if v < 0 {
		v += 1000
	}
	return float64(v-500) / 500.0
}

// BuildCells expands a service curve into exactly CellCount integer event
// counts per 10s cell. The counts are the authoritative offered load used by
// both the line-by-line simulator and the window deduction.
func BuildCells(s model.ServiceSpec) []int32 {
	cells := make([]int32, model.CellCount)
	rng := rand.New(rand.NewSource(s.Seed ^ 0x5eed))
	for i := int64(0); i < model.CellCount; i++ {
		cellStart := i * model.CellSec
		// Rate is piecewise constant; sample at cell midpoint.
		r := RateAt(s, cellStart+model.CellSec/2)
		// Small deterministic cell-to-cell load jitter (+-8%).
		r *= 0.92 + 0.16*rng.Float64()
		raw := r * float64(model.CellSec)
		c := int64(raw)
		if rng.Float64() < raw-float64(c) {
			c++ // Bernoulli rounding keeps the integral unbiased
		}
		if c > 1_000_000 {
			c = 1_000_000
		}
		cells[i] = int32(c)
	}
	return cells
}
