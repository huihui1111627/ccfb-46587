package analyze

import (
	"testing"

	"logsim/internal/model"
	"logsim/internal/scenario"
	"logsim/internal/sim"
)

func TestFormatCountUnits(t *testing.T) {
	cases := map[int64]string{
		0: "0", 999: "999", 1000: "1.0K", 530975: "531.0K",
		209634620: "209.6M", 1_500_000_000: "1.5B",
	}
	for in, want := range cases {
		if got := FormatCount(in); got != want {
			t.Errorf("FormatCount(%d) = %q, want %q", in, got, want)
		}
	}
}

// TestNaiveDiskCheckMissesRetention proves the disk-free-space strawman stays
// healthy on a machine whose tiny log cap only retains a few hours.
func TestNaiveDiskCheckMissesRetention(t *testing.T) {
	fleet := scenario.GenerateFleet()
	results := sim.RunFleet(fleet)

	found := false
	for i, ms := range fleet.Machines {
		if ms.Machine.Profile != "tiny-disk" {
			continue
		}
		chk := CheckMachine(ms, results[i])
		if chk.Naive.Flagged {
			continue // the disk-pressure tiny-disk host is intentionally near-full
		}
		hasRetention := false
		for _, is := range chk.Issues {
			if is.Rule == RuleRetentionShort {
				hasRetention = true
			}
		}
		if !hasRetention || !chk.OurRisk {
			t.Fatalf("tiny-disk %s: expected retention_short + ourRisk, issues=%+v",
				ms.Machine.ID, chk.Issues)
		}
		if chk.Naive.Flagged || chk.Naive.FreePct < 50 {
			t.Fatalf("naive check should see ample free space on %s: %+v", ms.Machine.ID, chk.Naive)
		}
		found = true
	}
	if !found {
		t.Fatal("no non-pressure tiny-disk machine found")
	}

	// A genuinely full filesystem is still flagged by the naive rule.
	full := model.MachineConfig{VolumeBytes: 20 << 30, OtherUsedBytes: 19 << 30}
	v := NaiveDiskCheck(full, &sim.MachineResult{})
	if !v.Flagged {
		t.Fatal("naive check should flag a nearly full volume")
	}
}

// TestRecommendationReplayFixesFleet runs the full recommend+replay pipeline
// and asserts the headline guarantees on the synthetic fleet.
func TestRecommendationReplayFixesFleet(t *testing.T) {
	fleet := scenario.GenerateFleet()
	base := sim.RunFleet(fleet)
	rows := FleetCompare(fleet, base)

	var dropAfter, headBefore, headAfter, critAfter int64
	for _, row := range rows {
		dropAfter += row.Diff.DroppedAfter
		headBefore += row.Diff.HeadRetainedBefore
		headAfter += row.Diff.HeadRetainedAfter
		critAfter += int64(row.CriticalAfter)
		if row.Diff.DroppedAfter != 0 {
			t.Errorf("%s still has %d limiter drops after recommendation", row.MachineID, row.Diff.DroppedAfter)
		}
	}
	if dropAfter != 0 {
		t.Fatalf("recommended configs should eliminate all limiter drops, got %d", dropAfter)
	}
	if headAfter <= headBefore*5 {
		t.Fatalf("critical head retention did not improve enough: before=%d after=%d", headBefore, headAfter)
	}
	t.Logf("fleet critical-head retained: %d -> %d; residual critical issues=%d", headBefore, headAfter, critAfter)
	if critAfter != 0 {
		t.Fatalf("no critical issues should remain after recommendation, got %d", critAfter)
	}
}

// TestMemoryMachineRecommendationKeepsFullHead checks a memory-box host on a
// normal-sized volume: the recommended disk + isolated critical store must
// retain 100% of the incident head and zero drops.
func TestMemoryMachineRecommendationKeepsFullHead(t *testing.T) {
	fleet := scenario.GenerateFleet()
	base := sim.RunFleet(fleet)
	for i, ms := range fleet.Machines {
		if ms.Machine.Profile != "memory-box" || ms.Machine.VolumeBytes < 50<<30 {
			continue
		}
		cmp := CompareOne(ms, base[i])
		d := cmp.Diff
		if d.DroppedAfter != 0 {
			t.Fatalf("%s drops after rec = %d", ms.Machine.ID, d.DroppedAfter)
		}
		if d.HeadRetainedAfter != d.HeadOffered {
			t.Fatalf("%s head retained %d / offered %d (before %d)",
				ms.Machine.ID, d.HeadRetainedAfter, d.HeadOffered, d.HeadRetainedBefore)
		}
		if d.WipedEventsAfter != 0 {
			t.Fatalf("%s still has reboot-wiped events after rec: %d", ms.Machine.ID, d.WipedEventsAfter)
		}
		if cmp.CheckAfter.CriticalCount != 0 {
			t.Fatalf("%s residual critical issues after rec: %+v", ms.Machine.ID, cmp.CheckAfter.Issues)
		}
		return
	}
	t.Fatal("no suitable memory-box machine found")
}
