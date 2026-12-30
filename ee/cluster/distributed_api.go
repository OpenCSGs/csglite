// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	publictunnel "github.com/opencsgs/csglite/ee/cluster/public"
	"github.com/opencsgs/csglite/internal/httpjson"
)

func writeDistributedOpError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	var lim *LimitError
	if errors.As(err, &lim) {
		writeJSON(w, http.StatusForbidden, errorResponse{
			Error:     err.Error(),
			ErrorCode: http.StatusForbidden,
			Code:      "feature_not_licensed",
			Limit:     lim.Limit,
			Current:   lim.Current,
		})
		return
	}
	if errors.Is(err, errWorkerReadOnly) {
		writeCodedError(w, http.StatusForbidden, err.Error(), "master_required")
		return
	}
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if errors.Is(err, errConflictRunning) || errors.Is(err, ErrNotClustered) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// POST /api/cluster/distributed-deployments/preflight (EE-gated in routes.go)
func (a *adminAPI) HandleDistributedPreflight(w http.ResponseWriter, r *http.Request) {
	var spec DistributedDeploymentSpec
	if err := decodeAdminJSON(r, &spec, 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid preflight request: "+err.Error())
		return
	}
	res, err := a.m.PreflightDistributedDeployment(r.Context(), spec)
	if err != nil {
		writeDistributedOpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// GET /api/cluster/distributed-deployments (ungated)
func (a *adminAPI) HandleDistributedDeployments(w http.ResponseWriter, r *http.Request) {
	includeDeleted := false
	if raw := strings.TrimSpace(r.URL.Query().Get("include_deleted")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_deleted must be a boolean")
			return
		}
		includeDeleted = v
	}
	deployments := a.m.ListDistributedDeployments(includeDeleted)
	assignments := a.m.LocalDistributedDeployments()
	writeJSON(w, http.StatusOK, map[string]any{
		"deployments": deployments,
		"assignments": assignments,
	})
}

// GET /api/cluster/distributed-deployments/{id} (ungated)
func (a *adminAPI) HandleDistributedDeploymentGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	d, ok := a.m.GetDistributedDeployment(id)
	if !ok {
		writeError(w, http.StatusNotFound, "distributed deployment not found")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// POST /api/cluster/distributed-deployments (EE-gated in routes.go)
func (a *adminAPI) HandleDistributedDeploymentCreate(w http.ResponseWriter, r *http.Request) {
	var req DistributedCreateRequest
	if err := decodeAdminJSON(r, &req, 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid distributed deployment request: "+err.Error())
		return
	}
	d, err := a.m.CreateDistributedDeployment(r.Context(), req)
	if err != nil {
		writeDistributedOpError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// PUT /api/cluster/distributed-deployments/{id} (EE-gated in routes.go)
func (a *adminAPI) HandleDistributedDeploymentUpdate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var spec DistributedDeploymentSpec
	if err := decodeAdminJSON(r, &spec, 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid distributed deployment update: "+err.Error())
		return
	}
	d, err := a.m.UpdateDistributedDeployment(id, spec)
	if err != nil {
		writeDistributedOpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// POST /api/cluster/distributed-deployments/{id}/start (EE-gated in routes.go)
func (a *adminAPI) HandleDistributedDeploymentStart(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req DistributedStartRequest
	if r.Body != nil {
		raw, err := httpjson.ReadBody(r, 1<<20)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid start request")
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid start request JSON")
				return
			}
		}
	}
	d, err := a.m.StartDistributedDeployment(id, req)
	if err != nil {
		writeDistributedOpError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d)
}

// POST /api/cluster/distributed-deployments/{id}/stop (ungated for safe stop on expired license)
func (a *adminAPI) HandleDistributedDeploymentStop(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	d, err := a.m.StopDistributedDeployment(id)
	if err != nil {
		writeDistributedOpError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d)
}

// DELETE /api/cluster/distributed-deployments/{id} (ungated for safe cleanup on expired license)
func (a *adminAPI) HandleDistributedDeploymentDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	d, err := a.m.DeleteDistributedDeployment(id)
	if err != nil {
		writeDistributedOpError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d)
}

// GET /api/cluster/distributed-deployments/{id}/logs (ungated)
func (a *adminAPI) HandleDistributedDeploymentLogs(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	nodeFilter := strings.TrimSpace(r.URL.Query().Get("node"))
	tail := defaultDistributedLogTail
	if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 {
			writeError(w, http.StatusBadRequest, "tail must be a positive integer")
			return
		}
		tail = v
	}
	res, err := a.m.DistributedDeploymentLogs(r.Context(), id, nodeFilter, tail)
	if err != nil {
		writeDistributedOpError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// POST /api/cluster/distributed-deployments/{id}/publish (EE-gated in routes.go)
func (a *adminAPI) HandleDistributedDeploymentPublish(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var req DistributedPublishRequest
	if err := decodeAdminJSON(r, &req, 64<<10); err != nil {
		writeError(w, http.StatusBadRequest, "invalid publish request: "+err.Error())
		return
	}
	d, ok := a.m.GetDistributedDeployment(id)
	if !ok {
		writeError(w, http.StatusNotFound, "distributed deployment not found")
		return
	}
	if d.Desired == "deleted" || d.Status.Phase == "deleted" {
		writeError(w, http.StatusConflict, "cannot publish a deleted deployment")
		return
	}
	dh, ok := a.m.opts.Host.(DistributedDeploymentHost)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "host does not support publishing distributed deployments")
		return
	}
	res, err := dh.PublishDistributedDeployment(d, req)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "category") || strings.Contains(strings.ToLower(err.Error()), "conflict") {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func decodeAdminJSON(r *http.Request, out any, limit int64) error {
	raw, err := httpjson.ReadBody(r, limit)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// ---- Node-side handlers (called from LAN peerMux and Public Worker tunnel) ----

func (m *Manager) distributedAssignHandler(controller string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DistributedAssignRequest
		if err := decodePeerJSON(r, &req, 1<<20); err != nil {
			writeError(w, http.StatusBadRequest, "invalid distributed assignment")
			return
		}
		resp, err := m.receiveDistributedAssignment(controller, req)
		if err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
}

func (m *Manager) distributedPreflightHandler(controller string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.deploymentAuthorized(controller) {
			writeError(w, http.StatusForbidden, "this node has not authorized the controller")
			return
		}
		var req DistributedNodePreflightRequest
		if err := decodePeerJSON(r, &req, 1<<20); err != nil {
			writeError(w, http.StatusBadRequest, "invalid preflight request")
			return
		}
		writeJSON(w, http.StatusOK, m.handleNodePreflight(r.Context(), req))
	})
}

func (m *Manager) distributedProbeTCPHandler(controller string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.deploymentAuthorized(controller) {
			writeError(w, http.StatusForbidden, "this node has not authorized the controller")
			return
		}
		var req DistributedProbeTCPRequest
		if err := decodePeerJSON(r, &req, 64<<10); err != nil {
			writeError(w, http.StatusBadRequest, "invalid tcp probe request")
			return
		}
		writeJSON(w, http.StatusOK, handleNodeProbeTCP(r.Context(), req))
	})
}

func (m *Manager) distributedLogsHandler(controller string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.deploymentAuthorized(controller) {
			writeError(w, http.StatusForbidden, "this node has not authorized the controller")
			return
		}
		var req DistributedLogsRequest
		if err := decodePeerJSON(r, &req, 64<<10); err != nil {
			writeError(w, http.StatusBadRequest, "invalid logs request")
			return
		}
		writeJSON(w, http.StatusOK, m.handleNodeDistributedLogs(r.Context(), req))
	})
}

// ---- Controller-side peer RPC clients (LAN mTLS + Public yamux tunnel) ----

func (m *Manager) callNodeDistributedAssign(ctx context.Context, nodeUUID string, req DistributedAssignRequest) (DistributedAssignResponse, error) {
	if nodeUUID == m.identity.UUID {
		return m.receiveDistributedAssignment(m.identity.UUID, req)
	}
	var out DistributedAssignResponse
	if m.mode() == "gateway" {
		g := m.publicHub()
		if g == nil {
			return out, publictunnel.ErrOffline
		}
		data, err := json.Marshal(req)
		if err != nil {
			return out, err
		}
		resp, err := g.DistributedAssign(ctx, nodeUUID, data)
		if err != nil {
			return out, err
		}
		return decodePublicReply(resp, &out, 1<<20)
	}
	mem, addr, err := m.resolveOnlinePeer(nodeUUID)
	if err != nil {
		return out, err
	}
	if err := m.peerJSON(ctx, mem, addr, http.MethodPost, peerPathDistributedAssign, req, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (m *Manager) callNodePreflight(ctx context.Context, nodeUUID string, req DistributedNodePreflightRequest) (DistributedPreflightNodeResult, error) {
	if nodeUUID == m.identity.UUID {
		return m.handleNodePreflight(ctx, req), nil
	}
	var out DistributedPreflightNodeResult
	if m.mode() == "gateway" {
		g := m.publicHub()
		if g == nil {
			return out, publictunnel.ErrOffline
		}
		data, err := json.Marshal(req)
		if err != nil {
			return out, err
		}
		resp, err := g.DistributedPreflight(ctx, nodeUUID, data)
		if err != nil {
			return out, err
		}
		return decodePublicReply(resp, &out, 1<<20)
	}
	mem, addr, err := m.resolveOnlinePeer(nodeUUID)
	if err != nil {
		return out, err
	}
	if err := m.peerJSON(ctx, mem, addr, http.MethodPost, peerPathDistributedPreflight, req, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (m *Manager) callNodeProbeTCP(ctx context.Context, nodeUUID string, req DistributedProbeTCPRequest) (DistributedProbeTCPResponse, error) {
	if nodeUUID == m.identity.UUID {
		return handleNodeProbeTCP(ctx, req), nil
	}
	var out DistributedProbeTCPResponse
	if m.mode() == "gateway" {
		g := m.publicHub()
		if g == nil {
			return out, publictunnel.ErrOffline
		}
		data, err := json.Marshal(req)
		if err != nil {
			return out, err
		}
		resp, err := g.DistributedProbeTCP(ctx, nodeUUID, data)
		if err != nil {
			return out, err
		}
		return decodePublicReply(resp, &out, 64<<10)
	}
	mem, addr, err := m.resolveOnlinePeer(nodeUUID)
	if err != nil {
		return out, err
	}
	if err := m.peerJSON(ctx, mem, addr, http.MethodPost, peerPathDistributedProbeTCP, req, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (m *Manager) callNodeDistributedLogs(ctx context.Context, nodeUUID string, req DistributedLogsRequest) (DistributedNodeLog, error) {
	if nodeUUID == m.identity.UUID {
		return m.handleNodeDistributedLogs(ctx, req), nil
	}
	var out DistributedNodeLog
	if m.mode() == "gateway" {
		g := m.publicHub()
		if g == nil {
			return out, publictunnel.ErrOffline
		}
		data, err := json.Marshal(req)
		if err != nil {
			return out, err
		}
		resp, err := g.DistributedLogs(ctx, nodeUUID, data)
		if err != nil {
			return out, err
		}
		return decodePublicReply(resp, &out, 2<<20)
	}
	mem, addr, err := m.resolveOnlinePeer(nodeUUID)
	if err != nil {
		return out, err
	}
	if err := m.peerJSON(ctx, mem, addr, http.MethodPost, peerPathDistributedLogs, req, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (m *Manager) resolveOnlinePeer(nodeUUID string) (Member, string, error) {
	mem, ok := m.store.Member(nodeUUID)
	if !ok {
		return Member{}, "", fmt.Errorf("node %s is not a cluster member", shortUUID(nodeUUID))
	}
	addrs := m.dir.Candidates(mem.UUID)
	if len(addrs) == 0 {
		return Member{}, "", fmt.Errorf("node %s is offline", shortUUID(nodeUUID))
	}
	return mem, addrs[0], nil
}

func decodePublicReply[T any](resp *http.Response, out *T, limit int64) (T, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return *out, err
	}
	if resp.StatusCode != http.StatusOK {
		return *out, peerErrorFrom(resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return *out, err
	}
	return *out, nil
}
