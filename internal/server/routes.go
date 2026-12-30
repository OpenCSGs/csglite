package server

import (
	"net/http"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/csghub"
	"github.com/opencsgs/csglite/internal/ctxcompress"
	"github.com/opencsgs/csglite/internal/license"
)

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/inference/runtimes", s.handleInferenceRuntimes)
	mux.HandleFunc("GET /api/tags", s.handleTags)
	mux.HandleFunc("GET /api/pipeline-tags", s.handlePipelineTags)
	mux.HandleFunc("GET /api/tags/manage", s.handleProviderTagsManageList)
	mux.HandleFunc("POST /api/tags/manage", s.handleProviderTagsManageAdd)
	mux.HandleFunc("PUT /api/tags/manage", s.handleProviderTagsManageReplace)
	mux.HandleFunc("PATCH /api/tags/manage", s.handleProviderTagsManageUpdate)
	mux.HandleFunc("DELETE /api/tags/manage", s.handleProviderTagsManageDelete)
	mux.HandleFunc("GET /api/models/search", s.handleLocalModelSearch)
	mux.HandleFunc("POST /api/models/upload", s.handleModelUpload)
	mux.HandleFunc("POST /api/models/upload/start", s.handleModelUploadStart)
	mux.HandleFunc("PUT /api/models/upload/{uploadID}/file", s.handleModelUploadFile)
	mux.HandleFunc("POST /api/models/upload/{uploadID}/complete", s.handleModelUploadComplete)
	mux.HandleFunc("DELETE /api/models/upload/{uploadID}", s.handleModelUploadCancel)
	mux.HandleFunc("GET /api/models/{model}/manifest", s.handleModelManifestByPublicID)
	mux.HandleFunc("GET /api/models/{namespace}/{name}/manifest", s.handleModelManifest)
	mux.HandleFunc("GET /api/models/{model}/config", s.handleModelConfigByPublicID)
	mux.HandleFunc("PUT /api/models/{model}/config", s.handleModelConfigUpdateByPublicID)
	mux.HandleFunc("GET /api/models/{namespace}/{name}/config", s.handleModelConfig)
	mux.HandleFunc("PUT /api/models/{namespace}/{name}/config", s.handleModelConfigUpdate)
	mux.HandleFunc("GET /api/models/{namespace}/{name}/files/{path...}", s.handleModelFile)
	mux.HandleFunc("GET /api/model-files/{artifactSource}/{namespace}/{name}/{path...}", s.handleModelFile)
	mux.HandleFunc("GET /api/ps", s.handlePs)
	mux.HandleFunc("POST /api/show", s.handleShow)
	mux.HandleFunc("POST /api/pull", s.handlePull)
	mux.HandleFunc("POST /api/pull/jobs", s.handlePullJobCreate)
	mux.HandleFunc("GET /api/pull/jobs/{jobID}", s.handlePullJobGet)
	mux.HandleFunc("DELETE /api/pull/jobs/{jobID}", s.handlePullJobCancel)
	mux.HandleFunc("DELETE /api/pull/partial", s.handlePartialModelPullDelete)
	mux.HandleFunc("POST /api/load", s.handleLoad)
	mux.HandleFunc("POST /api/stop", s.handleStop)
	mux.HandleFunc("DELETE /api/delete", s.handleDelete)
	mux.HandleFunc("POST /api/generate", s.handleGenerate)
	mux.HandleFunc("POST /api/chat", s.handleChat)

	mux.HandleFunc("GET /api/datasets", s.handleDatasetTags)
	mux.HandleFunc("GET /api/datasets/search", s.handleDatasetSearch)
	mux.HandleFunc("GET /api/datasets/{namespace}/{name}/manifest", s.handleDatasetManifest)
	mux.HandleFunc("GET /api/dataset-manifests/{artifactSource}/{namespace}/{name}", s.handleDatasetManifest)
	mux.HandleFunc("GET /api/datasets/{namespace}/{name}/export", s.handleLocalDatasetExport)
	mux.HandleFunc("POST /api/datasets/{namespace}/{name}/publish", s.handleLocalDatasetPublish)
	mux.HandleFunc("GET /api/datasets/{namespace}/{name}/files/{path...}", s.handleDatasetFile)
	mux.HandleFunc("GET /api/dataset-files/{artifactSource}/{namespace}/{name}/{path...}", s.handleDatasetFile)
	mux.HandleFunc("POST /api/datasets/show", s.handleDatasetShow)
	mux.HandleFunc("POST /api/datasets/files", s.handleDatasetFiles)
	mux.HandleFunc("POST /api/datasets/pull", s.handleDatasetPull)
	mux.HandleFunc("POST /api/datasets/pull/jobs", s.handleDatasetPullJobCreate)
	mux.HandleFunc("DELETE /api/datasets/pull/partial", s.handlePartialDatasetPullDelete)
	mux.HandleFunc("DELETE /api/datasets/delete", s.handleDatasetDelete)

	mux.HandleFunc("POST /v1/chat/completions", s.withContextCompression(ctxcompress.ProtocolOpenAIChat, s.handleOpenAIChatCompletions))
	mux.HandleFunc("POST /v1/embeddings", s.handleOpenAIEmbeddings)
	mux.HandleFunc("POST /v1/decisions", s.handleDecisions)
	mux.HandleFunc("POST /v1/decide", s.handleDecide)
	mux.HandleFunc("GET /v1/decide/info", s.handleDecideInfo)
	mux.HandleFunc("POST /v1/images/generations", s.handleOpenAIImagesGenerations)
	mux.HandleFunc("POST /v1/images/edits", s.handleOpenAIImagesEdits)
	mux.HandleFunc("POST /v1/audio/transcriptions", s.handleOpenAIAudioTranscriptions)
	mux.HandleFunc("POST /v1/audio/speech", s.handleOpenAIAudioSpeech)
	mux.HandleFunc("POST /v1/realtime/calls", s.handleRealtimeCalls)
	mux.HandleFunc("DELETE /v1/realtime/calls/{call_id}", s.handleRealtimeCallDelete)
	mux.HandleFunc("GET /v1/realtime", s.handleRealtimeWebSocket)
	mux.HandleFunc("GET /v1/realtime/transcription", s.handleRealtimeTranscriptionWebSocket)
	mux.HandleFunc("GET /v1/audio/transcriptions/realtime", s.handleRealtimeTranscriptionWebSocket)
	mux.HandleFunc("POST /api/images/jobs", s.handleImageGenerationJobCreate)
	mux.HandleFunc("GET /api/images/jobs", s.handleImageGenerationJobList)
	mux.HandleFunc("GET /api/images/jobs/{jobID}", s.handleImageGenerationJobGet)
	mux.HandleFunc("GET /api/images/jobs/{jobID}/result", s.handleImageGenerationJobResult)
	mux.HandleFunc("DELETE /api/images/jobs/{jobID}", s.handleImageGenerationJobCancel)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /v1/responses", s.handleOpenAIResponsesUnsupported)
	mux.HandleFunc("POST /v1/responses", s.withContextCompression(ctxcompress.ProtocolResponses, s.handleOpenAIResponses))
	mux.HandleFunc("POST /v1/messages", s.withContextCompression(ctxcompress.ProtocolAnthropic, s.handleAnthropicMessages))
	mux.HandleFunc("POST /v1/messages/count_tokens", s.handleAnthropicCountTokens)
	mux.HandleFunc("POST /anthropic/messages", s.withContextCompression(ctxcompress.ProtocolAnthropic, s.handleAnthropicMessages))
	mux.HandleFunc("POST /anthropic/messages/count_tokens", s.handleAnthropicCountTokens)
	mux.HandleFunc("POST /anthropic/v1/messages", s.withContextCompression(ctxcompress.ProtocolAnthropic, s.handleAnthropicMessages))
	mux.HandleFunc("POST /anthropic/v1/messages/count_tokens", s.handleAnthropicCountTokens)
	s.registerProviderInferenceRoutes(mux)
	s.registerGatewayInferenceRoutes(mux, true)
	s.registerGatewayToolRoutes(mux)
	mux.HandleFunc("POST /ai-gateway/realtime/calls", s.handleRealtimeCalls)
	mux.HandleFunc("DELETE /ai-gateway/realtime/calls/{call_id}", s.handleRealtimeCallDelete)

	// New: marketplace, system, logs, settings
	mux.HandleFunc("GET /api/marketplace/models", s.handleMarketplaceModels)
	mux.HandleFunc("POST /api/marketplace/models/extra", s.handleMarketplaceModelExtras)
	mux.HandleFunc("GET /api/marketplace/models/{namespace}/{name}", s.handleMarketplaceModelDetail)
	mux.HandleFunc("GET /api/marketplace/datasets", s.handleMarketplaceDatasets)
	mux.HandleFunc("GET /api/marketplace/datasets/{namespace}/{name}", s.handleMarketplaceDatasetDetail)
	mux.HandleFunc("GET /api/marketplace/datasets/{namespace}/{name}/extras", s.handleMarketplaceDatasetExtras)
	mux.HandleFunc("GET /api/system", s.handleSystem)
	mux.HandleFunc("POST /api/system/open-external", s.handleDesktopOpenExternal)
	mux.HandleFunc("GET /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/settings", s.handleSettingsUpdate)
	mux.HandleFunc("POST /api/settings/directories", s.handleSettingsDirectories)
	mux.HandleFunc("GET /api/image-runtime", s.handleImageRuntimeStatus)
	mux.HandleFunc("POST /api/image-runtime/install", s.handleImageRuntimeInstall)
	mux.HandleFunc("GET /api/asr-runtime", s.handleASRRuntimeStatus)
	mux.HandleFunc("POST /api/asr-runtime/install", s.handleASRRuntimeInstall)
	mux.HandleFunc("GET /api/tts-voices", s.handleTTSVoices)
	mux.HandleFunc("GET /api/tts-runtime", s.handleTTSRuntimeStatus)
	mux.HandleFunc("POST /api/tts-runtime/install", s.handleTTSRuntimeInstall)
	mux.HandleFunc("GET /api/api-keys", s.handleAPIKeysList)
	mux.HandleFunc("POST /api/api-keys/settings", s.handleAPIKeysSettingsUpdate)
	mux.HandleFunc("POST /api/api-keys", s.handleAPIKeyCreate)
	mux.HandleFunc("DELETE /api/api-keys/{id}", s.handleAPIKeyDelete)
	mux.HandleFunc("GET /api/api-usage", s.handleAPIUsage)
	mux.HandleFunc("GET /api/observability/requests", s.handleObservabilityRequests)
	mux.HandleFunc("GET /api/observability/requests/{id}", s.handleObservabilityRequest)
	mux.HandleFunc("GET /api/observability/facets", s.handleObservabilityFacets)
	mux.HandleFunc("GET /api/observability/traces", s.handleObservabilityTraces)
	mux.HandleFunc("GET /api/observability/traces/{traceID}", s.handleObservabilityTrace)
	mux.HandleFunc("POST /api/observability/dataset-exports/preview", s.handleDatasetExportPreview)
	mux.HandleFunc("POST /api/observability/dataset-exports", s.handleDatasetExportCreate)
	mux.HandleFunc("GET /api/observability/dataset-export-jobs/{jobID}", s.handleDatasetExportJob)
	mux.HandleFunc("GET /api/observability/dataset-exports/{exportID}/download", s.handleDatasetExportDownload)
	mux.HandleFunc("DELETE /api/observability", s.handleObservabilityClear)
	// Third-party providers
	mux.HandleFunc("GET /api/providers", s.handleProvidersList)
	mux.HandleFunc("POST /api/providers/validate", s.handleProviderValidate)
	mux.HandleFunc("POST /api/providers", s.handleProviderCreate)
	mux.HandleFunc("PUT /api/providers/{id}", s.handleProviderUpdate)
	mux.HandleFunc("DELETE /api/providers/{id}", s.handleProviderDelete)
	mux.HandleFunc("GET /api/provider-pools", s.handleProviderPoolsList)
	mux.HandleFunc("POST /api/provider-pools", s.handleProviderPoolCreate)
	mux.HandleFunc("PUT /api/provider-pools/{id}", s.handleProviderPoolUpdate)
	mux.HandleFunc("DELETE /api/provider-pools/{id}", s.handleProviderPoolDelete)
	mux.HandleFunc("GET /api/cloud/auth", s.handleCloudAuthStatus)
	mux.HandleFunc("POST /api/cloud/auth/login", s.handleCloudBrowserLogin)
	mux.HandleFunc("GET /api/cloud/auth/callback", s.handleCloudBrowserCallback)
	mux.HandleFunc("POST /api/cloud/auth/reload", s.handleCloudAuthReload)
	mux.HandleFunc("GET /api/cloud/balance", s.handleCloudAccountBalance)
	mux.HandleFunc("POST /api/cloud/auth/token", s.handleCloudAuthTokenSave)
	mux.HandleFunc("DELETE /api/cloud/auth/token", s.handleCloudAuthTokenDelete)
	mux.HandleFunc("POST /api/cloud/api-key", s.handleCloudAPIKeySave)
	mux.HandleFunc("DELETE /api/cloud/api-key", s.handleCloudAPIKeyDelete)
	// Edge serving: offer approved local models to the CSGHub AI gateway
	// through an outbound tunnel. Every edition may use it; how many models
	// may be contributed is capped by quota.lite.max_edge_models.
	mux.HandleFunc("GET /api/edge", s.withEdge(s.handleEdgeStatus))
	mux.HandleFunc("PUT /api/edge", s.withEdge(s.handleEdgeSetEnabled))
	mux.HandleFunc("GET /api/edge/applications", s.withEdge(s.handleEdgeApplications))
	mux.HandleFunc("POST /api/edge/applications", s.withEdge(s.handleEdgeSubmit))
	mux.HandleFunc("POST /api/edge/applications/{id}/withdraw", s.withEdge(s.handleEdgeWithdraw))
	mux.HandleFunc("GET /api/edge/earnings", s.withEdge(s.handleEdgeEarnings))
	mux.HandleFunc("GET /api/edge/balance", s.withEdge(s.handleEdgeBalance))
	mux.HandleFunc("GET /api/edge/statements", s.withEdge(s.handleEdgeStatements))
	// LAN compute cluster. The feature is open to every edition; the member
	// cap is what the license controls (quota.lite.max_cluster_nodes), checked
	// where a node joins or is invited.
	mux.HandleFunc("GET /api/cluster", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleGet }))
	mux.HandleFunc("POST /api/cluster", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleCreate }))
	mux.HandleFunc("DELETE /api/cluster", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleLeave }))
	mux.HandleFunc("GET /api/cluster/summary", s.handleClusterSummary)
	mux.HandleFunc("POST /api/cluster/enable", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleEnable }))
	mux.HandleFunc("POST /api/cluster/disable", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDisable }))
	mux.HandleFunc("POST /api/cluster/join", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleJoin }))
	mux.HandleFunc("GET /api/cluster/token", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleToken }))
	mux.HandleFunc("POST /api/cluster/token/rotate", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleTokenRotate }))
	mux.HandleFunc("GET /api/cluster/code", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleCode }))
	mux.HandleFunc("GET /api/cluster/discovered", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDiscovered }))
	mux.HandleFunc("POST /api/cluster/invite", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleInvite }))
	mux.HandleFunc("PUT /api/cluster/nodes/{uuid}", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleNodeUpdate }))
	mux.HandleFunc("DELETE /api/cluster/nodes/{uuid}", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleNodeRemove }))
	mux.HandleFunc("POST /api/cluster/nodes/{uuid}/state", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleNodeState }))
	mux.HandleFunc("POST /api/cluster/nodes/{uuid}/models/pull", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleNodePull }))
	mux.HandleFunc("GET /api/cluster/deployments", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDeployments }))
	mux.HandleFunc("POST /api/cluster/deployments", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDeploymentCreate }))
	mux.HandleFunc("POST /api/cluster/nodes/{uuid}/models/action", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleModelAction }))
	mux.HandleFunc("PUT /api/cluster/deployments/{id}", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDeploymentUpdate }))
	mux.HandleFunc("DELETE /api/cluster/deployments/{id}", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDeploymentDelete }))
	mux.HandleFunc("GET /api/cluster/models", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleModels }))
	mux.HandleFunc("POST /api/cluster/models/sync", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleModelSync }))
	mux.HandleFunc("GET /api/cluster/explain", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleExplain }))
	mux.HandleFunc("GET /api/cluster/recommendations", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleRecommendations }))
	mux.HandleFunc("PUT /api/cluster/settings", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleSettingsUpdate }))
	mux.HandleFunc("GET /api/cluster/capabilities", s.requireFeature(license.FeatureDistributedCluster)(s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleCapabilities })))
	mux.HandleFunc("POST /api/cluster/capabilities/refresh", s.requireFeature(license.FeatureDistributedCluster)(s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleCapabilitiesRefresh })))
	// Distributed container cluster orchestration (EE). Write/preflight/start/publish
	// routes are gated; read/logs/stop/delete remain ungated so expired-license
	// operators can still inspect and cleanly remove running containers.
	mux.HandleFunc("POST /api/cluster/distributed-deployments/preflight", s.requireFeature(license.FeatureDistributedCluster)(s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedPreflight })))
	mux.HandleFunc("POST /api/cluster/distributed-deployments", s.requireFeature(license.FeatureDistributedCluster)(s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentCreate })))
	mux.HandleFunc("PUT /api/cluster/distributed-deployments/{id}", s.requireFeature(license.FeatureDistributedCluster)(s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentUpdate })))
	mux.HandleFunc("POST /api/cluster/distributed-deployments/{id}/start", s.requireFeature(license.FeatureDistributedCluster)(s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentStart })))
	mux.HandleFunc("POST /api/cluster/distributed-deployments/{id}/publish", s.requireFeature(license.FeatureDistributedCluster)(s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentPublish })))
	mux.HandleFunc("GET /api/cluster/distributed-deployments", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeployments }))
	mux.HandleFunc("GET /api/cluster/distributed-deployments/{id}", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentGet }))
	mux.HandleFunc("GET /api/cluster/distributed-deployments/{id}/logs", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentLogs }))
	mux.HandleFunc("POST /api/cluster/distributed-deployments/{id}/stop", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentStop }))
	mux.HandleFunc("DELETE /api/cluster/distributed-deployments/{id}", s.withCluster(func(m *cluster.Manager) http.HandlerFunc { return m.Admin().HandleDistributedDeploymentDelete }))
	mux.HandleFunc("GET /api/license", s.handleLicenseGet)
	mux.HandleFunc("GET /api/license/usage", s.handleLicenseDeviceUsage)
	mux.HandleFunc("PUT /api/license", s.handleLicenseImport)
	mux.HandleFunc("DELETE /api/license", s.handleLicenseDelete)
	mux.HandleFunc("POST /api/license/verify", s.handleLicenseVerify)
	mux.HandleFunc("GET /api/license/features", s.handleLicenseFeatures)
	mux.HandleFunc("GET /api/license/cloud", s.handleLicenseCloudGet)
	mux.HandleFunc("POST /api/license/cloud/import", s.handleLicenseCloudImport)
	mux.HandleFunc("POST /api/shutdown", s.handleShutdown)
	mux.HandleFunc("GET /api/logs", s.handleLogs)
	mux.HandleFunc("GET /api/apps", s.handleApps)
	mux.HandleFunc("POST /api/apps/install", s.handleAppInstall)
	mux.HandleFunc("POST /api/apps/uninstall", s.handleAppUninstall)
	mux.HandleFunc("POST /api/apps/start", s.handleAppStart)
	mux.HandleFunc("POST /api/apps/stop", s.handleAppStop)
	mux.HandleFunc("POST /api/apps/open", s.handleAppOpen)
	mux.HandleFunc("POST /api/apps/model", s.handleAppModelSave)
	mux.HandleFunc("POST /api/apps/provider", s.handleAppProviderSwitch)
	mux.HandleFunc("POST /api/apps/path", s.handleAppSetPath)
	mux.HandleFunc("GET /api/apps/logs", s.handleAppLogs)
	mux.HandleFunc("GET /api/apps/shell/{id}/ws", s.handleAppShellWS)
	mux.HandleFunc("POST /api/apps/shell/{id}/close", s.handleAppShellClose)

	// Conversation history
	mux.HandleFunc("GET /api/conversations", s.handleConversationsList)
	mux.HandleFunc("POST /api/conversations", s.handleConversationCreate)
	mux.HandleFunc("GET /api/conversations/search", s.handleConversationsSearch)
	mux.HandleFunc("GET /api/conversations/{id}", s.handleConversationGet)
	mux.HandleFunc("PUT /api/conversations/{id}", s.handleConversationUpdate)
	mux.HandleFunc("DELETE /api/conversations/{id}", s.handleConversationDelete)

	// Upgrade API
	mux.HandleFunc("GET /api/upgrade/check", s.handleUpgradeCheck)
	mux.HandleFunc("POST /api/upgrade", s.handleUpgrade)

	// Static files: serve embedded web UI or dev fallback
	if s.cfg.DesktopMode {
		// Public login assets are bundled with the shared frontend, but the
		// desktop shell always establishes its session through bootstrap.
		for _, path := range []string{"/login", "/login.html"} {
			mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/", http.StatusSeeOther)
			})
		}
	}
	mux.HandleFunc("GET /auth/session", func(w http.ResponseWriter, r *http.Request) {
		// Desktop requests have already passed desktopAuthMiddleware.
		if !s.cfg.DesktopMode {
			writeError(w, 401, "console session required")
			return
		}
		writeJSON(w, 200, map[string]any{"authenticated": true, "access_mode": "local", "role": "administrator", "instance_name": consoleInstanceName()})
	})
	if hasEmbeddedStatic() {
		mux.Handle("GET /", staticHandler())
	} else {
		mux.Handle("GET /", devStaticHandler("web/dist"))
	}

	return correlationMiddleware(LogMiddleware(
		s.desktopAuthMiddleware(s.corsMiddleware(sensitiveOriginGuard(s.apiAuthMiddleware(
			s.observabilityMiddleware(providerPoolUsageMiddleware(mux)),
		)))),
	))
}

func (s *Server) externalAPIRoutes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/tags", s.handleTags)
	mux.HandleFunc("GET /api/pipeline-tags", s.handlePipelineTags)
	mux.HandleFunc("GET /api/ps", s.handlePs)
	mux.HandleFunc("POST /api/show", s.handleShow)
	mux.HandleFunc("POST /api/load", s.handleLoad)
	mux.HandleFunc("POST /api/stop", s.handleStop)
	mux.HandleFunc("POST /api/generate", s.handleGenerate)
	mux.HandleFunc("POST /api/chat", s.handleChat)
	mux.HandleFunc("GET /api/models/{model}/manifest", s.handleModelManifestByPublicID)
	mux.HandleFunc("GET /api/models/{namespace}/{name}/manifest", s.handleModelManifest)
	mux.HandleFunc("GET /api/models/{model}/config", s.handleModelConfigByPublicID)
	mux.HandleFunc("PUT /api/models/{model}/config", s.handleModelConfigUpdateByPublicID)
	mux.HandleFunc("GET /api/models/{namespace}/{name}/config", s.handleModelConfig)
	mux.HandleFunc("PUT /api/models/{namespace}/{name}/config", s.handleModelConfigUpdate)
	mux.HandleFunc("GET /api/models/{namespace}/{name}/files/{path...}", s.handleModelFile)
	mux.HandleFunc("GET /api/model-files/{artifactSource}/{namespace}/{name}/{path...}", s.handleModelFile)
	mux.HandleFunc("GET /api/datasets/{namespace}/{name}/manifest", s.handleDatasetManifest)
	mux.HandleFunc("GET /api/dataset-manifests/{artifactSource}/{namespace}/{name}", s.handleDatasetManifest)
	mux.HandleFunc("GET /api/datasets/{namespace}/{name}/files/{path...}", s.handleDatasetFile)
	mux.HandleFunc("GET /api/dataset-files/{artifactSource}/{namespace}/{name}/{path...}", s.handleDatasetFile)

	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /v1/responses", s.handleOpenAIResponsesUnsupported)
	mux.HandleFunc("POST /v1/chat/completions", s.withContextCompression(ctxcompress.ProtocolOpenAIChat, s.handleOpenAIChatCompletions))
	mux.HandleFunc("POST /v1/embeddings", s.handleOpenAIEmbeddings)
	mux.HandleFunc("POST /v1/decisions", s.handleDecisions)
	mux.HandleFunc("POST /v1/decide", s.handleDecide)
	mux.HandleFunc("GET /v1/decide/info", s.handleDecideInfo)
	mux.HandleFunc("POST /v1/images/generations", s.handleOpenAIImagesGenerations)
	mux.HandleFunc("POST /v1/images/edits", s.handleOpenAIImagesEdits)
	mux.HandleFunc("POST /v1/audio/transcriptions", s.handleOpenAIAudioTranscriptions)
	mux.HandleFunc("POST /v1/responses", s.withContextCompression(ctxcompress.ProtocolResponses, s.handleOpenAIResponses))
	mux.HandleFunc("POST /v1/messages", s.withContextCompression(ctxcompress.ProtocolAnthropic, s.handleAnthropicMessages))
	mux.HandleFunc("POST /v1/messages/count_tokens", s.handleAnthropicCountTokens)
	mux.HandleFunc("POST /anthropic/messages", s.withContextCompression(ctxcompress.ProtocolAnthropic, s.handleAnthropicMessages))
	mux.HandleFunc("POST /anthropic/messages/count_tokens", s.handleAnthropicCountTokens)
	mux.HandleFunc("POST /anthropic/v1/messages", s.withContextCompression(ctxcompress.ProtocolAnthropic, s.handleAnthropicMessages))
	mux.HandleFunc("POST /anthropic/v1/messages/count_tokens", s.handleAnthropicCountTokens)
	s.registerProviderInferenceRoutes(mux)
	s.registerGatewayInferenceRoutes(mux, true)
	s.registerGatewayToolRoutes(mux)
	mux.HandleFunc("POST /ai-gateway/realtime/calls", s.handleRealtimeCalls)
	mux.HandleFunc("DELETE /ai-gateway/realtime/calls/{call_id}", s.handleRealtimeCallDelete)

	return correlationMiddleware(LogMiddleware(
		desktopExternalAPIMiddleware(s.apiAuthMiddleware(
			s.observabilityMiddleware(providerPoolUsageMiddleware(mux)),
		)),
	))
}

func (s *Server) authCallbackRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cloud/auth/callback", s.handleCloudAuthCallback)
	mux.HandleFunc("GET "+csghub.OAuthCallbackPath, s.handleOAuthCallback)
	return mux
}

func desktopExternalAPIMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			writeError(w, http.StatusForbidden, "browser origins are not allowed on the desktop API")
			return
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.DesktopMode {
			if origin := r.Header.Get("Origin"); origin != "" && isAllowedDesktopOrigin(r) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Add("Vary", "Origin")
			}
		} else if !isSensitiveLocalPath(r.URL.Path) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, X-B3-TraceId, X-CSGLite-Request-ID, X-CSGLite-Trace-ID, X-CSGLite-Thread-ID")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Range, Authorization, x-api-key, X-Request-ID, X-B3-TraceId, X-CSGLite-Desktop-Token, X-CSGLite-Trace-ID, X-CSGLite-Thread-ID")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
