package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/correlation"
	"github.com/opencsgs/csglite/internal/ctxcompress"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/observability"
)

const (
	observabilityRequestIDHeader = "X-CSGLite-Request-ID"
	observabilityTraceIDHeader   = correlation.TraceIDHeader
	observabilityThreadIDHeader  = correlation.ThreadIDHeader
	observabilityBodyLimit       = 1024 * 1024
	observabilityUsageTailLimit  = 64 * 1024
)

type observationContextKey struct{}

type observationMetadata struct {
	mu           sync.Mutex
	model        string
	source       string
	sourceType   string
	sourceName   string
	pool         *apiUsagePoolMetadata
	inputTokens  int64
	outputTokens int64
	compression  observationCompression
}

type observationMetadataSnapshot struct {
	model        string
	source       string
	sourceType   string
	sourceName   string
	pool         *apiUsagePoolMetadata
	inputTokens  int64
	outputTokens int64
	compression  observationCompression
}

// observationCompression is what context compression did to the request.
type observationCompression struct {
	mode        string
	blocks      int64
	compressed  int64
	bytesBefore int64
	bytesAfter  int64
	tokensSaved int64
}

func (m *observationMetadata) setContextCompression(mode string, stats ctxcompress.Stats) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compression = observationCompression{
		mode:        mode,
		blocks:      int64(stats.Blocks),
		compressed:  int64(stats.Compressed),
		bytesBefore: int64(stats.BytesBefore),
		bytesAfter:  int64(stats.BytesAfter),
		tokensSaved: int64(stats.TokensSaved),
	}
}

func observationFromContext(ctx context.Context) *observationMetadata {
	metadata, _ := ctx.Value(observationContextKey{}).(*observationMetadata)
	return metadata
}

func (m *observationMetadata) setUsage(model, source, sourceType, sourceName string, inputTokens, outputTokens int64, pool *apiUsagePoolMetadata) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.model = strings.TrimSpace(model)
	m.source = strings.TrimSpace(source)
	m.sourceType = strings.TrimSpace(sourceType)
	m.sourceName = strings.TrimSpace(sourceName)
	m.inputTokens = inputTokens
	m.outputTokens = outputTokens
	if pool != nil {
		copy := *pool
		m.pool = &copy
	}
}

// setFailedRoute attributes a failed provider pool request to the member that
// failed, unless the handler already recorded usage for the request.
func (m *observationMetadata) setFailedRoute(source string, pool *apiUsagePoolMetadata) {
	if m == nil || pool == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pool != nil {
		return
	}
	if m.model == "" {
		m.model = pool.PoolModel
	}
	m.source = strings.TrimSpace(source)
	m.sourceType = ""
	m.sourceName = ""
	copy := *pool
	m.pool = &copy
}

func (m *observationMetadata) snapshot() observationMetadataSnapshot {
	if m == nil {
		return observationMetadataSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot := observationMetadataSnapshot{
		model:        m.model,
		source:       m.source,
		sourceType:   m.sourceType,
		sourceName:   m.sourceName,
		inputTokens:  m.inputTokens,
		outputTokens: m.outputTokens,
		compression:  m.compression,
	}
	if m.pool != nil {
		pool := *m.pool
		snapshot.pool = &pool
	}
	return snapshot
}

type observationResponseWriter struct {
	http.ResponseWriter
	status     int
	firstWrite time.Time
	body       bytes.Buffer
	usageTail  []byte
	truncated  bool
	omitBody   bool
	bytes      int64
}

func (w *observationResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *observationResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.firstWrite.IsZero() {
		w.firstWrite = time.Now()
	}
	w.capture(p)
	return w.ResponseWriter.Write(p)
}

func (w *observationResponseWriter) capture(p []byte) {
	w.bytes += int64(len(p))
	if w.omitBody && w.status < http.StatusBadRequest {
		return
	}
	w.captureUsageTail(p)
	remaining := observabilityBodyLimit - w.body.Len()
	if remaining <= 0 {
		w.truncated = true
		return
	}
	if len(p) > remaining {
		_, _ = w.body.Write(p[:remaining])
		w.truncated = true
		return
	}
	_, _ = w.body.Write(p)
}

func (w *observationResponseWriter) captureUsageTail(p []byte) {
	w.usageTail = appendUsageTail(w.usageTail, p)
}

// appendUsageTail keeps only the newest observabilityUsageTailLimit bytes, the
// region where a streamed response advertises its token usage.
func appendUsageTail(tail []byte, p []byte) []byte {
	if len(p) >= observabilityUsageTailLimit {
		return append(tail[:0], p[len(p)-observabilityUsageTailLimit:]...)
	}
	overflow := len(tail) + len(p) - observabilityUsageTailLimit
	if overflow > 0 {
		copy(tail, tail[overflow:])
		tail = tail[:len(tail)-overflow]
	}
	return append(tail, p...)
}

func (w *observationResponseWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *observationResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) observabilityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isObservedRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		startedAt := time.Now().UTC()
		values, ok := correlation.FromContext(r.Context())
		if !ok {
			values = correlation.FromHeaders(r.Header)
			r = r.WithContext(correlation.WithContext(r.Context(), values))
		}
		requestID := newObservationID("req")
		traceID := values.TraceID
		threadID := values.ThreadID
		correlation.ApplyResponseHeaders(w.Header(), values)
		w.Header().Set(observabilityRequestIDHeader, requestID)

		requestCapture := captureObservationRequest(r)
		defer requestCapture.finish()
		protocol := observationProtocol(r.URL.Path)
		metadata := &observationMetadata{}
		ctx := context.WithValue(r.Context(), observationContextKey{}, metadata)
		ctx, cacheCollector := inference.WithCacheUsageCollector(ctx)
		ow := &observationResponseWriter{ResponseWriter: w, omitBody: observationOmitsResponsePayload(protocol)}
		next.ServeHTTP(ow, r.WithContext(ctx))
		requestCapture.finish()
		requestBody := requestCapture.body.Bytes()
		capturedRequest, requestTruncated := limitedBody(sanitizeObservationBody(requestBody))
		requestTruncated = requestTruncated || requestCapture.truncated

		completedAt := time.Now().UTC()
		if ow.status == 0 {
			ow.status = http.StatusOK
		}
		snapshot := metadata.snapshot()
		if snapshot.model == "" {
			snapshot.model, snapshot.source = observationRequestModelAndSource(requestBody)
		}
		if snapshot.sourceType == "" {
			resolvedSource, sourceType, sourceName := s.resolveAPIUsageSource(context.Background(), snapshot.model, snapshot.source)
			snapshot.source, snapshot.sourceType, snapshot.sourceName = resolvedSource, sourceType, sourceName
		}
		keyID, keyName := apiUsageBuiltinKeyID, apiUsageBuiltinKeyName
		if key, ok := authenticatedAPIKey(r.WithContext(ctx)); ok {
			keyID, keyName = key.ID, key.Name
		}
		// A request served to the CSGHub gateway belongs to a remote caller:
		// keep only its metadata, never its prompt or completion.
		edgeID, fromEdge := edgeRequestID(r.Context())
		if fromEdge {
			keyID, keyName = edgeAPIKeyID, edgeAPIKeyName
			values.RequestID = edgeID
			capturedRequest, requestTruncated = nil, false
		}
		status := "completed"
		if ow.status >= http.StatusBadRequest {
			status = "failed"
		}
		responseBody := sanitizeObservationBody(ow.body.Bytes())
		if ow.omitBody && ow.status < http.StatusBadRequest {
			responseBody, _ = json.Marshal(map[string]any{"content_type": ow.Header().Get("Content-Type"), "bytes": ow.bytes, "payload_omitted": true})
		}
		if fromEdge {
			responseBody = nil
		}
		responseUsage := observationResponseUsageFromBodies(ow.body.Bytes(), ow.usageTail)
		hasMeaningfulTokenUsage := responseUsage.inputTokens > 0 ||
			responseUsage.outputTokens > 0 ||
			responseUsage.totalTokens > 0
		if hasMeaningfulTokenUsage {
			if responseUsage.hasInputTokens {
				snapshot.inputTokens = responseUsage.inputTokens
			}
			if responseUsage.hasOutputTokens {
				snapshot.outputTokens = responseUsage.outputTokens
			}
		}
		inferenceCacheUsage := cacheCollector.Snapshot()
		if !responseUsage.hasCacheUsage || responseUsage.eligibleTokens <= 0 {
			responseUsage.readTokens = inferenceCacheUsage.ReadInputTokens
			responseUsage.creationTokens = inferenceCacheUsage.CreationInputTokens
			responseUsage.eligibleTokens = inferenceCacheUsage.EligibleInputTokens
		}
		snapshot.inputTokens = max(snapshot.inputTokens, responseUsage.eligibleTokens)
		pricingModel := snapshot.model
		if snapshot.pool != nil && snapshot.pool.MemberModel != "" {
			pricingModel = snapshot.pool.MemberModel
		}
		costSnapshot, estimatedCost := s.requestPricingSnapshot(
			snapshot.source, pricingModel, snapshot.inputTokens, snapshot.outputTokens,
		)
		record := observability.RequestRecord{
			ID:                    requestID,
			RequestID:             values.RequestID,
			TraceID:               traceID,
			B3TraceID:             values.B3TraceID,
			ThreadID:              threadID,
			StartedAt:             startedAt,
			CompletedAt:           completedAt,
			Method:                r.Method,
			Path:                  r.URL.Path,
			Protocol:              protocol,
			Status:                status,
			StatusCode:            ow.status,
			Stream:                observationRequestStreams(requestBody) || strings.HasPrefix(ow.Header().Get("Content-Type"), "text/event-stream"),
			Model:                 snapshot.model,
			Source:                snapshot.source,
			SourceType:            snapshot.sourceType,
			SourceName:            snapshot.sourceName,
			APIKeyID:              keyID,
			APIKeyName:            keyName,
			InputTokens:           snapshot.inputTokens,
			OutputTokens:          snapshot.outputTokens,
			PriceInputPerMillion:  costSnapshot.InputPerMillion,
			PriceOutputPerMillion: costSnapshot.OutputPerMillion,
			EstimatedCost:         estimatedCost,
			CostCurrency:          costSnapshot.Currency,
			CostKnown:             costSnapshot.Known,
			CacheReadInputTokens:  responseUsage.readTokens,
			CacheCreationTokens:   responseUsage.creationTokens,
			CacheEligibleTokens:   responseUsage.eligibleTokens,
			DurationMS:            completedAt.Sub(startedAt).Milliseconds(),
			RequestBody:           string(capturedRequest),
			ResponseBody:          string(responseBody),
			RequestBodyTruncated:  requestTruncated,
			ResponseBodyTruncated: ow.truncated,

			ContextCompressionMode:  snapshot.compression.mode,
			ContextBlocks:           snapshot.compression.blocks,
			ContextCompressedBlocks: snapshot.compression.compressed,
			ContextBytesBefore:      snapshot.compression.bytesBefore,
			ContextBytesAfter:       snapshot.compression.bytesAfter,
			ContextTokensSaved:      snapshot.compression.tokensSaved,
		}
		if !ow.firstWrite.IsZero() && observationHasTextTokens(record.Protocol) {
			record.FirstTokenLatencyMS = ow.firstWrite.Sub(startedAt).Milliseconds()
		}
		if snapshot.pool != nil {
			record.PoolID = snapshot.pool.PoolID
			record.PoolName = snapshot.pool.PoolName
			record.PoolModel = snapshot.pool.PoolModel
			record.ActualMemberID = snapshot.pool.ActualMemberID
			record.MemberModel = snapshot.pool.MemberModel
			record.PoolPolicy = snapshot.pool.Policy
			record.FallbackCount = snapshot.pool.FallbackCount
			record.LimitedCount = snapshot.pool.LimitedCount
		}
		if status == "failed" {
			record.ErrorMessage = observationErrorMessage(responseBody)
		}
		if err := s.addObservation(record); err != nil {
			log.Printf("OBSERVABILITY: save request %s failed: %v", requestID, err)
		}
	})
}

func (s *Server) addObservation(record observability.RequestRecord) error {
	s.observabilityMu.RLock()
	if s.observability == nil {
		s.observabilityMu.RUnlock()
		return nil
	}
	if err := s.observability.Add(context.Background(), record); err != nil {
		s.observabilityMu.RUnlock()
		return err
	}
	now := time.Now().Unix()
	nextCleanup := s.observabilityCleanupAt.Load()
	if now >= nextCleanup && s.observabilityCleanupAt.CompareAndSwap(nextCleanup, now+int64((6*time.Hour)/time.Second)) {
		retentionDays := config.ObservabilityRetentionDays(s.cfg.Observability)
		if _, err := s.observability.Cleanup(context.Background(), retentionDays); err != nil {
			log.Printf("OBSERVABILITY: retention cleanup failed: %v", err)
		}
	}
	s.observabilityMu.RUnlock()
	return nil
}

func isObservedRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost {
		return false
	}
	switch providerRouteLegacyPath(r.URL.Path) {
	case "/api/chat", "/api/generate", "/v1/chat/completions", "/v1/responses",
		"/v1/messages", "/anthropic/messages", "/anthropic/v1/messages", "/v1/decisions", "/v1/decide",
		"/v1/embeddings", "/v1/images/generations", "/v1/images/edits", "/v1/audio/transcriptions", "/v1/audio/speech":
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/providers/") &&
		(strings.HasSuffix(r.URL.Path, "/v1/chat/completions") ||
			strings.HasSuffix(r.URL.Path, "/v1/responses") ||
			strings.HasSuffix(r.URL.Path, "/v1/messages") ||
			strings.HasSuffix(r.URL.Path, "/v1/decisions"))
}

func observationProtocol(path string) string {
	switch {
	case strings.HasSuffix(path, "/decisions"), strings.HasSuffix(path, "/decide"):
		return "decisions"
	case strings.HasSuffix(path, "/embeddings"):
		return "embeddings"
	case strings.HasSuffix(path, "/images/generations"):
		return "images/generations"
	case strings.HasSuffix(path, "/images/edits"):
		return "images/edits"
	case strings.HasSuffix(path, "/audio/transcriptions"):
		return "audio/transcriptions"
	case strings.HasSuffix(path, "/audio/speech"):
		return "audio/speech"
	case strings.HasSuffix(path, "/chat/completions"):
		return "openai"
	case strings.HasSuffix(path, "/responses"):
		return "responses"
	case strings.HasSuffix(path, "/messages"):
		return "anthropic"
	default:
		return "lite"
	}
}

func observationRequestModelAndSource(body []byte) (string, string) {
	var value struct {
		Model  string `json:"model"`
		Source string `json:"source"`
	}
	_ = json.Unmarshal(body, &value)
	return strings.TrimSpace(value.Model), strings.TrimSpace(value.Source)
}

type observationResponseUsage struct {
	inputTokens     int64
	outputTokens    int64
	totalTokens     int64
	readTokens      int64
	creationTokens  int64
	eligibleTokens  int64
	hasInputTokens  bool
	hasOutputTokens bool
	hasTotalTokens  bool
	hasCacheUsage   bool
}

func observationResponseUsageFromBodies(bodies ...[]byte) observationResponseUsage {
	var result observationResponseUsage
	for _, body := range bodies {
		collectObservationResponseBodyUsage(body, &result)
	}
	if result.hasTotalTokens {
		switch {
		case result.hasInputTokens && !result.hasOutputTokens && result.totalTokens >= result.inputTokens:
			result.outputTokens = result.totalTokens - result.inputTokens
			result.hasOutputTokens = true
		case result.hasOutputTokens && !result.hasInputTokens && result.totalTokens >= result.outputTokens:
			result.inputTokens = result.totalTokens - result.outputTokens
			result.hasInputTokens = true
		}
	}
	return result
}

func collectObservationResponseBodyUsage(body []byte, result *observationResponseUsage) {
	var value any
	if json.Unmarshal(body, &value) == nil {
		collectObservationResponseUsage(value, result)
		return
	}
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) {
			line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		}
		if len(line) == 0 || bytes.Equal(line, []byte("[DONE]")) {
			continue
		}
		value = nil
		if json.Unmarshal(line, &value) == nil {
			collectObservationResponseUsage(value, result)
		}
	}
}

func collectObservationResponseUsage(value any, result *observationResponseUsage) {
	switch typed := value.(type) {
	case map[string]any:
		updateObservationResponseUsage(typed, result)
		for _, child := range typed {
			collectObservationResponseUsage(child, result)
		}
	case []any:
		for _, child := range typed {
			collectObservationResponseUsage(child, result)
		}
	}
}

func updateObservationResponseUsage(value map[string]any, result *observationResponseUsage) {
	inputTokens, hasInputTokens := observationJSONInt(value, "input_tokens", "prompt_tokens")
	outputTokens, hasOutputTokens := observationJSONInt(value, "output_tokens", "completion_tokens")
	totalTokens, hasTotalTokens := observationJSONInt(value, "total_tokens")
	if hasInputTokens {
		result.inputTokens = max(result.inputTokens, inputTokens)
		result.hasInputTokens = true
	}
	if hasOutputTokens {
		result.outputTokens = max(result.outputTokens, outputTokens)
		result.hasOutputTokens = true
	}
	if hasTotalTokens {
		result.totalTokens = max(result.totalTokens, totalTokens)
		result.hasTotalTokens = true
	}
	readTokens, hasAnthropicRead := observationJSONInt(value, "cache_read_input_tokens", "cache_read_tokens")
	topLevelRead, hasTopLevelRead := observationJSONInt(value, "cached_tokens")
	readTokens = max(readTokens, topLevelRead)
	creationTokens, hasCreation := observationJSONInt(value, "cache_creation_input_tokens", "cache_creation_tokens", "write_cached_tokens", "cache_write_tokens")
	_, hasAnthropicCreation := observationJSONInt(value, "cache_creation_input_tokens")
	nestedRead, hasNestedRead := observationNestedJSONInt(value, "cached_tokens", "prompt_tokens_details", "input_tokens_details")
	if hasNestedRead {
		readTokens = max(readTokens, nestedRead)
	}
	nestedCreation := maxObservationNestedJSONInt(value, []string{"write_cached_tokens", "cache_write_tokens"}, "prompt_tokens_details", "input_tokens_details")
	if nestedCreation > 0 {
		hasCreation = true
		creationTokens = max(creationTokens, nestedCreation)
	}
	if hasAnthropicRead || hasTopLevelRead || hasNestedRead || hasCreation {
		result.hasCacheUsage = true
	}
	result.readTokens = max(result.readTokens, readTokens)
	result.creationTokens = max(result.creationTokens, creationTokens)
	switch {
	case hasAnthropicRead || hasAnthropicCreation:
		result.eligibleTokens = max(result.eligibleTokens, inputTokens+readTokens+creationTokens)
	case hasTopLevelRead:
		switch {
		case readTokens > 0 && inputTokens < readTokens:
			inputTokens += readTokens
		}
		result.eligibleTokens = max(result.eligibleTokens, inputTokens)
	case hasNestedRead || hasCreation:
		result.eligibleTokens = max(result.eligibleTokens, inputTokens)
	}
}

func observationJSONInt(value map[string]any, keys ...string) (int64, bool) {
	for _, key := range keys {
		raw, ok := value[key]
		if !ok {
			continue
		}
		switch number := raw.(type) {
		case float64:
			return max(0, int64(number)), true
		case json.Number:
			parsed, err := number.Int64()
			return max(0, parsed), err == nil
		}
	}
	return 0, false
}

func observationNestedJSONInt(value map[string]any, target string, parents ...string) (int64, bool) {
	for _, parent := range parents {
		nested, ok := value[parent].(map[string]any)
		if !ok {
			continue
		}
		if number, found := observationJSONInt(nested, target); found {
			return number, true
		}
	}
	return 0, false
}

func maxObservationNestedJSONInt(value map[string]any, targets []string, parents ...string) int64 {
	var result int64
	for _, target := range targets {
		if number, found := observationNestedJSONInt(value, target, parents...); found {
			result = max(result, number)
		}
	}
	return result
}

func observationRequestStreams(body []byte) bool {
	var value struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &value)
	return value.Stream
}

func limitedBody(body []byte) ([]byte, bool) {
	if len(body) <= observabilityBodyLimit {
		return append([]byte(nil), body...), false
	}
	return append([]byte(nil), body[:observabilityBodyLimit]...), true
}

func sanitizeObservationBody(body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	var value any
	if json.Unmarshal(body, &value) != nil {
		return redactObservationText(body)
	}
	redactObservationValue(value)
	sanitized, err := json.Marshal(value)
	if err != nil {
		return body
	}
	return sanitized
}

var observationSecretPattern = regexp.MustCompile(`(?i)("(?:authorization|api[_-]?key|access[_-]?token|refresh[_-]?token|password|client[_-]?secret|secret)"\s*:\s*)"[^"]*(?:"|$)`)
var observationMediaPattern = regexp.MustCompile(`(?i)("(?:b64_json|image|audio|image_data|audio_data)"\s*:\s*)"[^"]*(?:"|$)`)
var observationMediaDataURLPattern = regexp.MustCompile(`(?i)data:(?:image|audio)/[^;\s",]+;base64,[A-Za-z0-9+/=\r\n]*`)
var observationInlineSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?:gk_[A-Za-z0-9_-]{16,}|sk-(?:proj-)?[A-Za-z0-9_-]{16,}|csgadmin_[A-Fa-f0-9]{16,})`),
	regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{16,}|glpat-[A-Za-z0-9_-]{16,}|AKIA[A-Z0-9]{16})`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._-]{12,}`),
	regexp.MustCompile(`(?i)(?:api[_ -]?key|access[_ -]?token|secret[_ -]?key)\s*[:=]\s*['"]?[A-Za-z0-9._/-]{12,}`),
	regexp.MustCompile(`(?i)([?&](?:token|access_token|api_key)=)[^\s&#]+`),
}

func redactObservationText(body []byte) []byte {
	value := observationSecretPattern.ReplaceAll(body, []byte(`${1}"[REDACTED]"`))
	value = observationMediaPattern.ReplaceAll(value, []byte(`${1}"[MEDIA OMITTED]"`))
	value = observationMediaDataURLPattern.ReplaceAll(value, []byte("[MEDIA OMITTED]"))
	for _, pattern := range observationInlineSecretPatterns {
		replacement := []byte("<redacted-secret>")
		if pattern.NumSubexp() == 1 {
			replacement = []byte(`${1}<redacted-secret>`)
		}
		value = pattern.ReplaceAll(value, replacement)
	}
	return value
}

func redactObservationValue(value any) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if key == "b64_json" || key == "image_data" || key == "audio_data" || key == "image" || key == "images" || key == "audio" {
				typed[key] = "[MEDIA OMITTED]"
				continue
			}
			if isSensitiveObservationKey(key) {
				typed[key] = "[REDACTED]"
				continue
			}
			if text, ok := child.(string); ok {
				if strings.HasPrefix(text, "data:image/") || strings.HasPrefix(text, "data:audio/") {
					typed[key] = "[MEDIA OMITTED]"
					continue
				}
				typed[key] = string(redactObservationText([]byte(text)))
				continue
			}
			redactObservationValue(child)
		}
	case []any:
		for index, child := range typed {
			if text, ok := child.(string); ok {
				typed[index] = string(redactObservationText([]byte(text)))
				continue
			}
			redactObservationValue(child)
		}
	}
}

func isSensitiveObservationKey(key string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), " ", "_"))
	switch normalized {
	case "authorization", "api_key", "apikey", "token", "access_token", "refresh_token", "password", "secret", "client_secret":
		return true
	default:
		return strings.HasSuffix(normalized, "_api_key") || strings.HasSuffix(normalized, "_token")
	}
}

func observationErrorMessage(body []byte) string {
	message := strings.TrimSpace(string(body))
	var value struct {
		Error any    `json:"error"`
		Msg   string `json:"msg"`
	}
	if json.Unmarshal(body, &value) == nil {
		switch errorValue := value.Error.(type) {
		case string:
			message = errorValue
		case map[string]any:
			if text, ok := errorValue["message"].(string); ok {
				message = text
			}
		default:
			if value.Msg != "" {
				message = value.Msg
			}
		}
	}
	if len(message) > 1024 {
		message = message[:1024]
	}
	return message
}

func normalizedObservationID(value string) string {
	return correlation.NormalizeID(value)
}

func newObservationID(prefix string) string {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(random)
}

func (s *Server) cleanupObservability() {
	s.observabilityMu.RLock()
	defer s.observabilityMu.RUnlock()
	if s.observability == nil {
		return
	}
	retentionDays := config.ObservabilityRetentionDays(s.cfg.Observability)
	if _, err := s.observability.Cleanup(context.Background(), retentionDays); err != nil {
		log.Printf("OBSERVABILITY: retention cleanup failed: %v", err)
	}
}

func (s *Server) reopenObservability(storageRoot string) error {
	next, err := observability.Open(storageRoot)
	if err != nil {
		return err
	}
	s.observabilityMu.Lock()
	previous := s.observability
	s.observability = next
	s.observabilityMu.Unlock()
	if previous != nil {
		_ = previous.Close()
	}
	s.cleanupObservability()
	return nil
}
