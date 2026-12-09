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

func TestLocatorAddsProjectHandleBesideProjectID(t *testing.T) {
	projects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/spaces":
			if r.URL.Query().Get("include_hidden") != "true" || r.URL.Query().Get("include_archived") != "true" {
				t.Errorf("handle lookup query = %s, want hidden and archived scopes too", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`[{"id":"rusty-goldbox","handle":"rusty-tales"},{"id":"rusty-engine","handle":"rusty-engine"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer projects.Close()

	backendResult := ""
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + backendResult + `}`))
	}))
	defer core.Close()

	table, err := NewRouteTable([]Route{testRoute("list_tasks", "den-core")})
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
	call := func() json.RawMessage {
		t.Helper()
		result, failure, err := locator.Call(context.Background(), ToolCall{
			ToolName:  "list_tasks",
			Operation: "list_tasks",
			RequestID: json.RawMessage(`1`),
			Arguments: json.RawMessage(`{"project_id":"rusty-engine"}`),
		})
		if err != nil || failure != nil {
			t.Fatalf("Call() failure = %+v err = %v", failure, err)
		}
		return result.Value
	}

	backendResult = `{"content":[{"type":"text","text":"[{\"id\":9007199254740993,\"project_id\":\"rusty-goldbox\",\"title\":\"a <b>\"},{\"id\":2,\"project_id\":\"rusty-engine\"}]"}],` +
		`"isError":false,"structuredContent":{"items":[{"id":9007199254740993,"project_id":"rusty-goldbox"},{"id":2,"project_id":"rusty-engine"}]}}`
	var annotated struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			Items []map[string]json.RawMessage `json:"items"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(call(), &annotated); err != nil {
		t.Fatalf("decoding annotated result: %v", err)
	}
	items := annotated.StructuredContent.Items
	if len(items) != 2 || string(items[0]["project_handle"]) != `"rusty-tales"` || string(items[0]["project_id"]) != `"rusty-goldbox"` {
		t.Fatalf("structured items = %s", annotated.StructuredContent.Items)
	}
	if string(items[0]["id"]) != "9007199254740993" {
		t.Fatalf("task id = %s, want the exact backend number", items[0]["id"])
	}
	if _, present := items[1]["project_handle"]; present {
		t.Fatalf("unaliased project got project_handle: %s", items[1])
	}
	var textItems []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(annotated.Content[0].Text), &textItems); err != nil {
		t.Fatalf("text content is no longer JSON: %v", err)
	}
	if string(textItems[0]["project_handle"]) != `"rusty-tales"` || string(textItems[0]["title"]) != `"a <b>"` {
		t.Fatalf("text items = %s", annotated.Content[0].Text)
	}

	unaliased := `{"content":[{"type":"text","text":"Task 2 in rusty-engine (project_id rusty-engine)"}],"isError":false,"structuredContent":{"project_id":"rusty-engine","id":2}}`
	backendResult = unaliased
	if got := string(call()); got != unaliased {
		t.Fatalf("unaliased result changed:\n got %s\nwant %s", got, unaliased)
	}
}
