package projects

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServiceHandleSetResolveAndClear(t *testing.T) {
	service := NewService(newMemoryStore(), fixedClock)
	ctx := context.Background()
	if _, err := service.CreateProject(ctx, CreateProjectRequest{ID: "rusty-craftsurvive", Name: "Rusty Wandering"}); err != nil {
		t.Fatalf("CreateProject() error = %v", err)
	}
	created, err := service.GetScope(ctx, "rusty-craftsurvive")
	if err != nil {
		t.Fatalf("GetScope() error = %v", err)
	}
	if created.Handle() != "rusty-craftsurvive" || created.CustomHandle() != "" {
		t.Fatalf("default handle = %q custom = %q, want the id and no custom handle", created.Handle(), created.CustomHandle())
	}

	handle := " rusty-wandering "
	updated, err := service.UpdateProject(ctx, "rusty-craftsurvive", UpdateProjectRequest{Handle: &handle})
	if err != nil {
		t.Fatalf("UpdateProject(handle) error = %v", err)
	}
	if updated.Handle() != "rusty-wandering" || updated.ID() != "rusty-craftsurvive" {
		t.Fatalf("updated id = %q handle = %q", updated.ID(), updated.Handle())
	}

	for _, ref := range []string{"rusty-wandering", "rusty-craftsurvive"} {
		resolved, err := service.ResolveScope(ctx, ref)
		if err != nil {
			t.Fatalf("ResolveScope(%q) error = %v", ref, err)
		}
		if resolved.ID() != "rusty-craftsurvive" {
			t.Fatalf("ResolveScope(%q) id = %q, want rusty-craftsurvive", ref, resolved.ID())
		}
	}
	if _, err := service.GetScope(ctx, "rusty-wandering"); !errors.Is(err, ErrScopeNotFound) {
		t.Fatalf("GetScope(handle) error = %v, want not found: id routes stay id-only", err)
	}

	backToID := "rusty-craftsurvive"
	cleared, err := service.UpdateProject(ctx, "rusty-craftsurvive", UpdateProjectRequest{Handle: &backToID})
	if err != nil {
		t.Fatalf("UpdateProject(handle=id) error = %v", err)
	}
	if cleared.CustomHandle() != "" || cleared.Handle() != "rusty-craftsurvive" {
		t.Fatalf("handle set to id: custom = %q handle = %q, want cleared", cleared.CustomHandle(), cleared.Handle())
	}
	if _, err := service.ResolveScope(ctx, "rusty-wandering"); !errors.Is(err, ErrScopeNotFound) {
		t.Fatalf("ResolveScope(old handle) error = %v, want not found", err)
	}
}

func TestServiceHandleRejectsCollisionsAndBadShape(t *testing.T) {
	service := NewService(newMemoryStore(), fixedClock)
	ctx := context.Background()
	for _, id := range []string{"rusty-goldbox", "rusty-engine"} {
		if _, err := service.CreateProject(ctx, CreateProjectRequest{ID: id, Name: id}); err != nil {
			t.Fatalf("CreateProject(%s) error = %v", id, err)
		}
	}
	tales := "rusty-tales"
	if _, err := service.UpdateProject(ctx, "rusty-goldbox", UpdateProjectRequest{Handle: &tales}); err != nil {
		t.Fatalf("UpdateProject(handle) error = %v", err)
	}

	otherID := "rusty-goldbox"
	if _, err := service.UpdateProject(ctx, "rusty-engine", UpdateProjectRequest{Handle: &otherID}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("handle equal to another id: error = %v, want ErrHandleTaken", err)
	}
	if _, err := service.UpdateProject(ctx, "rusty-engine", UpdateProjectRequest{Handle: &tales}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("handle equal to another handle: error = %v, want ErrHandleTaken", err)
	}
	if _, err := service.CreateProject(ctx, CreateProjectRequest{ID: "rusty-tales", Name: "Shadow"}); !errors.Is(err, ErrHandleTaken) {
		t.Fatalf("new id equal to an existing handle: error = %v, want ErrHandleTaken", err)
	}

	for _, bad := range []string{"Rusty-Tales", "-tales", "rusty tales", "rusty/tales"} {
		value := bad
		if _, err := service.UpdateProject(ctx, "rusty-engine", UpdateProjectRequest{Handle: &value}); !errors.Is(err, ErrInvalidHandle) {
			t.Fatalf("handle %q: error = %v, want ErrInvalidHandle", bad, err)
		}
	}
}

func TestHTTPResolveScopeRef(t *testing.T) {
	server := testServer(t)
	create := jsonRequest(http.MethodPost, "/v1/projects", `{"id": "rusty-goldbox", "name": "Rusty Goldbox"}`)
	createResponse := httptest.NewRecorder()
	server.Handler.ServeHTTP(createResponse, create)
	if createResponse.Code != http.StatusCreated {
		t.Fatalf("create status = %d body = %s", createResponse.Code, createResponse.Body.String())
	}
	patch := jsonRequest(http.MethodPatch, "/v1/projects/rusty-goldbox", `{"handle": "rusty-tales"}`)
	patchResponse := httptest.NewRecorder()
	server.Handler.ServeHTTP(patchResponse, patch)
	if patchResponse.Code != http.StatusOK {
		t.Fatalf("patch status = %d body = %s", patchResponse.Code, patchResponse.Body.String())
	}

	resolve := httptest.NewRequest(http.MethodGet, "/v1/scope-refs/rusty-tales", nil)
	resolveResponse := httptest.NewRecorder()
	server.Handler.ServeHTTP(resolveResponse, resolve)
	if resolveResponse.Code != http.StatusOK {
		t.Fatalf("resolve status = %d body = %s", resolveResponse.Code, resolveResponse.Body.String())
	}
	var resolved ScopeResponse
	decodeJSON(t, resolveResponse.Body, &resolved)
	if resolved.ID != "rusty-goldbox" || resolved.Handle != "rusty-tales" {
		t.Fatalf("resolved = id %q handle %q", resolved.ID, resolved.Handle)
	}

	taken := jsonRequest(http.MethodPost, "/v1/projects", `{"id": "rusty-tales", "name": "Shadow"}`)
	takenResponse := httptest.NewRecorder()
	server.Handler.ServeHTTP(takenResponse, taken)
	if takenResponse.Code != http.StatusConflict {
		t.Fatalf("create over handle status = %d, want 409", takenResponse.Code)
	}

	missing := httptest.NewRequest(http.MethodGet, "/v1/scope-refs/nope", nil)
	missingResponse := httptest.NewRecorder()
	server.Handler.ServeHTTP(missingResponse, missing)
	if missingResponse.Code != http.StatusNotFound {
		t.Fatalf("resolve missing status = %d, want 404", missingResponse.Code)
	}
}
