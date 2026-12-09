package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// UnloadModel performs only the requested action. App observations identify
// the target server; they are never themselves replayed as commands.
func (s *Service) UnloadModel(ctx context.Context, hostID, appName string, request UnloadModelRequest) error {
	model := strings.TrimSpace(request.ModelName)
	// Lemonade treats an empty model name as unload-all, which could interrupt
	// unrelated work. Require the model the person actually selected.
	if model == "" {
		return validationFailed("model_name is required")
	}
	var target string
	err := s.store.InTx(ctx, func(tx *Tx) error {
		host, err := requireHost(tx, hostID)
		if err != nil {
			return err
		}
		for _, app := range host.Apps {
			if app.Name == appName && app.Kind == "lemonade" {
				target = app.URL
				return nil
			}
		}
		return notFound(fmt.Errorf("Lemonade app not found"), "app_not_found", appName)
	})
	if err != nil {
		return err
	}
	payload, err := json.Marshal(UnloadModelRequest{ModelName: model})
	if err != nil {
		return err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(target, "/")+"/api/v1/unload", bytes.NewReader(payload))
	if err != nil {
		return lemonadeError("invalid server address: %v", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	response, err := s.lemonade.Do(httpRequest)
	if err != nil {
		return lemonadeError("unload request failed: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return lemonadeError("reading unload response: %v", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return lemonadeError("server returned HTTP %d: %s", response.StatusCode, truncate(strings.TrimSpace(string(body)), 300))
	}
	// An unrelated HTTP service can also answer 200. Do not report success
	// unless Lemonade confirms that it performed the unload.
	var receipt struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &receipt); err != nil || receipt.Status != "success" {
		return lemonadeError("server did not confirm the model unload")
	}
	return nil
}

func lemonadeError(format string, args ...any) error {
	return &ServiceError{err: fmt.Errorf(format, args...), code: "lemonade_error", status: http.StatusBadGateway}
}
