package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

type cloudAuthUser struct {
	Username string `json:"username"`
	Nickname string `json:"nickname,omitempty"`
	Email    string `json:"email,omitempty"`
	Avatar   string `json:"avatar,omitempty"`
	UUID     string `json:"uuid,omitempty"`
}

type cloudAuthStatus struct {
	AuthMode       string         `json:"auth_mode"`
	HasToken       bool           `json:"has_token"`
	Authenticated  bool           `json:"authenticated"`
	LoginURL       string         `json:"login_url"`
	AccessTokenURL string         `json:"access_token_url"`
	RechargeURL    string         `json:"recharge_url"`
	HasAPIKey      bool           `json:"has_api_key"`
	APIKeySource   string         `json:"api_key_source,omitempty"`
	APIKeyPrefix   string         `json:"api_key_prefix,omitempty"`
	APIKeyError    string         `json:"api_key_error,omitempty"`
	User           *cloudAuthUser `json:"user,omitempty"`
}

type cloudAuthTokenRequest struct {
	Token string `json:"token"`
}

type cloudAPIKeyRequest struct {
	APIKey string `json:"api_key"`
}

func (s *Server) handleCloudAuthStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cloudAuthStatus(r.Context()))
}

func (s *Server) handleCloudAuthTokenSave(w http.ResponseWriter, r *http.Request) {
	var req cloudAuthTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	token := strings.TrimSpace(req.Token)
	if token == "" {
		writeError(w, http.StatusBadRequest, "token cannot be empty")
		return
	}

	if err := s.saveCloudAccessToken(token); err != nil {
		writeError(w, http.StatusInternalServerError, "saving token: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, s.cloudAuthStatus(r.Context()))
}

func (s *Server) saveCloudAccessToken(token string) error {
	s.cloudLoginMu.Lock()
	defer s.cloudLoginMu.Unlock()
	return s.saveCloudAccessTokenLocked(token)
}

func (s *Server) saveCloudAccessTokenLocked(token string) error {
	token = strings.TrimSpace(token)
	previousToken, previousAPIKey := s.cfg.Token, s.cfg.OpenCSGAPIKey
	s.cfg.Token = token
	// A new account session must not inherit an older manual gateway key.
	s.cfg.OpenCSGAPIKey = ""
	if err := config.Save(s.cfg); err != nil {
		s.cfg.Token, s.cfg.OpenCSGAPIKey = previousToken, previousAPIKey
		return err
	}
	s.cloudLoginRevision++
	clear(s.cloudLoginAttempts)
	s.clearPendingOAuthAttemptsLocked()
	if s.cloudAuth != nil {
		delCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		prevOAuth, delErr := s.cloudAuth.DeleteSession(delCtx)
		cancel()
		if delErr != nil {
			log.Printf("cloud auth: clearing superseded OAuth session: %v", delErr)
		} else if prevOAuth != nil {
			go s.cloudAuth.RevokeSessionBestEffort(context.Background(), prevOAuth)
		}
	}
	s.refreshCloudCredentialsWithToken(token)
	// A fresh login is the second write-off trigger: a license imported while
	// offline can now be reported. The server context lets shutdown cancel an
	// in-flight report, as it does for the startup scan.
	go s.reportLicenseActivation(s.engineLoadContext())
	return nil
}

// handleCloudAuthCallback is the browser redirect target for the "lite" SSO
// flow. The user service redirects here after a successful web login with the
// access token in the query string; we persist it and return a small page that
// asks the browser to close the tab so the waiting web UI can pick up the new
// login state. Browsers that refuse to close it keep the manual hint.
func (s *Server) handleCloudAuthCallback(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		writeCloudAuthCallbackPage(w, false, "missing_token")
		return
	}
	if err := s.saveCloudAccessToken(token); err != nil {
		log.Printf("cloud auth callback: saving token: %v", err)
		writeCloudAuthCallbackPage(w, false, "save_failed")
		return
	}
	writeCloudAuthCallbackPage(w, true, "")
}

func writeCloudAuthCallbackPage(w http.ResponseWriter, success bool, errCode string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	if success {
		_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Login complete</title></head><body style="font-family:system-ui;display:grid;place-items:center;height:100vh;margin:0"><p>Login complete. You can close this window and return to csglite.</p><script>history.replaceState(null,"",location.pathname);window.close();</script></body></html>`)
		return
	}
	msg := `Login failed (` + errCode + `). Please try again.`
	if errCode == "token_limit_reached" {
		msg = `Login failed (token_limit_reached). Access token limit reached on OpenCSG; please delete an unused access token and try again.`
	}
	_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Login failed</title></head><body style="font-family:system-ui;display:grid;place-items:center;height:100vh;margin:0"><p>`+msg+`</p><script>history.replaceState(null,"",location.pathname);</script></body></html>`)
}

func (s *Server) handleCloudAuthTokenDelete(w http.ResponseWriter, r *http.Request) {
	s.cloudLoginMu.Lock()
	previousToken, previousAPIKey := s.cfg.Token, s.cfg.OpenCSGAPIKey
	s.cfg.Token = ""
	s.cfg.OpenCSGAPIKey = ""
	if err := config.Save(s.cfg); err != nil {
		s.cfg.Token, s.cfg.OpenCSGAPIKey = previousToken, previousAPIKey
		writeError(w, http.StatusInternalServerError, "clearing token: "+err.Error())
		s.cloudLoginMu.Unlock()
		return
	}
	s.cloudLoginRevision++
	clear(s.cloudLoginAttempts)
	s.clearPendingOAuthAttemptsLocked()
	s.cloudLoginMu.Unlock()
	s.revokeAndClearOAuthBestEffort(r.Context())
	s.refreshCloudCredentials()

	writeJSON(w, http.StatusOK, s.cloudAuthStatus(r.Context()))
}

func (s *Server) handleCloudAPIKeySave(w http.ResponseWriter, r *http.Request) {
	var req cloudAPIKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		writeError(w, http.StatusBadRequest, "api key cannot be empty")
		return
	}

	s.cloudLoginMu.Lock()
	previousAPIKey := s.cfg.OpenCSGAPIKey
	s.cfg.OpenCSGAPIKey = apiKey
	if err := config.Save(s.cfg); err != nil {
		s.cfg.OpenCSGAPIKey = previousAPIKey
		s.cloudLoginMu.Unlock()
		writeError(w, http.StatusInternalServerError, "saving API key: "+err.Error())
		return
	}
	s.cloudLoginMu.Unlock()
	s.refreshCloudCredentials()

	writeJSON(w, http.StatusOK, s.cloudAuthStatus(r.Context()))
}

func (s *Server) handleCloudAPIKeyDelete(w http.ResponseWriter, r *http.Request) {
	s.cloudLoginMu.Lock()
	previousAPIKey := s.cfg.OpenCSGAPIKey
	s.cfg.OpenCSGAPIKey = ""
	if err := config.Save(s.cfg); err != nil {
		s.cfg.OpenCSGAPIKey = previousAPIKey
		s.cloudLoginMu.Unlock()
		writeError(w, http.StatusInternalServerError, "clearing API key: "+err.Error())
		return
	}
	s.cloudLoginRevision++
	s.cloudLoginMu.Unlock()
	s.refreshCloudCredentials()

	writeJSON(w, http.StatusOK, s.cloudAuthStatus(r.Context()))
}

// Inference resolves the current account's key per request. Invalidate the
// related model, marketplace and license caches together after credentials change.
func (s *Server) refreshCloudCredentials() {
	_, token, _, _ := s.cloudCredentialsSnapshot()
	s.refreshCloudCredentialsWithToken(token)
}

func (s *Server) refreshCloudCredentialsWithToken(token string) {
	if s.cloud != nil {
		s.cloud.SetAccessToken(token)
		s.cloud.InvalidateChatModels()
	}
	clearMarketplaceCache()
	clearMarketplaceLocalInferenceCache()
	s.invalidateLicenseCloudCache()
	s.cloudRefreshMu.Lock()
	s.cloudRefreshAt = time.Time{}
	s.cloudRefreshMu.Unlock()
}

func (s *Server) cloudCredentialsSnapshot() (serverURL, token, apiKey string, revision uint64) {
	s.cloudLoginMu.Lock()
	defer s.cloudLoginMu.Unlock()
	return strings.TrimSpace(s.cfg.ServerURL), strings.TrimSpace(s.cfg.Token), strings.TrimSpace(s.cfg.OpenCSGAPIKey), s.cloudLoginRevision
}

func cloudDisplayURL(serverURL string) string {
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if serverURL == "" || serverURL == config.DefaultServerURL {
		return strings.TrimRight(config.DefaultDisplayURL, "/")
	}
	return serverURL
}

func (s *Server) cloudAuthStatus(ctx context.Context) cloudAuthStatus {
	serverURL, token, apiKey, _ := s.cloudCredentialsSnapshot()
	displayURL := cloudDisplayURL(serverURL)
	loginURL := communityLoginURLForServer(ctx, serverURL)
	oauthMode := token == "" && s.hasActiveOAuthSession()

	authMode := "token"
	if oauthMode {
		authMode = "oauth"
	}
	status := cloudAuthStatus{
		AuthMode:       authMode,
		LoginURL:       loginURL,
		AccessTokenURL: displayURL + "/settings/access-token",
		RechargeURL:    displayURL + "/settings/recharge-payment",
	}
	if apiKey != "" {
		status.HasAPIKey = true
		status.APIKeySource = "manual"
		status.APIKeyPrefix = apiKeyDisplayPrefix(apiKey)
	}
	status.HasToken = token != "" || oauthMode
	if !status.HasToken {
		return status
	}

	client := s.newCSGHubClient()
	user, err := client.GetCurrentUser(ctx)
	if err != nil || user == nil {
		// If an OAuth refresh failed with invalid_grant, the manager cleared
		// cloud_oauth.json; reflect the signed-out state immediately.
		if oauthMode && !s.hasActiveOAuthSession() {
			status.AuthMode = "token"
			status.HasToken = false
		}
		return status
	}

	status.Authenticated = true
	status.User = &cloudAuthUser{
		Username: strings.TrimSpace(user.Username),
		Nickname: strings.TrimSpace(user.Nickname),
		Email:    strings.TrimSpace(user.Email),
		Avatar:   strings.TrimSpace(user.Avatar),
		UUID:     strings.TrimSpace(user.UUID),
	}
	if !status.HasAPIKey {
		if oauthMode {
			status.HasAPIKey = true
			status.APIKeySource = "oauth"
			return status
		}
		builtinKey, err := s.builtinCloudAPIKey(ctx, client, user)
		if err != nil {
			if errors.Is(err, csghub.ErrBuiltinAPIKeyMasked) || errors.Is(err, csghub.ErrBuiltinAPIKeyNotFound) {
				status.APIKeyError = "OpenCSG does not return the raw built-in API key; CSGLite will create a dedicated API key automatically on your first cloud request, or you can save one manually."
			} else {
				status.APIKeyError = err.Error()
			}
		} else {
			status.HasAPIKey = true
			status.APIKeySource = "builtin"
			status.APIKeyPrefix = apiKeyDisplayPrefix(builtinKey)
		}
	}
	return status
}

func (s *Server) getChatEngine(ctx context.Context, modelID, source string, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string) (inference.Engine, error) {
	var err error
	source, err = effectiveRequestSource(ctx, source)
	if err != nil {
		return nil, inference.NewHTTPStatusError(http.StatusBadRequest, err.Error())
	}
	route, clusterSource, err := s.routeForSource(modelID, source, true)
	if err != nil {
		return nil, err
	}
	routedCluster := func(src string) (inference.Engine, error) {
		return s.clusterRoutedEngine(ctx, cluster.EngineChat, modelID, src, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype)
	}
	switch route {
	case routeProviderPool:
		pool, ok := providerPoolForRequest(modelID, source)
		if !ok {
			return nil, inference.NewHTTPStatusError(http.StatusNotFound, "provider pool not found or disabled")
		}
		return s.newProviderPoolChatEngine(ctx, pool, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype)
	case routeThirdPartyProvider:
		return newThirdPartyProviderEngine(source, modelID)
	case routeCloud:
		return s.newCloudEngine(ctx, modelID)
	case routeCluster:
		return routedCluster(clusterSource)
	}
	normalizedSource := strings.ToLower(source)

	eng, err := s.getOrLoadEngineWithOpts(modelID, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype)
	if err == nil {
		return eng, nil
	}
	// A local image-generation model has no text runtime. Return its refusal
	// before the cluster or cloud fallback can take over; checking only on a
	// failed load keeps the per-request path free of pipeline-tag detection.
	if s.modelUsesImageGenerationEngine(modelID) {
		return nil, imageGenerationTextRuntimeError(modelID)
	}
	if normalizedSource == "local" {
		return nil, err
	}
	// The local load failed: a peer that holds the model is the closest
	// substitute, ahead of third-party providers and the cloud.
	if s.clusterIsTheClosestSubstitute(modelID, source) {
		return routedCluster(cluster.SourceCluster)
	}

	if !s.hasCloudCredential() {
		if providerSource := s.thirdPartyProviderSourceForModel(ctx, modelID); providerSource != "" {
			return newThirdPartyProviderEngine(providerSource, modelID)
		}
	}

	models, cloudErr := s.listCloudModels(ctx, false)
	if cloudErr != nil {
		if providerSource := s.thirdPartyProviderSourceForModel(ctx, modelID); providerSource != "" {
			return newThirdPartyProviderEngine(providerSource, modelID)
		}
		return nil, err
	}
	if modelInfoListContains(models, modelID) {
		return s.newCloudEngine(ctx, modelID)
	}

	if s.cloud == nil {
		return nil, err
	}
	models, cloudErr = s.refreshCloudModelsAfterMiss(ctx)
	if cloudErr != nil {
		if providerSource := s.thirdPartyProviderSourceForModel(ctx, modelID); providerSource != "" {
			return newThirdPartyProviderEngine(providerSource, modelID)
		}
		return nil, err
	}
	if modelInfoListContains(models, modelID) {
		return s.newCloudEngine(ctx, modelID)
	}

	if providerSource := s.thirdPartyProviderSourceForModel(ctx, modelID); providerSource != "" {
		return newThirdPartyProviderEngine(providerSource, modelID)
	}
	if pool, ok := providerPoolForRequest(modelID, source); ok {
		return s.newProviderPoolChatEngine(ctx, pool, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype)
	}

	return nil, err
}

func (s *Server) getEmbeddingEngine(ctx context.Context, modelID, source string, numCtx, nGPULayers int, dtype string) (inference.Engine, error) {
	var err error
	source, err = effectiveRequestSource(ctx, source)
	if err != nil {
		return nil, inference.NewHTTPStatusError(http.StatusBadRequest, err.Error())
	}
	route, clusterSource, err := s.routeForSource(modelID, source, true)
	if err != nil {
		return nil, err
	}
	routedCluster := func(src string) (inference.Engine, error) {
		return s.clusterRoutedEngine(ctx, cluster.EngineEmbedding, modelID, src, numCtx, 0, nGPULayers, "", "", dtype)
	}
	switch route {
	case routeProviderPool:
		pool, ok := providerPoolForRequest(modelID, source)
		if !ok {
			return nil, inference.NewHTTPStatusError(http.StatusNotFound, "provider pool not found or disabled")
		}
		return s.newProviderPoolEmbeddingEngine(ctx, pool, numCtx, nGPULayers, dtype)
	case routeThirdPartyProvider:
		return newThirdPartyProviderEngine(source, modelID)
	case routeCloud:
		return s.newCloudEngine(ctx, modelID)
	case routeCluster:
		return routedCluster(clusterSource)
	}
	normalizedSource := strings.ToLower(source)

	// An embeddings request carries no slot count: the concurrency a loaded
	// engine serves is set when it is loaded, so 0 keeps whatever is running.
	eng, err := s.getOrLoadEmbeddingEngineWithOpts(ctx, modelID, numCtx, 0, nGPULayers, dtype)
	if err == nil {
		return eng, nil
	}
	if normalizedSource == "local" {
		return nil, err
	}
	if s.clusterIsTheClosestSubstitute(modelID, source) {
		return routedCluster(cluster.SourceCluster)
	}

	if providerSource := s.thirdPartyProviderSourceForModel(ctx, modelID); providerSource != "" {
		return newThirdPartyProviderEngine(providerSource, modelID)
	}
	if pool, ok := providerPoolForRequest(modelID, source); ok {
		return s.newProviderPoolEmbeddingEngine(ctx, pool, numCtx, nGPULayers, dtype)
	}
	return nil, err
}

func (s *Server) thirdPartyProviderSourceForModel(ctx context.Context, modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ""
	}
	for _, item := range s.listSelectedThirdPartyProviderModels(ctx) {
		if strings.TrimSpace(item.Model) == modelID {
			return strings.TrimSpace(item.Source)
		}
	}
	return ""
}

func (s *Server) newCloudEngine(ctx context.Context, modelID string) (inference.Engine, error) {
	apiKey, err := s.cloudAPIKey(ctx)
	if err != nil {
		return nil, err
	}
	baseURL := resolveCloudURL(s.cfg)
	if s.cloud != nil && strings.TrimSpace(s.cloud.BaseURL()) != "" {
		baseURL = s.cloud.BaseURL()
	}
	modelID = s.resolveCloudOriginalModelID(modelID)
	return inference.NewOpenAIEngineWithHTTPClient(baseURL, modelID, apiKey, s.cloudInferenceHTTPClient()), nil
}

func (s *Server) hasCloudCredential() bool {
	if s == nil || s.cfg == nil {
		return false
	}
	_, token, apiKey, _ := s.cloudCredentialsSnapshot()
	return s.cfg.IsCloudProviderEnabled() && (apiKey != "" || token != "" || s.hasActiveOAuthSession())
}

func (s *Server) cloudAPIKey(ctx context.Context) (string, error) {
	if s != nil && !s.cfg.IsCloudProviderEnabled() {
		return "", inference.NewHTTPStatusError(http.StatusForbidden, "cloud provider is disabled")
	}
	if s == nil || s.cfg == nil {
		return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "Cloud login required. Please sign in to OpenCSG or save an API Key.")
	}
	serverURL, token, apiKey, revision := s.cloudCredentialsSnapshot()
	if apiKey != "" {
		return apiKey, nil
	}
	if token == "" {
		if s.hasActiveOAuthSession() {
			accessToken, err := s.cloudBearerToken(ctx, "")
			if err != nil || strings.TrimSpace(accessToken) == "" {
				return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "OpenCSG login expired or token is invalid. Please log in again.")
			}
			return accessToken, nil
		}
		return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "Cloud login required. Please sign in to OpenCSG or save an API Key.")
	}
	client := csghub.NewClient(serverURL, token)
	user, err := client.GetCurrentUser(ctx)
	if err != nil || user == nil {
		return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "OpenCSG login expired or token is invalid. Please log in again.")
	}
	apiKey, err = s.builtinCloudAPIKey(ctx, client, user)
	if err == nil {
		return apiKey, nil
	}
	if errors.Is(err, csghub.ErrBuiltinAPIKeyMasked) || errors.Is(err, csghub.ErrBuiltinAPIKeyNotFound) {
		return s.provisionCloudAPIKey(ctx, client, user, serverURL, token, revision)
	}
	return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "Failed to load OpenCSG built-in API Key. Please sign in again or save an API Key.")
}

func cloudUserNamespace(user *csghub.User) (string, error) {
	namespace := user.PersonalNamespaceUUID()
	if namespace == "" {
		namespace = strings.TrimSpace(user.Username)
	}
	if namespace == "" {
		return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "OpenCSG user namespace is unavailable.")
	}
	return namespace, nil
}

func (s *Server) cloudProvisionAPIKeyName() (name string, stable bool, err error) {
	if deviceID, devErr := s.licenseDevice(); devErr == nil {
		var clean strings.Builder
		for _, r := range strings.ToLower(strings.TrimSpace(deviceID)) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				clean.WriteRune(r)
				if clean.Len() == 12 {
					break
				}
			}
		}
		if clean.Len() >= 8 {
			return "csglite-" + clean.String(), true, nil
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", false, err
	}
	return "csglite-" + hex.EncodeToString(random[:]), false, nil
}

func (s *Server) provisionCloudAPIKey(ctx context.Context, client *csghub.Client, user *csghub.User, serverURL, token string, revision uint64) (string, error) {
	s.cloudAPIKeyMu.Lock()
	defer s.cloudAPIKeyMu.Unlock()

	curServerURL, curToken, curAPIKey, curRevision := s.cloudCredentialsSnapshot()
	if curAPIKey != "" {
		return curAPIKey, nil
	}
	if curRevision != revision || curToken != token || curServerURL != serverURL {
		return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "OpenCSG login session changed. Please try again.")
	}

	namespace, err := cloudUserNamespace(user)
	if err != nil {
		return "", err
	}

	keyName, stable, err := s.cloudProvisionAPIKeyName()
	if err != nil {
		return "", inference.NewHTTPStatusError(http.StatusInternalServerError, "Failed to generate OpenCSG API Key name.")
	}
	createdKey, err := client.CreateAPIKey(ctx, namespace, keyName)
	if err != nil && stable {
		// On re-login or after clearing a local key on the same device, replace
		// only this device's prior csglite key so repeated logins stay within
		// the account's personal API key limit without touching other devices
		// or user-created keys.
		if replacedKey, replaced := s.replaceSameDeviceAPIKey(ctx, client, namespace, keyName); replaced {
			createdKey, err = replacedKey, nil
		}
	}
	if err != nil {
		if errors.Is(err, csghub.ErrAPIKeyLimitReached) {
			apiKeysURL := cloudDisplayURL(serverURL) + "/settings/api-keys"
			return "", inference.NewHTTPStatusError(http.StatusBadRequest, "OpenCSG API Key limit reached. Please delete an unused API Key at "+apiKeysURL+" or save an existing API Key in settings.")
		}
		return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "Failed to create OpenCSG API Key. Please sign in again or save an API Key.")
	}

	s.cloudLoginMu.Lock()
	defer s.cloudLoginMu.Unlock()
	if existing := strings.TrimSpace(s.cfg.OpenCSGAPIKey); existing != "" {
		return existing, nil
	}
	if s.cloudLoginRevision != revision || strings.TrimSpace(s.cfg.Token) != token || strings.TrimSpace(s.cfg.ServerURL) != serverURL {
		return "", inference.NewHTTPStatusError(http.StatusUnauthorized, "OpenCSG login session changed. Please try again.")
	}
	s.cfg.OpenCSGAPIKey = createdKey
	if err := config.Save(s.cfg); err != nil {
		log.Printf("cloud api key: saving provisioned key: %v", err)
	}
	return createdKey, nil
}

func (s *Server) replaceSameDeviceAPIKey(ctx context.Context, client *csghub.Client, namespace, keyName string) (string, bool) {
	keys, err := client.ListAPIKeys(ctx, namespace)
	if err != nil {
		return "", false
	}
	deleted := false
	for _, k := range keys {
		if k.ID <= 0 || strings.EqualFold(strings.TrimSpace(k.TokenType), "builtin") {
			continue
		}
		if strings.TrimSpace(k.TokenName) == keyName {
			if err := client.DeleteAPIKey(ctx, namespace, k.ID); err == nil {
				deleted = true
			}
		}
	}
	if !deleted {
		return "", false
	}
	createdKey, err := client.CreateAPIKey(ctx, namespace, keyName)
	if err != nil {
		return "", false
	}
	return createdKey, true
}

func (s *Server) builtinCloudAPIKey(ctx context.Context, client *csghub.Client, user *csghub.User) (string, error) {
	namespace, err := cloudUserNamespace(user)
	if err != nil {
		return "", err
	}
	apiKey, err := client.GetBuiltinAPIKey(ctx, namespace)
	if err != nil {
		return "", err
	}
	return apiKey, nil
}

func apiKeyDisplayPrefix(apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return ""
	}
	if len(apiKey) <= 10 {
		return apiKey
	}
	return apiKey[:6] + "..." + apiKey[len(apiKey)-4:]
}

func modelInfoListContains(models []api.ModelInfo, modelID string) bool {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return false
	}
	for _, item := range models {
		if strings.TrimSpace(item.Model) == modelID {
			return true
		}
	}
	return false
}

func (s *Server) cloudModelListContainsMatching(ctx context.Context, modelID string, matches func(api.ModelInfo) bool) bool {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return false
	}
	contains := func(models []api.ModelInfo) bool {
		for _, item := range models {
			if strings.TrimSpace(item.Model) == modelID && matches(item) {
				return true
			}
		}
		return false
	}

	models, err := s.listCloudModels(ctx, false)
	if err == nil && contains(models) {
		return true
	}
	if s == nil || s.cloud == nil {
		return false
	}
	models, err = s.refreshCloudModelsAfterMiss(ctx)
	return err == nil && contains(models)
}

func cloudPipelineTagMatcher(pipelineTags ...string) func(api.ModelInfo) bool {
	allowed := make(map[string]struct{}, len(pipelineTags))
	for _, tag := range pipelineTags {
		tag = strings.TrimSpace(strings.ToLower(tag))
		if tag != "" {
			allowed[tag] = struct{}{}
		}
	}
	return func(item api.ModelInfo) bool {
		_, ok := allowed[strings.TrimSpace(strings.ToLower(item.PipelineTag))]
		return ok
	}
}
