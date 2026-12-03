package sim

import (
	"testing"

	"logsim/internal/model"
	"logsim/internal/scenario"
)

func TestDeduceFormula(t *testing.T) {
	// 10s cells of 1000 lines => a 30s window offers 3000.
	cells := make([]int32, model.CellCount)
	for i := range cells {
		cells[i] = 1000
	}
	w := DeduceWindows(model.LimitRule{IntervalSec: 30, Burst: 10000}, cells)
	if len(w) != int(model.HorizonSec/30) {
		t.Fatalf("windows = %d", len(w))
	}
	if w[0].Offered != 3000 || w[0].Accepted != 3000 || w[0].Dropped != 0 {
		t.Fatalf("unexpected first window: %+v", w[0])
	}

	// A window offering 50000 with burst 10000 => accept 10000, drop 40000.
	cells[0], cells[1], cells[2] = 20000, 20000, 10000
	w = DeduceWindows(model.LimitRule{IntervalSec: 30, Burst: 10000}, cells)
	if w[0].Offered != 50000 || w[0].Accepted != 10000 || w[0].Dropped != 40000 {
		t.Fatalf("burst window wrong: %+v", w[0])
	}
}

func TestFleetReconcilesLineVsDeduction(t *testing.T) {
	fleet := scenario.GenerateFleet()
	results := RunFleet(fleet)
	if len(results) != len(fleet.Machines) {
		t.Fatalf("results=%d machines=%d", len(results), len(fleet.Machines))
	}
	var windows int
	var events int64
	for _, r := range results {
		windows += r.ReconcileWindows
		events += r.EventsProcessed
		if !r.ReconcileOK {
			t.Fatalf("%s reconcile mismatch: %+v", r.MachineID, r.ReconcileMismatches[:min3(len(r.ReconcileMismatches))])
		}
	}
	if windows < 1_000_000 {
		t.Fatalf("only %d windows checked", windows)
	}
	if events < 100_000_000 {
		t.Fatalf("fleet events too few: %d", events)
	}
	t.Logf("fleet reconciled: %d windows, %d line events", windows, events)
}

func TestRunDeterministic(t *testing.T) {
	fleet := scenario.GenerateFleet()
	ms := fleet.Machines[0]
	a := RunMachine(ms)
	b := RunMachine(ms)
	if a.Offered != b.Offered || a.LimiterDropped != b.LimiterDropped || a.Accepted != b.Accepted {
		t.Fatalf("nondeterministic run: %+v vs %+v", a, b)
	}
	if len(a.StoreResults) != len(b.StoreResults) {
		t.Fatal("store count differs")
	}
	for i := range a.StoreResults {
		if a.StoreResults[i].RetainedBytes != b.StoreResults[i].RetainedBytes ||
			a.StoreResults[i].LookbackSec != b.StoreResults[i].LookbackSec {
			t.Fatalf("store %d nondeterministic", i)
		}
	}
}

// TestWholeSegmentEviction verifies the cap deletes oldest WHOLE segment files
// in creation order and never partially truncates a segment.
func TestWholeSegmentEviction(t *testing.T) {
	ms := model.MachineScenario{
		Machine: model.MachineConfig{
			ID: "t-evict", Hostname: "t-evict", Role: "test", Zone: "z", Profile: "test",
			VolumeBytes: 100 << 30, OtherUsedBytes: 1 << 30,
			DefaultLimit: model.LimitRule{IntervalSec: 10, Burst: 1_000_000},
			Stores: []model.StoreConfig{{
				ID: "default", Name: "s", Backend: "disk", Path: "/var/log/t",
				MaxUseBytes: 2 << 20, SegmentMaxBytes: 512 << 10, Default: true,
			}},
			Forward: model.ForwardConfig{Enabled: false},
		},
		Services: []model.ServiceSpec{{
			Name: "noisy", Display: "noisy", Archetype: model.ArchNoisy,
			BaseRate: 60, ByteMean: 140, Seed: 42,
		}},
	}
	res := RunMachine(ms)
	if !res.ReconcileOK {
		t.Fatalf("reconcile failed: %+v", res.ReconcileMismatches)
	}
	st := res.StoreResults[0]
	if st.EvictedEvents == 0 || len(st.RemovedSegments) == 0 {
		t.Fatalf("expected eviction, evictedEvents=%d removed=%d retained=%d",
			st.EvictedEvents, len(st.RemovedSegments), st.RetainedBytes)
	}
	var maxRemovedID int
	minLiveID := int(^uint(0) >> 1)
	for _, seg := range st.RemovedSegments {
		if seg.EndReason != "evicted" {
			t.Fatalf("removed segment reason = %q, want evicted", seg.EndReason)
		}
		if seg.ID > maxRemovedID {
			maxRemovedID = seg.ID
		}
	}
	for _, seg := range st.Segments {
		if seg.ID < minLiveID {
			minLiveID = seg.ID
		}
	}
	if len(st.Segments) > 0 && maxRemovedID >= minLiveID {
		t.Fatalf("eviction did not remove strictly oldest segments: maxRemoved=%d minLive=%d",
			maxRemovedID, minLiveID)
	}
	// Retained set is bounded by cap plus at most one open segment.
	if st.RetainedBytes > st.Config.MaxUseBytes+st.Config.SegmentMaxBytes+4096 {
		t.Fatalf("retained %d exceeds cap+segment slack %d", st.RetainedBytes,
			st.Config.MaxUseBytes+st.Config.SegmentMaxBytes)
	}
	t.Logf("evicted %d segments / %d events; live %d segments; lookback %.1fh",
		len(st.RemovedSegments), st.EvictedEvents, len(st.Segments), float64(st.LookbackSec)/3600)
}

// TestMemoryRebootWipeAndDiskSurvive checks that a reboot wipes the volatile
// store but leaves the disk store's history intact.
func TestMemoryRebootWipeAndDiskSurvive(t *testing.T) {
	ms := model.MachineScenario{
		Machine: model.MachineConfig{
			ID: "t-reboot", Hostname: "t-reboot", Role: "test", Zone: "z", Profile: "test",
			VolumeBytes: 100 << 30, OtherUsedBytes: 1 << 30,
			DefaultLimit: model.LimitRule{IntervalSec: 30, Burst: 100000},
			Stores: []model.StoreConfig{
				{ID: "volatile", Name: "tmpfs", Backend: "memory", Path: "/run/log/t",
					MaxUseBytes: 64 << 20, SegmentMaxBytes: 8 << 20,
					Services: []string{"mem-svc"}},
				{ID: "disk", Name: "disk", Backend: "disk", Path: "/var/log/t",
					MaxUseBytes: 1 << 30, SegmentMaxBytes: 64 << 20, Default: true},
			},
			Forward:    model.ForwardConfig{Enabled: false},
			RebootsSec: []int64{50000},
		},
		Services: []model.ServiceSpec{
			{Name: "mem-svc", Display: "mem-svc", Archetype: model.ArchNoisy, BaseRate: 25, ByteMean: 120, Seed: 7},
			{Name: "disk-svc", Display: "disk-svc", Archetype: model.ArchNormal, BaseRate: 5, ByteMean: 120, Seed: 8},
		},
	}
	res := RunMachine(ms)
	if !res.ReconcileOK {
		t.Fatalf("reconcile failed: %+v", res.ReconcileMismatches)
	}
	if len(res.Reboots) != 1 || res.Reboots[0].AtSec != 50000 {
		t.Fatalf("reboot record wrong: %+v", res.Reboots)
	}
	var mem, disk *StoreResult
	for i := range res.StoreResults {
		switch res.StoreResults[i].Config.ID {
		case "volatile":
			mem = &res.StoreResults[i]
		case "disk":
			disk = &res.StoreResults[i]
		}
	}
	if mem == nil || disk == nil {
		t.Fatal("missing stores")
	}
	if mem.WipedEvents == 0 {
		t.Fatalf("memory store was not wiped on reboot: %+v", mem)
	}
	wiped := false
	for _, seg := range mem.RemovedSegments {
		if seg.EndReason == "reboot-wipe" {
			wiped = true
		}
	}
	if !wiped {
		t.Fatal("memory store has no reboot-wiped segments")
	}
	if disk.WipedEvents != 0 {
		t.Fatalf("disk store must survive reboot, wiped=%d", disk.WipedEvents)
	}
	if disk.OldestStartSec > 50000 || disk.NewestEndSec < 50000 {
		t.Fatalf("disk coverage does not span reboot: oldest=%d newest=%d reboot=50000",
			disk.OldestStartSec, disk.NewestEndSec)
	}
}

func min3(n int) int {
	if n < 3 {
		return n
	}
	return 3
}
