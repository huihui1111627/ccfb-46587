// Package web serves the logsim dashboard and JSON API. All frontend assets
// are embedded into the binary so `go run ./cmd/logsim serve` is self-contained.
package web

import (
	"embed"
	"encoding/json"
	"net/http"
	"sort"
	"sync"

	"logsim/internal/analyze"
	"logsim/internal/model"
	"logsim/internal/sim"
)

//go:embed assets/index.html assets/app.js assets/styles.css
var assets embed.FS

// Server holds the immutable baseline fleet and lazily computed comparisons.
type Server struct {
	fleet   *model.Fleet
	results []*sim.MachineResult
	checks  []analyze.MachineCheck
	mux     *http.ServeMux

	mu           sync.Mutex
	recCache     map[string]analyze.MachineCompare
	fleetCmp     []analyze.FleetCompareRow
	fleetCmpDone bool
}

// NewServer builds the HTTP server state from an already-simulated fleet.
func NewServer(fleet *model.Fleet, results []*sim.MachineResult, checks []analyze.MachineCheck) *Server {
	s := &Server{
		fleet: fleet, results: results, checks: checks,
		recCache: map[string]analyze.MachineCompare{},
	}
	s.mux = s.buildMux()
	// Warm the fleet-wide recommendation replay in the background.
	go s.ensureFleetCompare()
	return s
}

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, assets, "assets/app.js")
	})
	mux.HandleFunc("GET /styles.css", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, assets, "assets/styles.css")
	})
	mux.HandleFunc("GET /api/meta", s.handleMeta)
	mux.HandleFunc("GET /api/fleet", s.handleFleet)
	mux.HandleFunc("GET /api/checks", s.handleChecks)
	mux.HandleFunc("GET /api/machines/{id}", s.handleMachine)
	mux.HandleFunc("POST /api/simulate", s.handleSimulate)
	mux.HandleFunc("GET /api/recommend/{id}", s.handleRecommend)
	mux.HandleFunc("GET /api/compare/fleet", s.handleFleetCompare)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	s.mux = mux
	return mux
}

// ListenAndServe starts the HTTP server.
func (s *Server) ListenAndServe(addr string) error {
	return http.ListenAndServe(addr, s.mux)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := assets.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *Server) machineIndex(id string) int {
	for i := range s.fleet.Machines {
		if s.fleet.Machines[i].Machine.ID == id {
			return i
		}
	}
	return -1
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	svcCount := 0
	for _, m := range s.fleet.Machines {
		svcCount += len(m.Services)
	}
	writeJSON(w, map[string]any{
		"seed":               s.fleet.Seed,
		"generatedAt":        s.fleet.GeneratedAt,
		"machines":           len(s.fleet.Machines),
		"services":           svcCount,
		"horizonSec":         model.HorizonSec,
		"horizonHours":       model.HorizonSec / 3600,
		"incidentStartSec":   model.IncidentStartSec,
		"incidentStartHours": model.IncidentStartSec / 3600,
		"headSec":            model.HeadSec,
		"headMinutes":        model.HeadSec / 60,
		"cellSec":            model.CellSec,
		"baseTime":           model.BaseTime.Format("2006-01-02 15:04 MST"),
	})
}

type fleetRow struct {
	ID            string               `json:"id"`
	Hostname      string               `json:"hostname"`
	Role          string               `json:"role"`
	Zone          string               `json:"zone"`
	Profile       string               `json:"profile"`
	Services      int                  `json:"services"`
	DefaultLimit  model.LimitRule      `json:"defaultLimit"`
	StoreBackends []string             `json:"storeBackends"`
	StoreCapsMB   []int64              `json:"storeCapsMB"`
	ForwardRate   int64                `json:"forwardRate"`
	Reboots       []int64              `json:"reboots"`
	VolumeGB      int64                `json:"volumeGB"`
	Offered       int64                `json:"offered"`
	Dropped       int64                `json:"dropped"`
	Accepted      int64                `json:"accepted"`
	DropRatio     float64              `json:"dropRatio"`
	HeadOffered   int64                `json:"headOffered"`
	HeadDropped   int64                `json:"headDropped"`
	HeadRetained  int64                `json:"headRetained"`
	MinLookbackH  float64              `json:"minLookbackH"`
	MaxFwdQueue   int64                `json:"maxFwdQueue"`
	MaxFwdLagSec  int64                `json:"maxFwdLagSec"`
	FwdDropped    int64                `json:"fwdDropped"`
	ReconcileOK   bool                 `json:"reconcileOk"`
	IssueTotal    int                  `json:"issueTotal"`
	CriticalCount int                  `json:"criticalCount"`
	HighCount     int                  `json:"highCount"`
	MediumCount   int                  `json:"mediumCount"`
	NaiveFlagged  bool                 `json:"naiveFlagged"`
	NaiveFreePct  float64              `json:"naiveFreePct"`
	OurRisk       bool                 `json:"ourRisk"`
	TopRules      []string             `json:"topRules"`
	Naive         analyze.NaiveVerdict `json:"naive"`
}

func (s *Server) handleFleet(w http.ResponseWriter, r *http.Request) {
	rows := make([]fleetRow, 0, len(s.fleet.Machines))
	var sumOff, sumDrop, sumAcc int64
	ruleCounts := map[string]int{}
	naiveFlagged, ourFlagged, missed := 0, 0, 0
	for i, ms := range s.fleet.Machines {
		res := s.results[i]
		chk := s.checks[i]
		row := fleetRow{
			ID: ms.Machine.ID, Hostname: ms.Machine.Hostname, Role: ms.Machine.Role,
			Zone: ms.Machine.Zone, Profile: ms.Machine.Profile, Services: len(ms.Services),
			DefaultLimit: ms.Machine.DefaultLimit, ForwardRate: ms.Machine.Forward.RatePerSec,
			Reboots: ms.Machine.RebootsSec, VolumeGB: ms.Machine.VolumeBytes / (1 << 30),
			Offered: res.Offered, Dropped: res.LimiterDropped, Accepted: res.Accepted,
			HeadOffered: res.HeadOffered, HeadDropped: res.HeadDropped,
			MaxFwdQueue: res.Forward.MaxQueue, MaxFwdLagSec: res.Forward.MaxLagSec,
			FwdDropped: res.Forward.QueueDropped, ReconcileOK: res.ReconcileOK,
			IssueTotal: len(chk.Issues), CriticalCount: chk.CriticalCount, HighCount: chk.HighCount,
			MediumCount: chk.MediumCount, NaiveFlagged: chk.Naive.Flagged,
			NaiveFreePct: chk.Naive.FreePct, OurRisk: chk.OurRisk, Naive: chk.Naive,
		}
		if res.Offered > 0 {
			row.DropRatio = float64(res.LimiterDropped) / float64(res.Offered)
		}
		var minLB int64 = -1
		for _, st := range res.StoreResults {
			row.StoreBackends = append(row.StoreBackends, st.Config.Backend)
			row.StoreCapsMB = append(row.StoreCapsMB, st.Config.MaxUseBytes/(1<<20))
			row.HeadRetained += sumHead(st.HeadCriticalRetained)
			if minLB < 0 || st.LookbackSec < minLB {
				minLB = st.LookbackSec
			}
		}
		if minLB >= 0 {
			row.MinLookbackH = float64(minLB) / 3600
		}
		seen := map[string]bool{}
		for _, is := range chk.Issues {
			ruleCounts[is.Rule]++
			if !seen[is.Rule] {
				seen[is.Rule] = true
				row.TopRules = append(row.TopRules, is.Rule)
			}
		}
		sort.Strings(row.TopRules)
		rows = append(rows, row)

		sumOff += res.Offered
		sumDrop += res.LimiterDropped
		sumAcc += res.Accepted
		if chk.Naive.Flagged {
			naiveFlagged++
		}
		if chk.OurRisk {
			ourFlagged++
		}
		if chk.OurRisk && !chk.Naive.Flagged {
			missed++
		}
	}
	writeJSON(w, map[string]any{
		"rows": rows,
		"summary": map[string]any{
			"offered": sumOff, "dropped": sumDrop, "accepted": sumAcc,
			"dropRatio":    ratio(sumDrop, sumOff),
			"ruleCounts":   ruleCounts,
			"naiveFlagged": naiveFlagged, "ourFlagged": ourFlagged, "missedByNaive": missed,
			"machines": len(rows), "services": svcCount(s.fleet),
		},
	})
}

func (s *Server) handleChecks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"checks": s.checks})
}

func (s *Server) handleMachine(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	i := s.machineIndex(id)
	if i < 0 {
		writeErr(w, 404, "machine not found: "+id)
		return
	}
	writeJSON(w, map[string]any{
		"result": s.results[i],
		"check":  s.checks[i],
	})
}

type simulateRequest struct {
	MachineID string              `json:"machineId"`
	Config    model.MachineConfig `json:"config"`
}

func (s *Server) handleSimulate(w http.ResponseWriter, r *http.Request) {
	var req simulateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad JSON: "+err.Error())
		return
	}
	i := s.machineIndex(req.MachineID)
	if i < 0 {
		writeErr(w, 404, "machine not found: "+req.MachineID)
		return
	}
	ms := s.fleet.Machines[i]
	// The posted config is the machine configuration; services stay the same.
	ms.Machine = req.Config
	res := sim.RunMachine(ms)
	chk := analyze.CheckMachine(ms, res)
	writeJSON(w, map[string]any{"result": res, "check": chk})
}

func (s *Server) handleRecommend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	i := s.machineIndex(id)
	if i < 0 {
		writeErr(w, 404, "machine not found: "+id)
		return
	}
	s.mu.Lock()
	cmp, ok := s.recCache[id]
	s.mu.Unlock()
	if !ok {
		cmp = analyze.CompareOne(s.fleet.Machines[i], s.results[i])
		s.mu.Lock()
		s.recCache[id] = cmp
		s.mu.Unlock()
	}
	writeJSON(w, cmp)
}

func (s *Server) ensureFleetCompare() {
	s.mu.Lock()
	if s.fleetCmpDone {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	rows := analyze.FleetCompare(s.fleet, s.results)
	s.mu.Lock()
	s.fleetCmp = rows
	s.fleetCmpDone = true
	s.mu.Unlock()
}

func (s *Server) handleFleetCompare(w http.ResponseWriter, r *http.Request) {
	s.ensureFleetCompare()
	s.mu.Lock()
	rows := s.fleetCmp
	done := s.fleetCmpDone
	s.mu.Unlock()
	if !done {
		writeErr(w, 503, "comparison still running")
		return
	}
	var totals analyze.MetricDiff
	for _, row := range rows {
		d := row.Diff
		totals.DroppedBefore += d.DroppedBefore
		totals.DroppedAfter += d.DroppedAfter
		totals.HeadOffered += d.HeadOffered
		totals.HeadDroppedBefore += d.HeadDroppedBefore
		totals.HeadDroppedAfter += d.HeadDroppedAfter
		totals.HeadRetainedBefore += d.HeadRetainedBefore
		totals.HeadRetainedAfter += d.HeadRetainedAfter
		totals.EvictedEventsBefore += d.EvictedEventsBefore
		totals.EvictedEventsAfter += d.EvictedEventsAfter
		totals.WipedEventsBefore += d.WipedEventsBefore
		totals.WipedEventsAfter += d.WipedEventsAfter
		totals.ForwardDropBefore += d.ForwardDropBefore
		totals.ForwardDropAfter += d.ForwardDropAfter
		totals.IssuesBefore += d.IssuesBefore
		totals.IssuesAfter += d.IssuesAfter
		totals.CriticalIssuesBefore += d.CriticalIssuesBefore
		totals.CriticalIssuesAfter += d.CriticalIssuesAfter
	}
	writeJSON(w, map[string]any{"rows": rows, "totals": totals})
}

func sumHead(m map[string]int64) int64 {
	var n int64
	for _, v := range m {
		n += v
	}
	return n
}

func ratio(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func svcCount(f *model.Fleet) int {
	n := 0
	for _, m := range f.Machines {
		n += len(m.Services)
	}
	return n
}
