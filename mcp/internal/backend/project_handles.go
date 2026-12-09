package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"den-services/mcp/internal/config"
)

// projectHandleField is added beside project_id in tool results when the
// project has a handle other than its id. project_id itself is never changed.
const projectHandleField = "project_handle"

type scopeHandleRow struct {
	ID     string `json:"id"`
	Handle string `json:"handle"`
}

// withProjectHandles adds project_handle next to every project_id in a tool
// result whose project has an alias, in structured content and in JSON text
// content alike. Results without project_id, a world without aliases, and an
// unreachable projects service all leave the result byte-for-byte unchanged.
func (c *Client) withProjectHandles(ctx context.Context, backends map[string]config.BackendConfig, value json.RawMessage) json.RawMessage {
	if !bytes.Contains(value, []byte("project_id")) {
		return value
	}
	projects, exists := backends[projectRefsBackend]
	if !exists {
		return value
	}
	handles := c.aliasedScopeHandles(ctx, projects)
	if len(handles) == 0 {
		return value
	}
	var root any
	if err := decodeJSONNumbers(value, &root); err != nil {
		return value
	}
	if !annotateProjectHandles(root, handles) {
		return value
	}
	encoded, err := encodeJSONVerbatim(root)
	if err != nil {
		return value
	}
	return encoded
}

// aliasedScopeHandles maps scope id to handle for scopes whose handle is not
// their id. Any failure yields no aliases, so results pass through unchanged.
func (c *Client) aliasedScopeHandles(ctx context.Context, projects config.BackendConfig) map[string]string {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, projects.BaseURL+"/v1/spaces?include_hidden=true&include_archived=true", nil)
	if err != nil {
		return nil
	}
	request.Header.Set("Accept", "application/json")
	response, cancel, err := c.doRESTRequest(request, projects)
	if err != nil {
		return nil
	}
	defer cancel()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil
	}
	var rows []scopeHandleRow
	if err := json.NewDecoder(response.Body).Decode(&rows); err != nil {
		return nil
	}
	handles := make(map[string]string)
	for _, row := range rows {
		id := strings.TrimSpace(row.ID)
		handle := strings.TrimSpace(row.Handle)
		if id != "" && handle != "" && handle != id {
			handles[id] = handle
		}
	}
	return handles
}

// annotateProjectHandles walks decoded JSON. It reports whether it added any
// project_handle, including inside text content that is itself JSON.
func annotateProjectHandles(node any, handles map[string]string) bool {
	changed := false
	switch typed := node.(type) {
	case map[string]any:
		if projectID, ok := typed["project_id"].(string); ok {
			if handle, aliased := handles[projectID]; aliased {
				if _, present := typed[projectHandleField]; !present {
					typed[projectHandleField] = handle
					changed = true
				}
			}
		}
		for key, child := range typed {
			if key == "text" && typed["type"] == "text" {
				if text, ok := child.(string); ok {
					if annotated, ok := annotateJSONText(text, handles); ok {
						typed[key] = annotated
						changed = true
					}
				}
				continue
			}
			if annotateProjectHandles(child, handles) {
				changed = true
			}
		}
	case []any:
		for _, child := range typed {
			if annotateProjectHandles(child, handles) {
				changed = true
			}
		}
	}
	return changed
}

// annotateJSONText annotates text content that holds a JSON object or array.
// Plain-text content is left alone.
func annotateJSONText(text string, handles map[string]string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.Contains(trimmed, "project_id") || (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[")) {
		return "", false
	}
	var inner any
	if err := decodeJSONNumbers([]byte(trimmed), &inner); err != nil {
		return "", false
	}
	if !annotateProjectHandles(inner, handles) {
		return "", false
	}
	encoded, err := encodeJSONVerbatim(inner)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func decodeJSONNumbers(data []byte, target *any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber() // keep task ids and counts exactly as the backend wrote them
	return decoder.Decode(target)
}

func encodeJSONVerbatim(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buffer.Bytes(), "\n"), nil
}
