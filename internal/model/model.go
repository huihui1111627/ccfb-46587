// Package model defines the configuration and result types shared by the
// scenario generator, the event-by-event simulator, the checker and the web UI.
//
// The modelled behaviour mirrors a host log service with journald-like
// semantics: per-service fixed-window rate limiting (RateLimitIntervalSec /
// RateLimitBurst), size-capped segment storage where the oldest whole segment
// files are deleted first (SystemMaxUse + rotation), a volatile memory backend
// that disappears on reboot, and an independent rate-limited forwarder with a
// bounded queue to the collection agent.
package model

import "time"

// ---- Simulation timeline ---------------------------------------------------

const (
	// CellSec is the resolution of the generated rate curves. Every rate
	// window used by the limiter is an exact multiple of CellSec and the
	// windows are aligned to the timeline origin, so aggregate deduction and
	// the line-by-line simulator agree window by window.
	CellSec int64 = 10

	// HorizonSec is the total simulated observation window (36h).
	HorizonSec int64 = 36 * 3600

	// IncidentStartSec is when the fleet-wide error storm begins (t = 24h).
	IncidentStartSec int64 = 24 * 3600

	// HeadSec is the "critical first minutes" window after incident onset
	// that the incident-response story cares about.
	HeadSec int64 = 5 * 60

	// MinuteBins is the number of one-minute histogram bins over the horizon.
	MinuteBins int64 = HorizonSec / 60

	// CellCount is the number of 10s curve cells per service.
	CellCount int64 = HorizonSec / CellSec
)

// BaseTime is the fixed wall-clock anchor for the simulated timeline
// (2026-11-18 00:00:00 UTC). Keeping it fixed makes every run reproducible.
var BaseTime = time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)

// AbsTime converts a simulated second offset to an absolute time.
func AbsTime(sec int64) time.Time { return BaseTime.Add(time.Duration(sec) * time.Second) }

// ---- Configuration ---------------------------------------------------------

// LimitRule is a per-service fixed-window ingestion rate limit: at most Burst
// accepted log lines per IntervalSec window. Excess lines are dropped and the
// log service emits one "suppressed N messages" summary line per window.
type LimitRule struct {
	IntervalSec int `json:"intervalSec"`
	Burst       int `json:"burst"`
}

// DefaultLimit mirrors the modern journald defaults
// (RateLimitIntervalSec=30, RateLimitBurst=10000).
func DefaultLimit() LimitRule { return LimitRule{IntervalSec: 30, Burst: 10000} }

// StoreConfig describes one log storage backend (a directory / journal
// namespace). A machine may have several stores; services are bound to a store
// by name (critical services can get their own isolated store).
type StoreConfig struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Backend         string   `json:"backend"` // "disk" | "memory" (tmpfs/volatile)
	Path            string   `json:"path"`
	MaxUseBytes     int64    `json:"maxUseBytes"`     // hard cap on retained bytes
	SegmentMaxBytes int64    `json:"segmentMaxBytes"` // rotate a segment file at this size
	Services        []string `json:"services,omitempty"`
	Default         bool     `json:"default,omitempty"` // catch-all store
}

// IsMemory reports the volatile backend.
func (s StoreConfig) IsMemory() bool { return s.Backend == "memory" }

// ForwardConfig is the rate-limited path from the log service to the
// collection agent. It has its own token-bucket-ish drain rate and a bounded
// in-memory queue; a full queue drops incoming forwarded lines.
type ForwardConfig struct {
	Enabled        bool  `json:"enabled"`
	RatePerSec     int64 `json:"ratePerSec"`     // sustained drain rate (lines/s)
	BurstEvents    int64 `json:"burstEvents"`    // token bucket capacity in lines
	QueueMaxEvents int64 `json:"queueMaxEvents"` // 0 = unbounded
}

// DefaultForward mirrors a generously provisioned collector relay.
func DefaultForward() ForwardConfig {
	return ForwardConfig{Enabled: true, RatePerSec: 5000, BurstEvents: 10000, QueueMaxEvents: 200000}
}

// MachineConfig is the auditable configuration of one host.
type MachineConfig struct {
	ID             string               `json:"id"`
	Hostname       string               `json:"hostname"`
	Role           string               `json:"role"`
	Zone           string               `json:"zone"`
	Profile        string               `json:"profile"` // generator profile label
	VolumeBytes    int64                `json:"volumeBytes"`
	OtherUsedBytes int64                `json:"otherUsedBytes"` // non-log disk usage on the volume
	DefaultLimit   LimitRule            `json:"defaultLimit"`
	ServiceLimits  map[string]LimitRule `json:"serviceLimits,omitempty"`
	Stores         []StoreConfig        `json:"stores"`
	Forward        ForwardConfig        `json:"forward"`
	RebootsSec     []int64              `json:"rebootsSec,omitempty"`
}

// LimitFor returns the effective limit for a service (override wins).
func (m *MachineConfig) LimitFor(service string) LimitRule {
	if m.ServiceLimits != nil {
		if r, ok := m.ServiceLimits[service]; ok {
			return r
		}
	}
	return m.DefaultLimit
}

// StoreFor returns the store bound to a service. Explicit service bindings win;
// otherwise the default store is used.
func (m *MachineConfig) StoreFor(service string) *StoreConfig {
	var def *StoreConfig
	for i := range m.Stores {
		s := &m.Stores[i]
		for _, name := range s.Services {
			if name == service {
				return s
			}
		}
		if s.Default {
			def = s
		}
	}
	if def != nil {
		return def
	}
	if len(m.Stores) > 0 {
		return &m.Stores[0]
	}
	return nil
}

// StoreByID returns a pointer to a store config by id.
func (m *MachineConfig) StoreByID(id string) *StoreConfig {
	for i := range m.Stores {
		if m.Stores[i].ID == id {
			return &m.Stores[i]
		}
	}
	return nil
}

// ---- Scenario description --------------------------------------------------

// Archetype drives the synthetic rate curve of one service.
type Archetype string

const (
	ArchQuiet            Archetype = "quiet"             // 0.02-0.5 lines/s
	ArchNormal           Archetype = "normal"            // 0.5-6 lines/s
	ArchNoisy            Archetype = "noisy"             // 8-60 lines/s always
	ArchIncidentCritical Archetype = "incident_critical" // quiet then huge error storm (critical service)
	ArchIncidentNormal   Archetype = "incident_normal"   // normal then a moderate storm
)

// ServiceSpec is the deterministic description of one service's output curve.
type ServiceSpec struct {
	Name      string    `json:"name"`
	Display   string    `json:"display"`
	Critical  bool      `json:"critical"`
	Archetype Archetype `json:"archetype"`
	BaseRate  float64   `json:"baseRate"` // baseline lines/s
	ByteMean  float64   `json:"byteMean"` // mean line size in bytes
	Seed      int64     `json:"seed"`
	IncOffset int64     `json:"incOffset"` // seconds after IncidentStartSec
	IncDur    int64     `json:"incDur"`    // storm duration seconds
	IncPeak   float64   `json:"incPeak"`   // storm peak lines/s
}

// MachineScenario pairs a machine config with its services.
type MachineScenario struct {
	Machine  MachineConfig `json:"machine"`
	Services []ServiceSpec `json:"services"`
}

// Fleet is the whole synthetic test fleet.
type Fleet struct {
	Seed        int64             `json:"seed"`
	GeneratedAt string            `json:"generatedAt"`
	Machines    []MachineScenario `json:"machines"`
}

// CriticalNames returns the names of critical services on a machine.
func (ms *MachineScenario) CriticalNames() []string {
	var out []string
	for _, s := range ms.Services {
		if s.Critical {
			out = append(out, s.Name)
		}
	}
	return out
}
