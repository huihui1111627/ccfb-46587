package sim

import "logsim/internal/model"

// WindowStat is one fixed rate-limit window's accounting.
type WindowStat struct {
	StartSec int64 `json:"startSec"`
	EndSec   int64 `json:"endSec"`
	Offered  int64 `json:"offered"`
	Accepted int64 `json:"accepted"`
	Dropped  int64 `json:"dropped"`
}

// DropWindow is a window with drops, tagged with its service for the UI table.
type DropWindow struct {
	Service string `json:"service"`
	WindowStat
}

// ReconcileMismatch records a disagreement between the line engine and the
// independent window deduction.
type ReconcileMismatch struct {
	Service    string `json:"service"`
	Window     int64  `json:"window"`
	LineDrop   int64  `json:"lineDrop"`
	DeduceDrop int64  `json:"deduceDrop"`
}

// ServiceResult is the per-service outcome of one machine simulation.
type ServiceResult struct {
	Name      string          `json:"name"`
	Display   string          `json:"display"`
	Critical  bool            `json:"critical"`
	Archetype string          `json:"archetype"`
	Limit     model.LimitRule `json:"limit"`

	Offered      int64 `json:"offered"`
	Accepted     int64 `json:"accepted"`
	Dropped      int64 `json:"dropped"`
	SummaryLines int64 `json:"summaryLines"`

	ErrorOffered int64 `json:"errorOffered"`
	ErrorDropped int64 `json:"errorDropped"`
	HeadOffered  int64 `json:"headOffered"`
	HeadDropped  int64 `json:"headDropped"`

	// Per one-minute bins over the horizon (length model.MinuteBins).
	MinuteOffered  []int64 `json:"minuteOffered"`
	MinuteDropped  []int64 `json:"minuteDropped"`
	MinuteAccepted []int64 `json:"minuteAccepted"`

	// Top drop windows for the detail table (full windows stay internal).
	TopWindows []WindowStat `json:"topWindows"`

	// Windows holds every limiter window during the run; excluded from JSON
	// and released after reconciliation/top-N extraction.
	Windows []WindowStat `json:"-"`
}

// SegmentInfo describes one segment file (live or removed).
type SegmentInfo struct {
	ID           int              `json:"id"`
	StoreID      string           `json:"storeId"`
	StartSec     int64            `json:"startSec"`
	EndSec       int64            `json:"endSec"`
	Bytes        int64            `json:"bytes"`
	Events       int64            `json:"events"`
	Survives     bool             `json:"survives"`
	EndReason    string           `json:"endReason,omitempty"` // "evicted" | "reboot-wipe"
	EndAtSec     int64            `json:"endAtSec,omitempty"`
	HeadCritical map[string]int64 `json:"headCritical,omitempty"`
}

// StoreResult is the storage outcome for one store.
type StoreResult struct {
	Config model.StoreConfig `json:"config"`

	Segments        []SegmentInfo `json:"segments"`
	RemovedSegments []SegmentInfo `json:"removedSegments"`

	RetainedBytes  int64 `json:"retainedBytes"`
	RetainedEvents int64 `json:"retainedEvents"`
	EvictedBytes   int64 `json:"evictedBytes"`
	EvictedEvents  int64 `json:"evictedEvents"`
	WipedBytes     int64 `json:"wipedBytes"`
	WipedEvents    int64 `json:"wipedEvents"`
	OverCapBytes   int64 `json:"overCapBytes"`

	OldestStartSec int64 `json:"oldestStartSec"`
	NewestEndSec   int64 `json:"newestEndSec"`
	LookbackSec    int64 `json:"lookbackSec"`

	// MinuteBytes/MinuteEvents describe what is STILL ON DISK at horizon end,
	// merged from the surviving segments (the disk coverage timeline).
	MinuteBytes  []int64 `json:"minuteBytes"`
	MinuteEvents []int64 `json:"minuteEvents"`

	// HeadCriticalRetained counts incident-head critical lines surviving,
	// keyed by service name.
	HeadCriticalRetained map[string]int64 `json:"headCriticalRetained"`
}

// ForwardResult is the forwarder/path outcome.
type ForwardResult struct {
	Config model.ForwardConfig `json:"config"`

	Enqueued     int64 `json:"enqueued"`
	Forwarded    int64 `json:"forwarded"`
	QueueDropped int64 `json:"queueDropped"`
	RebootLost   int64 `json:"rebootLost"`

	MaxQueue   int64 `json:"maxQueue"`
	EndQueue   int64 `json:"endQueue"`
	MaxLagSec  int64 `json:"maxLagSec"`
	EndLagSec  int64 `json:"endLagSec"`
	PeakCellIn int64 `json:"peakCellIn"`

	MinuteQueueMax  []int64 `json:"minuteQueueMax"`
	MinuteForwarded []int64 `json:"minuteForwarded"`
}

// RebootRecord summarises one host reboot's effect.
type RebootRecord struct {
	AtSec       int64    `json:"atSec"`
	WipedStores []string `json:"wipedStores"`
	WipedEvents int64    `json:"wipedEvents"`
	QueueLost   int64    `json:"queueLost"`
}

// MachineResult is the full authoritative simulation result for one host.
type MachineResult struct {
	MachineID   string              `json:"machineId"`
	MachineName string              `json:"machineName"`
	Profile     string              `json:"profile"`
	Config      model.MachineConfig `json:"config"`
	Services    []model.ServiceSpec `json:"serviceSpecs"`

	Offered        int64 `json:"offered"`
	LimiterDropped int64 `json:"limiterDropped"`
	Accepted       int64 `json:"accepted"`
	SummaryLines   int64 `json:"summaryLines"`

	ErrorOffered int64 `json:"errorOffered"`
	ErrorDropped int64 `json:"errorDropped"`
	HeadOffered  int64 `json:"headOffered"`
	HeadDropped  int64 `json:"headDropped"`

	ServiceResults []ServiceResult `json:"serviceResults"`
	StoreResults   []StoreResult   `json:"stores"`
	Forward        ForwardResult   `json:"forward"`
	Reboots        []RebootRecord  `json:"reboots"`

	TopDropWindows []DropWindow `json:"topDropWindows"`

	ReconcileOK         bool                `json:"reconcileOk"`
	ReconcileWindows    int                 `json:"reconcileWindows"`
	ReconcileMismatches []ReconcileMismatch `json:"reconcileMismatches,omitempty"`

	EventsProcessed int64 `json:"eventsProcessed"`
	DurationMs      int64 `json:"durationMs"`
}

// HeadRetention aggregates the critical first-minutes outcome.
type HeadRetention struct {
	Service  string `json:"service"`
	Offered  int64  `json:"offered"`
	Dropped  int64  `json:"dropped"`  // lost to the ingestion limiter
	Retained int64  `json:"retained"` // still in a surviving segment at horizon end
}
