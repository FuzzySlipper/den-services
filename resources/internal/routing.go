package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	RouterWorkSource   = "router"
	routerExpiredNote  = "Router lease expired before heartbeat."
	defaultRouteSlots  = 1
	defaultRouteJobs   = 8
	defaultRoutePrio   = 50
	defaultRouteMaxCPU = 75.0
)

// HostRouting declares how the central router may schedule ad-hoc work on a
// host. Nil means the host is not part of the automatic routing pool.
type HostRouting struct {
	Enabled              bool             `json:"enabled"`
	Priority             int              `json:"priority"`
	MaxSlots             int              `json:"max_slots"`
	Jobs                 int              `json:"jobs"`
	MaxCPUPercent        *float64         `json:"max_cpu_percent,omitempty"`
	MaxGPUPercent        *float64         `json:"max_gpu_percent,omitempty"`
	RequireComfyIdle     bool             `json:"require_comfy_idle,omitempty"`
	RequireExclusiveIdle bool             `json:"require_exclusive_idle,omitempty"`
	Capabilities         []string         `json:"capabilities"`
	Transport            RoutingTransport `json:"transport"`
}

// RoutingTransport tells clients how to sync files and invoke commands on a
// leased worker. The service never executes SSH itself; it only stores and
// hands back this typed descriptor.
type RoutingTransport struct {
	Kind           string   `json:"kind"` // colab or lan
	SSH            []string `json:"ssh"`
	RemoteRoot     string   `json:"remote_root"`
	NFSSourceRoot  string   `json:"nfs_source_root,omitempty"`
	SyncEnginePair bool     `json:"sync_engine_pair,omitempty"`
}

// UpdateRoutingRequest is the body of PUT /v1/resources/hosts/{host_id}/routing.
type UpdateRoutingRequest struct {
	Routing      *HostRouting `json:"routing,omitempty"`
	ClearRouting bool         `json:"clear_routing,omitempty"`
	Drained      *bool        `json:"drained,omitempty"`
}

// DrainHostRequest is the body of POST /v1/resources/hosts/{host_id}/drain.
type DrainHostRequest struct {
	Drained bool `json:"drained"`
}

// RouteWorkRequest asks the service to pick and atomically lease a worker from
// the configured routing pool.
type RouteWorkRequest struct {
	Title      string   `json:"title"`
	Owner      string   `json:"owner"`
	Project    string   `json:"project"`
	RepoKey    string   `json:"repo_key,omitempty"`
	Needs      []string `json:"needs,omitempty"`
	Host       string   `json:"host,omitempty"`
	TTLSeconds *float64 `json:"ttl_seconds,omitempty"`
	Note       string   `json:"note,omitempty"`
}

// RouteSkip explains why a pool host was not chosen for a route request.
type RouteSkip struct {
	Host   string `json:"host"`
	Reason string `json:"reason"`
}

// RouteWorkResponse reports the leased host and transport, or why no remote
// worker could take the job (so callers can fall back to local execution).
type RouteWorkResponse struct {
	Leased    bool              `json:"leased"`
	LeaseID   string            `json:"lease_id,omitempty"`
	Host      string            `json:"host,omitempty"`
	Jobs      int               `json:"jobs,omitempty"`
	Transport *RoutingTransport `json:"transport,omitempty"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Skipped   []RouteSkip       `json:"skipped"`
}

type routeTelemetry struct {
	CPUPercent *float64
	MaxGPU     *float64
}

func validateHostRouting(r *HostRouting) (*HostRouting, error) {
	if r == nil {
		return nil, nil
	}
	copyValue := *r
	if copyValue.Priority == 0 {
		copyValue.Priority = defaultRoutePrio
	}
	if copyValue.Priority < 1 || copyValue.Priority > 999 {
		return nil, validationFailed("routing.priority must be between 1 and 999")
	}
	if copyValue.MaxSlots == 0 {
		copyValue.MaxSlots = defaultRouteSlots
	}
	if copyValue.MaxSlots < 1 || copyValue.MaxSlots > 64 {
		return nil, validationFailed("routing.max_slots must be between 1 and 64")
	}
	if copyValue.Jobs == 0 {
		copyValue.Jobs = defaultRouteJobs
	}
	if copyValue.Jobs < 1 || copyValue.Jobs > 256 {
		return nil, validationFailed("routing.jobs must be between 1 and 256")
	}
	if copyValue.MaxCPUPercent != nil {
		v := *copyValue.MaxCPUPercent
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 100 {
			return nil, validationFailed("routing.max_cpu_percent must be between 1 and 100")
		}
	}
	if copyValue.MaxGPUPercent != nil {
		v := *copyValue.MaxGPUPercent
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
			return nil, validationFailed("routing.max_gpu_percent must be between 0 and 100")
		}
	}
	copyValue.Capabilities = dedupeTrimmed(copyValue.Capabilities)
	copyValue.Transport.Kind = strings.TrimSpace(copyValue.Transport.Kind)
	switch copyValue.Transport.Kind {
	case "colab", "lan":
	default:
		return nil, validationFailed("routing.transport.kind must be colab or lan")
	}
	copyValue.Transport.SSH = nonNil(copyValue.Transport.SSH)
	if len(copyValue.Transport.SSH) == 0 {
		return nil, validationFailed("routing.transport.ssh requires at least one ssh argument")
	}
	copyValue.Transport.RemoteRoot = strings.TrimSpace(copyValue.Transport.RemoteRoot)
	if copyValue.Transport.RemoteRoot == "" {
		return nil, validationFailed("routing.transport.remote_root is required")
	}
	copyValue.Transport.NFSSourceRoot = strings.TrimSpace(copyValue.Transport.NFSSourceRoot)
	return &copyValue, nil
}

func dedupeTrimmed(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	return out
}

func parseRouteTelemetry(raw json.RawMessage) routeTelemetry {
	if len(raw) == 0 {
		return routeTelemetry{}
	}
	var snapshot struct {
		CPUPercent *float64 `json:"cpu_percent"`
		GPUs       []struct {
			Utilization *float64 `json:"utilization_percent"`
		} `json:"gpus"`
	}
	if json.Unmarshal(raw, &snapshot) != nil {
		return routeTelemetry{}
	}
	out := routeTelemetry{CPUPercent: snapshot.CPUPercent}
	for _, gpu := range snapshot.GPUs {
		if gpu.Utilization == nil {
			continue
		}
		if out.MaxGPU == nil || *gpu.Utilization > *out.MaxGPU {
			v := *gpu.Utilization
			out.MaxGPU = &v
		}
	}
	return out
}

type hostRouteEval struct {
	eligible   bool
	skipReason string
	slotsUsed  int
	cpuPercent float64
}

func (s *Service) evaluateHostForRoute(host *Host, activeWork []*Work, now time.Time, needs []string, repoKey string) hostRouteEval {
	r := host.Routing
	if r == nil {
		return hostRouteEval{eligible: false, skipReason: "not-in-pool"}
	}
	slotsUsed := 0
	repoConflict := false
	exclusiveBusyOwner := ""
	for _, w := range activeWork {
		if w.Host != host.ID || !w.State.IsActive() || w.Stale(now) {
			continue
		}
		if w.Source == RouterWorkSource {
			slotsUsed++
			if repoKey != "" && w.Project == repoKey {
				repoConflict = true
			}
		} else if w.State == WorkRunning && exclusiveBusyOwner == "" {
			exclusiveBusyOwner = firstNonEmpty(w.Owner, w.Source)
		}
	}

	if !r.Enabled {
		return hostRouteEval{eligible: false, skipReason: "routing-disabled", slotsUsed: slotsUsed}
	}
	if host.Drained {
		return hostRouteEval{eligible: false, skipReason: "drained", slotsUsed: slotsUsed}
	}
	stale := host.SampledAt == nil || now.Sub(*host.SampledAt) > s.staleAfter
	if stale || host.Error != "" {
		return hostRouteEval{eligible: false, skipReason: "stale-or-unknown", slotsUsed: slotsUsed}
	}
	if len(needs) > 0 {
		capSet := make(map[string]bool, len(r.Capabilities))
		for _, c := range r.Capabilities {
			capSet[c] = true
		}
		for _, need := range needs {
			if !capSet[need] {
				return hostRouteEval{eligible: false, skipReason: "missing-capability:" + need, slotsUsed: slotsUsed}
			}
		}
	}
	if r.RequireExclusiveIdle && exclusiveBusyOwner != "" {
		return hostRouteEval{eligible: false, skipReason: "active-work:" + exclusiveBusyOwner, slotsUsed: slotsUsed}
	}
	if r.RequireComfyIdle {
		sawComfy := false
		for _, app := range host.Apps {
			if app.Kind != "comfy" {
				continue
			}
			sawComfy = true
			if now.Sub(app.CheckedAt) > s.staleAfter {
				return hostRouteEval{eligible: false, skipReason: "comfy-stale", slotsUsed: slotsUsed}
			}
			if !app.Online || app.Error != nil || app.Running == nil || app.Queued == nil {
				return hostRouteEval{eligible: false, skipReason: "comfy-unknown", slotsUsed: slotsUsed}
			}
			if *app.Running > 0 || *app.Queued > 0 {
				return hostRouteEval{
					eligible:   false,
					skipReason: fmt.Sprintf("comfy-busy(%dr/%dq)", *app.Running, *app.Queued),
					slotsUsed:  slotsUsed,
				}
			}
		}
		if !sawComfy {
			return hostRouteEval{eligible: false, skipReason: "comfy-unknown", slotsUsed: slotsUsed}
		}
	}

	tel := parseRouteTelemetry(host.Telemetry)
	cpu := 0.0
	if tel.CPUPercent != nil {
		cpu = *tel.CPUPercent
	}
	maxCPU := defaultRouteMaxCPU
	if r.MaxCPUPercent != nil {
		maxCPU = *r.MaxCPUPercent
	}
	if cpu > maxCPU {
		return hostRouteEval{
			eligible:   false,
			skipReason: fmt.Sprintf("cpu-high(%.0f%%>%.0f%%)", cpu, maxCPU),
			slotsUsed:  slotsUsed,
			cpuPercent: cpu,
		}
	}
	if r.MaxGPUPercent != nil && tel.MaxGPU != nil && *tel.MaxGPU > *r.MaxGPUPercent {
		return hostRouteEval{
			eligible:   false,
			skipReason: fmt.Sprintf("gpu-busy(%.0f%%>%.0f%%)", *tel.MaxGPU, *r.MaxGPUPercent),
			slotsUsed:  slotsUsed,
			cpuPercent: cpu,
		}
	}
	if repoConflict {
		return hostRouteEval{eligible: false, skipReason: "repo-busy", slotsUsed: slotsUsed, cpuPercent: cpu}
	}
	if slotsUsed >= r.MaxSlots {
		return hostRouteEval{
			eligible:   false,
			skipReason: fmt.Sprintf("slots-full(%d/%d)", slotsUsed, r.MaxSlots),
			slotsUsed:  slotsUsed,
			cpuPercent: cpu,
		}
	}
	return hostRouteEval{eligible: true, slotsUsed: slotsUsed, cpuPercent: cpu}
}

// UpdateHostRouting sets or clears a host's routing policy and/or drain flag.
func (s *Service) UpdateHostRouting(ctx context.Context, id string, request UpdateRoutingRequest) (HostResponse, error) {
	if request.ClearRouting && request.Routing != nil {
		return HostResponse{}, validationFailed("send either routing or clear_routing, not both")
	}
	validated, err := validateHostRouting(request.Routing)
	if err != nil {
		return HostResponse{}, err
	}
	now := s.now().UTC()
	var saved *Host
	var activeWork []*Work
	err = s.inTx(ctx, func(tx *Tx) error {
		host, err := requireHost(tx, id)
		if err != nil {
			return err
		}
		if request.ClearRouting {
			host.Routing = nil
		} else if validated != nil {
			host.Routing = validated
		}
		if request.Drained != nil {
			host.Drained = *request.Drained
		}
		host.UpdatedAt = now
		if err := tx.PutHost(host); err != nil {
			return err
		}
		activeWork, err = tx.ListWork(WorkFilter{ActiveOnly: true, Host: id})
		if err != nil {
			return err
		}
		saved = host
		return nil
	})
	if err != nil {
		return HostResponse{}, err
	}
	return s.hostResponse(saved, activeWork, now), nil
}

// DrainHost pauses or resumes automatic routing for a registered host.
func (s *Service) DrainHost(ctx context.Context, id string, request DrainHostRequest) (HostResponse, error) {
	drained := request.Drained
	return s.UpdateHostRouting(ctx, id, UpdateRoutingRequest{Drained: &drained})
}

// RouteWork picks the highest-priority eligible pool host and atomically
// creates a running router work lease in SQLite.
func (s *Service) RouteWork(ctx context.Context, request RouteWorkRequest) (RouteWorkResponse, error) {
	ttlSeconds := float64(DefaultTTLSeconds)
	if request.TTLSeconds != nil {
		ttlSeconds = *request.TTLSeconds
	}
	if ttlSeconds <= 0 || math.IsInf(ttlSeconds, 0) || math.IsNaN(ttlSeconds) {
		return RouteWorkResponse{}, validationFailed("a positive ttl_seconds is required")
	}
	ttl := time.Duration(ttlSeconds * float64(time.Second))
	needs := dedupeTrimmed(request.Needs)
	repoKey := firstNonEmpty(strings.TrimSpace(request.RepoKey), strings.TrimSpace(request.Project))
	onlyHost := strings.TrimSpace(request.Host)
	now := s.now().UTC()

	type candidate struct {
		host *Host
		eval hostRouteEval
	}

	var response RouteWorkResponse
	err := s.inTx(ctx, func(tx *Tx) error {
		hosts, err := tx.Hosts()
		if err != nil {
			return err
		}
		activeWork, err := tx.ListWork(WorkFilter{ActiveOnly: true})
		if err != nil {
			return err
		}
		// Finalize expired router leases before reclaiming their slots so a
		// delayed heartbeat can never revive a lease whose slot was reassigned.
		for _, w := range activeWork {
			if w.Source == RouterWorkSource && w.Stale(now) {
				applyWorkState(w, WorkCancelled, now)
				w.Note = strings.TrimSpace(w.Note + " " + routerExpiredNote)
				if err := tx.PutWork(w); err != nil {
					return err
				}
			}
		}

		skipped := []RouteSkip{}
		candidates := []candidate{}
		matchedOnly := false
		for _, host := range hosts {
			if onlyHost != "" && host.ID != onlyHost {
				continue
			}
			matchedOnly = true
			if host.Routing == nil {
				if onlyHost != "" {
					skipped = append(skipped, RouteSkip{Host: host.ID, Reason: "not-in-pool"})
				}
				continue
			}
			eval := s.evaluateHostForRoute(host, activeWork, now, needs, repoKey)
			if !eval.eligible {
				skipped = append(skipped, RouteSkip{Host: host.ID, Reason: eval.skipReason})
				continue
			}
			candidates = append(candidates, candidate{host: host, eval: eval})
		}

		if onlyHost != "" && !matchedOnly {
			return notFound(ErrHostNotFound, "host_not_found", onlyHost)
		}

		if len(candidates) == 0 {
			reason := "no_eligible_worker"
			if len(skipped) == 0 {
				reason = "no_pool_hosts"
			}
			response = RouteWorkResponse{Leased: false, Reason: reason, Skipped: skipped}
			return nil
		}

		// Spread across idle hosts first (fewest active router slots), then
		// configured priority tier, then measured CPU load, then host ID.
		slices.SortFunc(candidates, func(a, b candidate) int {
			if a.eval.slotsUsed != b.eval.slotsUsed {
				return a.eval.slotsUsed - b.eval.slotsUsed
			}
			if a.host.Routing.Priority != b.host.Routing.Priority {
				return a.host.Routing.Priority - b.host.Routing.Priority
			}
			if a.eval.cpuPercent < b.eval.cpuPercent {
				return -1
			}
			if a.eval.cpuPercent > b.eval.cpuPercent {
				return 1
			}
			return strings.Compare(a.host.ID, b.host.ID)
		})

		chosen := candidates[0].host
		work := &Work{
			ID:        uuid.NewString(),
			Host:      chosen.ID,
			Source:    RouterWorkSource,
			Title:     firstNonEmpty(strings.TrimSpace(request.Title), "Routed work"),
			Owner:     firstNonEmpty(strings.TrimSpace(request.Owner), "build-spread"),
			Project:   repoKey,
			Resources: []string{},
			Note:      strings.TrimSpace(request.Note),
			TTL:       ttl,
			CreatedAt: now,
		}
		applyWorkState(work, WorkRunning, now)
		if err := tx.PutWork(work); err != nil {
			return err
		}
		transportCopy := chosen.Routing.Transport
		expires := work.ExpiresAt
		response = RouteWorkResponse{
			Leased:    true,
			LeaseID:   work.ID,
			Host:      chosen.ID,
			Jobs:      chosen.Routing.Jobs,
			Transport: &transportCopy,
			ExpiresAt: &expires,
			Skipped:   skipped,
		}
		return nil
	})
	return response, err
}
