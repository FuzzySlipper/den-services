package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"den-services/mcp/internal/config"
)

func TestLocatorResolvesProjectHandleBeforeRouting(t *testing.T) {
	projects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/scope-refs/rusty-tales", "/v1/scope-refs/rusty-goldbox":
			_, _ = w.Write([]byte(`{"id":"rusty-goldbox","handle":"rusty-tales","name":"Rusty Goldbox"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer projects.Close()

	var sawArguments []json.RawMessage
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		sawArguments = append(sawArguments, request.Params.Arguments)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}],"isError":false}}`))
	}))
	defer core.Close()

	table, err := NewRouteTable([]Route{testRoute("create_task", "den-core")})
	if err != nil {
		t.Fatalf("NewRouteTable() error = %v", err)
	}
	locator, err := NewLocator([]config.BackendConfig{
		testBackend("den-core", core.URL),
		testBackend("projects", projects.URL),
	}, table, nil)
	if err != nil {
		t.Fatalf("NewLocator() error = %v", err)
	}

	cases := []struct {
		name      string
		arguments string
		wantID    string
	}{
		{name: "handle becomes id", arguments: `{"project_id":"rusty-tales","title":"T"}`, wantID: "rusty-goldbox"},
		{name: "id passes through", arguments: `{"project_id":"rusty-goldbox","title":"T"}`, wantID: "rusty-goldbox"},
		{name: "unknown passes through", arguments: `{"project_id":"no-such","title":"T"}`, wantID: "no-such"},
	}
	for index, tc := range cases {
		_, failure, err := locator.Call(context.Background(), ToolCall{
			ToolName:  "create_task",
			Operation: "create_task",
			RequestID: json.RawMessage(`1`),
			Arguments: json.RawMessage(tc.arguments),
		})
		if err != nil || failure != nil {
			t.Fatalf("%s: Call() failure = %+v err = %v", tc.name, failure, err)
		}
		var got struct {
			ProjectID string `json:"project_id"`
			Title     string `json:"title"`
		}
		if err := json.Unmarshal(sawArguments[index], &got); err != nil {
			t.Fatalf("%s: decoding forwarded arguments: %v", tc.name, err)
		}
		if got.ProjectID != tc.wantID || got.Title != "T" {
			t.Fatalf("%s: forwarded %s, want project_id %q and title kept", tc.name, sawArguments[index], tc.wantID)
		}
	}
}

func TestLocatorPassesProjectRefThroughWhenProjectsIsDown(t *testing.T) {
	var sawArguments json.RawMessage
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		sawArguments = request.Params.Arguments
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}],"isError":false}}`))
	}))
	defer core.Close()

	table, err := NewRouteTable([]Route{testRoute("create_task", "den-core")})
	if err != nil {
		t.Fatalf("NewRouteTable() error = %v", err)
	}
	locator, err := NewLocator([]config.BackendConfig{
		testBackend("den-core", core.URL),
		testBackend("projects", "http://127.0.0.1:1"),
	}, table, nil)
	if err != nil {
		t.Fatalf("NewLocator() error = %v", err)
	}
	_, failure, err := locator.Call(context.Background(), ToolCall{
		ToolName:  "create_task",
		Operation: "create_task",
		RequestID: json.RawMessage(`1`),
		Arguments: json.RawMessage(`{"project_id":"rusty-tales"}`),
	})
	if err != nil || failure != nil {
		t.Fatalf("Call() failure = %+v err = %v", failure, err)
	}
	if string(sawArguments) != `{"project_id":"rusty-tales"}` {
		t.Fatalf("forwarded %s, want the arguments unchanged", sawArguments)
	}
}
