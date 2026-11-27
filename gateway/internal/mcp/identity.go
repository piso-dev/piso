package mcp

import (
	"encoding/json"

	"piso/gateway/internal/store"
)

func (h *Handler) registerIdentity() {
	h.Register(Tool{
		Name:        "capabilities",
		Description: "Whether egress is on, and the placeholder names this worker may see.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		Call:        h.toolCapabilities,
	})
}

func (h *Handler) toolCapabilities(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	slug := caller.Slug
	scoped := []string{}
	if h.Store != nil {
		// One placeholder per env key: a scoped grant overrides a broader one,
		// so listing every visible secret would name a placeholder the worker
		// never receives. Matches handleWorkerCapabilities and the env file.
		scoped = h.Store.VisiblePlaceholdersForWorker(slug)
	}
	return map[string]any{
		"worker":             caller.Name,
		"slug":               slug,
		"internetEnabled":    !caller.InternetDisabled,
		"egressProxy":        "gateway:8080",
		"scopedPlaceholders": scoped,
	}, nil
}
