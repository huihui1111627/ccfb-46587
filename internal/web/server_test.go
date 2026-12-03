package web

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"logsim/internal/analyze"
	"logsim/internal/model"
	"logsim/internal/scenario"
	"logsim/internal/sim"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	fleet := scenario.GenerateFleet()
	results := sim.RunFleet(fleet)
	checks := make([]analyze.MachineCheck, len(fleet.Machines))
	for i, ms := range fleet.Machines {
		checks[i] = analyze.CheckMachine(ms, results[i])
	}
	return NewServer(fleet, results, checks)
}

func getJSON(t *testing.T, s *Server, path string, v any) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET %s -> %d: %.400s", path, rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

func TestStaticAndMetaAndFleet(t *testing.T) {
	s := newTestServer(t)

	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "LogSim") {
		t.Fatalf("index page not served: code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/app.js", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "renderTimeChart") {
		t.Fatalf("app.js not served: code=%d", rec.Code)
	}

	var meta map[string]any
	getJSON(t, s, "/api/meta", &meta)
	if int(meta["machines"].(float64)) != 40 || int(meta["horizonHours"].(float64)) != 36 {
		t.Fatalf("bad meta: %v", meta)
	}

	var fleetResp struct {
		Rows    []map[string]any `json:"rows"`
		Summary map[string]any   `json:"summary"`
	}
	getJSON(t, s, "/api/fleet", &fleetResp)
	if len(fleetResp.Rows) != 40 {
		t.Fatalf("fleet rows = %d", len(fleetResp.Rows))
	}
	if fleetResp.Summary["missedByNaive"].(float64) < 1 {
		t.Fatal("expected naive-miss count > 0")
	}

	var checksResp struct {
		Checks []analyze.MachineCheck `json:"checks"`
	}
	getJSON(t, s, "/api/checks", &checksResp)
	if len(checksResp.Checks) != 40 {
		t.Fatalf("checks = %d", len(checksResp.Checks))
	}
}

func TestMachineDetailAndSimulate(t *testing.T) {
	s := newTestServer(t)

	var detail struct {
		Result struct {
			MachineID string              `json:"machineId"`
			Config    model.MachineConfig `json:"config"`
		} `json:"result"`
		Check analyze.MachineCheck `json:"check"`
	}
	getJSON(t, s, "/api/machines/m-01", &detail)
	if detail.Result.MachineID != "m-01" {
		t.Fatalf("unexpected machine: %s", detail.Result.MachineID)
	}
	if len(detail.Check.Issues) == 0 {
		t.Fatal("m-01 should have baseline issues")
	}

	// POST a config with a very tight default limit and expect fresh drops.
	cfg := detail.Result.Config
	cfg.DefaultLimit = model.LimitRule{IntervalSec: 10, Burst: 50}
	body, _ := json.Marshal(map[string]any{"machineId": "m-01", "config": cfg})
	req := httptest.NewRequest("POST", "/api/simulate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("simulate -> %d: %s", rec.Code, rec.Body.String()[:400])
	}
	var simResp struct {
		Result sim.MachineResult `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &simResp); err != nil {
		t.Fatal(err)
	}
	if simResp.Result.LimiterDropped <= 0 {
		t.Fatal("tight config should produce drops")
	}
	if !simResp.Result.ReconcileOK {
		t.Fatal("simulated run failed reconciliation")
	}
}

func TestRecommendAndFleetCompare(t *testing.T) {
	s := newTestServer(t)

	var cmp analyze.MachineCompare
	getJSON(t, s, "/api/recommend/m-01", &cmp)
	if cmp.After == nil || cmp.Recommendation.Config.ID == "" {
		t.Fatal("recommend payload missing after result/config")
	}
	if cmp.Diff.DroppedAfter != 0 {
		t.Fatalf("recommended m-01 drops after = %d", cmp.Diff.DroppedAfter)
	}
	if cmp.Diff.HeadRetainedAfter != cmp.Diff.HeadOffered {
		t.Fatalf("m-01 head not fully retained: %d/%d",
			cmp.Diff.HeadRetainedAfter, cmp.Diff.HeadOffered)
	}

	var fc struct {
		Rows   []analyze.FleetCompareRow `json:"rows"`
		Totals analyze.MetricDiff        `json:"totals"`
	}
	getJSON(t, s, "/api/compare/fleet", &fc)
	if len(fc.Rows) != 40 {
		t.Fatalf("compare rows = %d", len(fc.Rows))
	}
	if fc.Totals.DroppedAfter != 0 {
		t.Fatalf("fleet recommended drops after = %d", fc.Totals.DroppedAfter)
	}
	if fc.Totals.HeadRetainedAfter <= fc.Totals.HeadRetainedBefore {
		t.Fatal("head retention should improve fleet-wide")
	}
}
