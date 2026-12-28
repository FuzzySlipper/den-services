package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func pushTelemetry(t *testing.T, service *Service, hostID string, at time.Time, cpu float64, gpu *float64) {
	t.Helper()
	gpus := []map[string]any{}
	if gpu != nil {
		gpus = append(gpus, map[string]any{"name": "GPU0", "utilization_percent": *gpu})
	}
	raw, err := json.Marshal(map[string]any{
		"sampled_at":  float64(at.Unix()),
		"cpu_count":   16,
		"cpu_percent": cpu,
		"gpus":        gpus,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ReportTelemetry(context.Background(), hostID, TelemetryRequest{Telemetry: raw}); err != nil {
		t.Fatalf("ReportTelemetry(%s): %v", hostID, err)
	}
}

func setupRoutingPool(t *testing.T) (*Service, *fakeClock) {
	t.Helper()
	service, clock := newTestService(t)
	ctx := context.Background()

	// Register colab-build (rented, prio 10) and den-k8 (prio 20), plus configure den-nimo (30) and den-m5 (40).
	if _, err := service.RegisterHost(ctx, "colab-build", RegisterHostRequest{
		Name: "colab-build", Position: 0, Rented: ptr(true),
		Routing: &HostRouting{
			Enabled: true, Priority: 10, MaxSlots: 1, Jobs: 8,
			Capabilities: []string{"rust", "dotnet10"},
			Transport:    RoutingTransport{Kind: "colab", SSH: []string{"colab-build"}, RemoteRoot: "/home/agent/dev"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RegisterHost(ctx, "den-k8", RegisterHostRequest{
		Name: "den-k8", Position: 1,
		Routing: &HostRouting{
			Enabled: true, Priority: 20, MaxSlots: 2, Jobs: 8, MaxCPUPercent: ptr(75.0),
			RequireExclusiveIdle: true,
			Capabilities:         []string{"rust", "dotnet10", "engine-test-host", "lan"},
			Transport: RoutingTransport{
				Kind: "lan", SSH: []string{"den-k8"}, RemoteRoot: "/home/agent/.local/state/den-work", NFSSourceRoot: "/mnt/den-agents",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		id   string
		prio int
	}{{"den-nimo", 30}, {"den-m5", 40}} {
		if _, err := service.UpdateHostRouting(ctx, spec.id, UpdateRoutingRequest{
			Routing: &HostRouting{
				Enabled: true, Priority: spec.prio, MaxSlots: 2, Jobs: 12,
				MaxCPUPercent: ptr(45.0), MaxGPUPercent: ptr(25.0),
				RequireComfyIdle: true, RequireExclusiveIdle: true,
				Capabilities: []string{"rust", "dotnet10", "engine-test-host", "lan"},
				Transport: RoutingTransport{
					Kind: "lan", SSH: []string{spec.id}, RemoteRoot: "/home/agent/.local/state/den-work", SyncEnginePair: true,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	now := clock.Now()
	pushTelemetry(t, service, "colab-build", now, 5, nil)
	pushTelemetry(t, service, "den-k8", now, 10, ptr(0.0))
	pushTelemetry(t, service, "den-nimo", now, 2, ptr(0.0))
	pushTelemetry(t, service, "den-m5", now, 1, ptr(0.0))
	return service, clock
}

func TestRouteWorkPrioritySpreadingAndCapabilities(t *testing.T) {
	service, _ := setupRoutingPool(t)
	ctx := context.Background()

	// 1. Plain Rust job picks colab-build (priority 10).
	r1, err := service.RouteWork(ctx, RouteWorkRequest{
		Title: "cargo test", Owner: "agent-a", Project: "rusty-parahuman", Needs: []string{"rust"},
	})
	if err != nil || !r1.Leased || r1.Host != "colab-build" || r1.LeaseID == "" || r1.Jobs != 8 {
		t.Fatalf("r1 = %+v, %v", r1, err)
	}

	// 2. Concurrent Rust job spreads to den-k8 (colab-build is at 1/1 slots).
	r2, err := service.RouteWork(ctx, RouteWorkRequest{
		Title: "cargo clippy", Owner: "agent-b", Project: "rusty-engine", Needs: []string{"rust"},
	})
	if err != nil || !r2.Leased || r2.Host != "den-k8" {
		t.Fatalf("r2 = %+v, %v", r2, err)
	}

	// 3. Third concurrent job requiring engine-test-host spreads to idle den-nimo (0 slots < den-k8's 1 slot).
	r3, err := service.RouteWork(ctx, RouteWorkRequest{
		Title: "dotnet test", Owner: "agent-c", Project: "worlds-chaos", Needs: []string{"dotnet10", "engine-test-host"},
	})
	if err != nil || !r3.Leased || r3.Host != "den-nimo" || r3.Jobs != 12 {
		t.Fatalf("r3 = %+v, %v", r3, err)
	}

	// 4. Same repo_key on den-nimo does not collide; spreads to den-m5.
	r4, err := service.RouteWork(ctx, RouteWorkRequest{
		Title: "dotnet test 2", Owner: "agent-d", Project: "worlds-chaos", RepoKey: "worlds-chaos", Needs: []string{"engine-test-host"},
	})
	if err != nil || !r4.Leased || r4.Host != "den-m5" {
		t.Fatalf("r4 = %+v, %v", r4, err)
	}

	// Checkout r1 frees colab-build so next Rust job returns to priority 10.
	if _, err := service.UpdateWork(ctx, r1.LeaseID, WorkUpdateRequest{State: ptr("completed")}); err != nil {
		t.Fatal(err)
	}
	r5, err := service.RouteWork(ctx, RouteWorkRequest{
		Title: "cargo check", Owner: "agent-e", Project: "rusty-parahuman", Needs: []string{"rust"},
	})
	if err != nil || !r5.Leased || r5.Host != "colab-build" {
		t.Fatalf("r5 = %+v, %v", r5, err)
	}
}

func TestRouteWorkGuardsComfyGPUDrainAndStaleWork(t *testing.T) {
	service, clock := setupRoutingPool(t)
	ctx := context.Background()

	// Drain colab-build and den-k8 so routing must consider Halos.
	if _, err := service.DrainHost(ctx, "colab-build", DrainHostRequest{Drained: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.DrainHost(ctx, "den-k8", DrainHostRequest{Drained: true}); err != nil {
		t.Fatal(err)
	}
	// Mark den-nimo busy in ComfyUI.
	if err := service.ReportApps(ctx, "den-nimo", AppsRequest{Apps: []App{{
		Name: "ComfyUI", Kind: "comfy", Online: true, Running: ptr(1), Queued: ptr(0),
	}}}); err != nil {
		t.Fatal(err)
	}
	// Add an expired (stale) non-router work row on den-m5; it must NOT block routing.
	if _, err := service.ReportWork(ctx, WorkReportRequest{
		Host: "den-m5", Title: "old job", Owner: "fable", State: "running", TTLSeconds: ptr(30.0),
	}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(45 * time.Second)
	// Refresh telemetry so hosts stay fresh while old job is stale.
	now := clock.Now()
	pushTelemetry(t, service, "colab-build", now, 5, nil)
	pushTelemetry(t, service, "den-k8", now, 5, ptr(0.0))
	pushTelemetry(t, service, "den-nimo", now, 5, ptr(0.0))
	pushTelemetry(t, service, "den-m5", now, 5, ptr(0.0))

	r1, err := service.RouteWork(ctx, RouteWorkRequest{Title: "cargo check", Owner: "a", Project: "p"})
	if err != nil || !r1.Leased || r1.Host != "den-m5" {
		t.Fatalf("expected den-m5 despite stale work, got %+v, %v", r1, err)
	}

	// Spike GPU on den-m5 above max_gpu_percent -> no eligible workers remain.
	pushTelemetry(t, service, "den-m5", now, 5, ptr(80.0))
	r2, err := service.RouteWork(ctx, RouteWorkRequest{Title: "cargo check 2", Owner: "a", Project: "p2"})
	if err != nil || r2.Leased || r2.Reason != "no_eligible_worker" || len(r2.Skipped) != 4 {
		t.Fatalf("expected no_eligible_worker with 4 skips, got %+v, %v", r2, err)
	}
}

func TestRegisterHostPreservesRoutingAndDrained(t *testing.T) {
	service, _ := setupRoutingPool(t)
	ctx := context.Background()

	if _, err := service.DrainHost(ctx, "den-k8", DrainHostRequest{Drained: true}); err != nil {
		t.Fatal(err)
	}
	// Collector re-registration without routing/drained must preserve both.
	updated, err := service.RegisterHost(ctx, "den-k8", RegisterHostRequest{Name: "den-k8", Role: "build box", Position: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Drained || updated.Routing == nil || updated.Routing.Priority != 20 {
		t.Fatalf("RegisterHost clobbered routing/drained: %+v", updated)
	}
}

func TestHTTPRoutingAndDrainEndpoints(t *testing.T) {
	service, _ := setupRoutingPool(t)
	mux := http.NewServeMux()
	NewHandler(service).RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	base := server.URL + "/v1/resources"

	var drained HostResponse
	call(t, http.MethodPost, base+"/hosts/colab-build/drain", `{"drained":true}`, http.StatusOK, &drained)
	if !drained.Drained || drained.RouteEligible || drained.RouteSkipReason != "drained" {
		t.Fatalf("drained = %+v", drained)
	}

	var routed RouteWorkResponse
	call(t, http.MethodPost, base+"/route", `{"title":"cargo test","owner":"agent","project":"repo","needs":["rust"]}`, http.StatusOK, &routed)
	if !routed.Leased || routed.Host != "den-k8" {
		t.Fatalf("routed = %+v", routed)
	}

	var state StateResponse
	call(t, http.MethodGet, base+"/state", "", http.StatusOK, &state)
	byID := map[string]HostResponse{}
	for _, h := range state.Hosts {
		byID[h.ID] = h
	}
	if byID["den-k8"].RouterSlotsUsed != 1 {
		t.Fatalf("expected den-k8 router_slots_used=1, got %+v", byID["den-k8"])
	}
	if !byID["colab-build"].Drained {
		t.Fatalf("expected colab-build drained in state, got %+v", byID["colab-build"])
	}

	// Invalid routing rejected cleanly with 400.
	call(t, http.MethodPut, base+"/hosts/den-k8/routing", `{"routing":{"enabled":true,"transport":{"kind":"bogus"}}}`, http.StatusBadRequest, nil)
	call(t, http.MethodPost, base+"/route", fmt.Sprintf(`{"host":"missing-host","title":"x"}`), http.StatusNotFound, nil)
}
