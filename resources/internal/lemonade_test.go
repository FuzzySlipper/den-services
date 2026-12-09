package resources

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLemonadeUnloadIsAnExplicitNamedAction(t *testing.T) {
	var models []string
	status := http.StatusOK
	responseBody := `{"status":"success"}`
	lemonade := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/unload" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body UnloadModelRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		models = append(models, body.ModelName)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(responseBody))
	}))
	defer lemonade.Close()
	service, _ := newTestService(t)
	mux := http.NewServeMux()
	NewHandler(service).RegisterRoutes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	base := server.URL + "/v1/resources"

	call(t, http.MethodPut, base+"/hosts/den-m5", `{"name":"den-m5","address":"192.168.1.24"}`, http.StatusOK, nil)
	call(t, http.MethodPost, base+"/hosts/den-m5/apps", `{"apps":[{"name":"Lemonade","kind":"lemonade","url":"`+lemonade.URL+`","online":true,"lemonade":{"models":["model-a","model-b"]}}]}`, http.StatusOK, nil)
	var state StateResponse
	call(t, http.MethodGet, base+"/state", "", http.StatusOK, &state)
	if state.Hosts[0].Address != "192.168.1.24" || len(state.Hosts[0].Apps[0].Lemonade.Models) != 2 || len(models) != 0 {
		t.Fatalf("state = %+v, unload calls = %v", state.Hosts[0], models)
	}
	// An older collector omitting the new address must not erase it.
	call(t, http.MethodPut, base+"/hosts/den-m5", `{"name":"den-m5"}`, http.StatusOK, nil)
	call(t, http.MethodGet, base+"/state", "", http.StatusOK, &state)
	if state.Hosts[0].Address != "192.168.1.24" {
		t.Fatalf("address was lost: %+v", state.Hosts[0])
	}
	url := base + "/hosts/den-m5/apps/Lemonade/unload"
	call(t, http.MethodPost, url, `{"model_name":""}`, http.StatusBadRequest, nil)
	call(t, http.MethodPost, base+"/hosts/den-m5/apps/missing/unload", `{"model_name":"model-a"}`, http.StatusNotFound, nil)
	if len(models) != 0 {
		t.Fatalf("invalid action called Lemonade: %v", models)
	}
	call(t, http.MethodPost, url, `{"model_name":"model-a"}`, http.StatusOK, nil)
	if len(models) != 1 || models[0] != "model-a" {
		t.Fatalf("unloaded models = %v", models)
	}
	status = http.StatusInternalServerError
	call(t, http.MethodPost, url, `{"model_name":"model-b"}`, http.StatusBadGateway, nil)
	status, responseBody = http.StatusOK, `{}`
	call(t, http.MethodPost, url, `{"model_name":"model-b"}`, http.StatusBadGateway, nil)
}
