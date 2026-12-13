package surge

import (
	"context"
	"errors"
	"net/http"
)

// NodeOperation requires the upstream to persist idempotency by ID, including
// across restarts. FetchLane sends it only with a matching advertised version.
type NodeOperationRequest struct {
	ID        string `json:"id"`
	Mode      string `json:"mode"`
	TargetID  string `json:"targetNodeId,omitempty"`
	RestoreID string `json:"restoreNodeId,omitempty"`
}

type NodeOperationResult struct {
	ID                   string `json:"id"`
	State                string `json:"state"`
	ActualID             string `json:"actualNodeId"`
	RequiresVerification bool   `json:"requiresVerification"`
}

func (v *ViewTurbo) NodeOperation(ctx context.Context, request NodeOperationRequest) (NodeOperationResult, error) {
	const route = "/v1/node-operations"
	var result NodeOperationResult
	if v.writer == nil {
		return result, errors.New("ViewTurbo operation credential is unavailable")
	}
	err := v.writer.do(ctx, http.MethodGet, v.writer.endpoint+route+"/"+request.ID, true, nil, &result, false)
	if err != statusError(http.StatusNotFound) {
		return result, err
	}
	err = v.writer.do(ctx, http.MethodPost, v.writer.endpoint+route, true, request, &result, false)
	return result, err
}
