package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"den-services/mcp/internal/config"
)

const projectRefsBackend = "projects"

// projectRefArguments are the top-level arguments that name a project or space.
// A caller may give either the scope's id or its handle; downstream services
// only ever see the id.
var projectRefArguments = [...]string{"project_id", "space_id"} //nolint:gochecknoglobals // fixed lookup table

type resolvedScopeRef struct {
	ID string `json:"id"`
}

// withResolvedProjectRefs replaces a project handle in project_id or space_id
// with the scope's canonical id. An id passes through unchanged. When the
// projects service cannot resolve the value, the call goes on as given, so the
// owning service reports its usual not-found error for an unknown project.
func (c *Client) withResolvedProjectRefs(ctx context.Context, backends map[string]config.BackendConfig, call ToolCall) (ToolCall, error) {
	projects, exists := backends[projectRefsBackend]
	if !exists || len(call.Arguments) == 0 {
		return call, nil
	}
	arguments := make(map[string]json.RawMessage)
	if err := json.Unmarshal(call.Arguments, &arguments); err != nil {
		// Not an object: leave it to the route's own argument decoding.
		return call, nil //nolint:nilerr // the adapter reports malformed arguments
	}
	changed := false
	for _, name := range projectRefArguments {
		raw, present := arguments[name]
		if !present {
			continue
		}
		var ref string
		if json.Unmarshal(raw, &ref) != nil {
			continue
		}
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		id, ok := c.resolveScopeRef(ctx, projects, ref)
		if !ok || id == ref {
			continue
		}
		encoded, err := json.Marshal(id)
		if err != nil {
			return ToolCall{}, fmt.Errorf("encoding resolved %s: %w", name, err)
		}
		arguments[name] = encoded
		changed = true
	}
	if !changed {
		return call, nil
	}
	encoded, err := json.Marshal(arguments)
	if err != nil {
		return ToolCall{}, fmt.Errorf("encoding arguments with resolved project ids: %w", err)
	}
	call.Arguments = encoded
	return call, nil
}

func (c *Client) resolveScopeRef(ctx context.Context, projects config.BackendConfig, ref string) (string, bool) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, projects.BaseURL+"/v1/scope-refs/"+url.PathEscape(ref), nil)
	if err != nil {
		return "", false
	}
	request.Header.Set("Accept", "application/json")
	response, cancel, err := c.doRESTRequest(request, projects)
	if err != nil {
		return "", false
	}
	defer cancel()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return "", false
	}
	var resolved resolvedScopeRef
	if err := json.NewDecoder(response.Body).Decode(&resolved); err != nil {
		return "", false
	}
	id := strings.TrimSpace(resolved.ID)
	return id, id != ""
}
