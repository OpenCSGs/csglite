package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
)

const providerPoolSourcePrefix = "pool:"
const providerPoolMemberSourceHeader = "X-CSGLite-Pool-Member-Source"
const providerPoolMemberModelHeader = "X-CSGLite-Pool-Member-Model"
const providerPoolFallbackCountHeader = "X-CSGLite-Pool-Fallback-Count"
const providerPoolLimitedCountHeader = "X-CSGLite-Pool-Limited-Count"
const providerPoolAffinityTTL = 30 * time.Minute

func poolSource(id string) string {
	return providerPoolSourcePrefix + strings.TrimSpace(id)
}

func poolIDFromSource(source string) string {
	source = strings.TrimSpace(source)
	if !strings.HasPrefix(source, providerPoolSourcePrefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(source, providerPoolSourcePrefix))
}

func providerPoolForRequest(modelID, source string) (config.ProviderPool, bool) {
	if poolID := poolIDFromSource(source); poolID != "" {
		for _, pool := range config.GetProviderPools() {
			if pool.ID == poolID && pool.Enabled &&
				(strings.TrimSpace(modelID) == "" || pool.Model == strings.TrimSpace(modelID)) {
				return pool, true
			}
		}
		return config.ProviderPool{}, false
	}
	if strings.TrimSpace(source) != "" {
		return config.ProviderPool{}, false
	}
	for _, pool := range config.GetProviderPools() {
		if pool.Enabled && pool.Model == strings.TrimSpace(modelID) {
			return pool, true
		}
	}
	return config.ProviderPool{}, false
}

type providerPoolEngine struct {
	poolID      string
	poolName    string
	modelID     string
	policy      string
	members     []providerPoolEngineMember
	mu          *sync.Mutex
	current     map[string]int
	runtime     map[string]*providerPoolMemberRuntime
	affinity    map[string]providerPoolAffinityEntry
	affinityKey string
	now         func() time.Time
	usage       *providerPoolUsageCapture
}

type providerPoolEngineMember struct {
	member config.ProviderPoolMember
	new    func() (inference.Engine, error)
}

type providerPoolUsageEvent struct {
	id     uint64
	at     time.Time
	tokens int
}

type providerPoolMemberRuntime struct {
	requests   []time.Time
	tokens     []providerPoolUsageEvent
	nextToken  uint64
	concurrent int
	cooldown   time.Time
}

type providerPoolAffinityEntry struct {
	memberID  string
	expiresAt time.Time
}

type providerPoolAdmission struct {
	key       string
	tokenID   uint64
	estimated int
}

type providerPoolUsageCapture struct {
	mu       sync.Mutex
	source   string
	metadata *apiUsagePoolMetadata
	affinity string
	// failure holds the pool route of a request that failed. It is kept apart
	// from metadata so usage accounting never charges a failed request.
	failureSource string
	failure       *apiUsagePoolMetadata
}

type providerPoolUsageContextKey struct{}

func providerPoolUsageMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture := &providerPoolUsageCapture{affinity: providerPoolRequestAffinityKey(r)}
		ctx := context.WithValue(r.Context(), providerPoolUsageContextKey{}, capture)
		// The same conversation key keeps a local llama-server conversation
		// in one slot, so its prompt cache survives other conversations.
		ctx = inference.WithSlotAffinity(ctx, capture.affinity)
		next.ServeHTTP(w, r.WithContext(ctx))
		if source, failure := capture.getFailure(); failure != nil {
			observationFromContext(ctx).setFailedRoute(source, failure)
		}
	})
}

func providerPoolRequestAffinityKey(r *http.Request) string {
	if r == nil {
		return ""
	}
	identity := ""
	if key, ok := authenticatedAPIKey(r); ok {
		identity = key.ID
	}
	if threadID := normalizedObservationID(r.Header.Get(observabilityThreadIDHeader)); threadID != "" {
		return "thread:" + identity + ":" + threadID
	}
	if traceID := normalizedObservationID(r.Header.Get(observabilityTraceIDHeader)); traceID != "" {
		return "trace:" + identity + ":" + traceID
	}
	if r.Body == nil || r.Method != http.MethodPost {
		return ""
	}
	if contentType := r.Header.Get("Content-Type"); contentType != "" {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil || (mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json")) {
			// Uploads have no conversation to inspect. Only explicit affinity headers apply.
			return ""
		}
	}
	body, err := io.ReadAll(r.Body)
	var reader io.Reader = bytes.NewReader(body)
	if err != nil {
		// Replay the read failure so the route can report it with its own status.
		reader = io.MultiReader(reader, errorReader{err})
	}
	r.Body = requestBodyReadCloser{Reader: reader, Closer: r.Body}
	if err != nil {
		return ""
	}
	var payload struct {
		Model        string            `json:"model"`
		Messages     []json.RawMessage `json:"messages"`
		System       json.RawMessage   `json:"system"`
		Instructions string            `json:"instructions"`
		Input        json.RawMessage   `json:"input"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	items := payload.Messages
	if len(items) == 0 && len(payload.Input) > 0 {
		// The Responses API carries the conversation in input: a list of
		// items, or a bare string for a one-shot prompt.
		var text string
		if json.Unmarshal(payload.Input, &text) == nil {
			first, _ := json.Marshal(map[string]any{"role": "user", "content": text})
			items = []json.RawMessage{first}
		} else if json.Unmarshal(payload.Input, &items) != nil {
			return ""
		}
	}
	if len(items) == 0 {
		return ""
	}
	// The conversation is identified by its whole first turn: everything
	// before the first assistant reply or tool call. Agent clients open every
	// session with the same system prompt and the same injected reminder
	// messages, so stopping at the first user message gave every session of
	// one agent the same key; the task the user typed comes after those.
	leading := make([]map[string]any, 0, 4)
	for _, raw := range items {
		var message map[string]any
		if json.Unmarshal(raw, &message) != nil {
			return ""
		}
		role, _ := message["role"].(string)
		if role == "assistant" || role == "tool" || (role == "" && message["type"] != "message") {
			break
		}
		leading = append(leading, message)
	}
	if len(leading) == 0 {
		return ""
	}
	// System and Instructions are omitted when absent, so the key of a chat
	// request is the same as before they were considered.
	canonical, err := json.Marshal(struct {
		Identity     string           `json:"identity"`
		UserAgent    string           `json:"user_agent"`
		Model        string           `json:"model"`
		System       json.RawMessage  `json:"system,omitempty"`
		Instructions string           `json:"instructions,omitempty"`
		Messages     []map[string]any `json:"messages"`
	}{
		Identity: identity, UserAgent: r.UserAgent(), Model: payload.Model,
		System: payload.System, Instructions: payload.Instructions, Messages: leading,
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("conversation:%x", sha256.Sum256(canonical))
}

func providerPoolUsageCaptureFromContext(ctx context.Context) *providerPoolUsageCapture {
	capture, _ := ctx.Value(providerPoolUsageContextKey{}).(*providerPoolUsageCapture)
	return capture
}

func (c *providerPoolUsageCapture) set(source string, metadata apiUsagePoolMetadata) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.source = strings.TrimSpace(source)
	copy := metadata
	c.metadata = &copy
}

func (c *providerPoolUsageCapture) get() (string, *apiUsagePoolMetadata) {
	if c == nil {
		return "", nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.metadata == nil {
		return "", nil
	}
	copy := *c.metadata
	return c.source, &copy
}

func (c *providerPoolUsageCapture) setFailure(source string, metadata apiUsagePoolMetadata) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failureSource = strings.TrimSpace(source)
	copy := metadata
	c.failure = &copy
}

func (c *providerPoolUsageCapture) getFailure() (string, *apiUsagePoolMetadata) {
	if c == nil {
		return "", nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failure == nil || c.metadata != nil {
		return "", nil
	}
	copy := *c.failure
	return c.failureSource, &copy
}

func (c *providerPoolUsageCapture) affinityKey() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.affinity
}

type providerPoolResponseBody struct {
	io.ReadCloser
	buf      bytes.Buffer
	collect  bool
	complete func([]byte)
	once     sync.Once
}

func (b *providerPoolResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.collect {
		_, _ = b.buf.Write(p[:n])
	}
	if err != nil {
		b.finish()
	}
	return n, err
}

func (b *providerPoolResponseBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish()
	return err
}

func (b *providerPoolResponseBody) finish() {
	b.once.Do(func() {
		b.complete(b.buf.Bytes())
	})
}

func (e *providerPoolEngine) ModelName() string { return e.modelID }

func (e *providerPoolEngine) Close() error { return nil }

func (e *providerPoolEngine) SupportsExtendedSamplingParams() bool {
	for _, m := range e.members {
		if providerIDFromSource(m.member.Source) != "" {
			return false
		}
	}
	return true
}

func (e *providerPoolEngine) Generate(ctx context.Context, prompt string, opts inference.Options, onToken inference.TokenCallback) (string, error) {
	inputTokens := estimateProviderPoolTextTokens(prompt)
	estimated := inputTokens + positiveTokenLimit(opts.MaxTokens)
	return e.runChat(ctx, inputTokens, estimated, onToken, func(eng inference.Engine, callback inference.TokenCallback) (string, error) {
		return eng.Generate(ctx, prompt, opts, callback)
	})
}

func (e *providerPoolEngine) Chat(ctx context.Context, messages []inference.Message, opts inference.Options, onToken inference.TokenCallback) (string, error) {
	inputTokens := estimateProviderPoolMessagesTokens(messages)
	estimated := inputTokens + positiveTokenLimit(opts.MaxTokens)
	return e.runChat(ctx, inputTokens, estimated, onToken, func(eng inference.Engine, callback inference.TokenCallback) (string, error) {
		return eng.Chat(ctx, messages, opts, callback)
	})
}

func (e *providerPoolEngine) ChatCompletion(ctx context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	stream, _ := reqBody["stream"].(bool)
	return e.runProxy(ctx, estimateProviderPoolRequestTokens(reqBody), !stream, func(eng inference.Engine) (*http.Response, error) {
		proxy, ok := eng.(inference.ChatCompletionProxier)
		if !ok {
			return nil, fmt.Errorf("pool member does not support chat completions")
		}
		return proxy.ChatCompletion(ctx, reqBody)
	})
}

func (e *providerPoolEngine) Embeddings(ctx context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	return e.runProxy(ctx, estimateProviderPoolRequestTokens(reqBody), true, func(eng inference.Engine) (*http.Response, error) {
		proxy, ok := eng.(inference.EmbeddingsProxier)
		if !ok {
			return nil, fmt.Errorf("pool member does not support embeddings")
		}
		return proxy.Embeddings(ctx, reqBody)
	})
}

func (e *providerPoolEngine) runChat(ctx context.Context, inputTokens, estimatedTokens int, onToken inference.TokenCallback, call func(inference.Engine, inference.TokenCallback) (string, error)) (string, error) {
	var lastErr error
	var failed *config.ProviderPoolMember
	var skips []string
	fallbackCount := int64(0)
	limitedCount := int64(0)
	defer func() {
		if lastErr != nil {
			e.captureFailure(failed, fallbackCount, limitedCount)
		}
	}()
	for _, member := range e.orderedMembers() {
		admission, skipped := e.admit(member.member, estimatedTokens)
		if skipped != "" {
			skips = append(skips, providerPoolMemberLabel(member.member)+": "+skipped)
			fallbackCount++
			limitedCount++
			continue
		}
		failed = &member.member
		eng, err := member.new()
		if err == nil {
			var result string
			streamStarted := false
			callback := onToken
			if onToken != nil {
				callback = func(token string) {
					streamStarted = true
					onToken(token)
				}
			}
			result, err = call(eng, callback)
			actualTokens := estimatedTokens
			if err == nil {
				actualTokens = inputTokens + estimateProviderPoolTextTokens(result)
				if actualTokens <= inputTokens {
					actualTokens = estimatedTokens
				}
			}
			e.complete(admission, actualTokens)
			if err == nil {
				e.captureUsage(member.member, fallbackCount, limitedCount)
				return result, nil
			}
			lastErr = err
			if streamStarted {
				return "", lastErr
			}
		} else {
			e.complete(admission, estimatedTokens)
			lastErr = err
		}
		e.coolOnRateLimit(admission.key, lastErr, "")
		if !providerPoolRetryable(lastErr) {
			return "", lastErr
		}
		fallbackCount++
		if inference.HTTPStatusCode(lastErr) == http.StatusTooManyRequests {
			limitedCount++
		}
	}
	if lastErr == nil {
		if len(skips) > 0 {
			lastErr = providerPoolExhaustedError(skips)
			return "", lastErr
		}
		lastErr = inference.NewHTTPStatusError(http.StatusServiceUnavailable, "model service has no available sources")
	}
	return "", lastErr
}

func (e *providerPoolEngine) runProxy(ctx context.Context, estimatedTokens int, collectActual bool, call func(inference.Engine) (*http.Response, error)) (*http.Response, error) {
	var lastErr error
	var failed *config.ProviderPoolMember
	var skips []string
	fallbackCount := 0
	limitedCount := 0
	defer func() {
		if lastErr != nil {
			e.captureFailure(failed, int64(fallbackCount), int64(limitedCount))
		}
	}()
	for _, member := range e.orderedMembers() {
		admission, skipped := e.admit(member.member, estimatedTokens)
		if skipped != "" {
			skips = append(skips, providerPoolMemberLabel(member.member)+": "+skipped)
			fallbackCount++
			limitedCount++
			continue
		}
		failed = &member.member
		eng, err := member.new()
		retryAfter := ""
		if err == nil {
			var response *http.Response
			response, err = call(eng)
			if err == nil && response != nil && response.StatusCode >= http.StatusBadRequest {
				retryAfter = response.Header.Get("Retry-After")
				body, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
				_ = response.Body.Close()
				if readErr != nil {
					err = fmt.Errorf("reading provider pool error response: %w", readErr)
				} else {
					err = inference.NewHTTPStatusError(response.StatusCode, string(body))
				}
			}
			if err == nil && response != nil {
				response.Header.Set(providerPoolMemberSourceHeader, member.member.Source)
				response.Header.Set(providerPoolMemberModelHeader, member.member.Model)
				response.Header.Set(providerPoolFallbackCountHeader, strconv.Itoa(fallbackCount))
				response.Header.Set(providerPoolLimitedCountHeader, strconv.Itoa(limitedCount))
				response.Body = &providerPoolResponseBody{
					ReadCloser: response.Body,
					collect:    collectActual,
					complete: func(body []byte) {
						e.complete(admission, providerPoolActualTokens(body, estimatedTokens))
					},
				}
				e.captureUsage(member.member, int64(fallbackCount), int64(limitedCount))
				return response, nil
			}
			e.complete(admission, estimatedTokens)
			lastErr = err
		} else {
			e.complete(admission, estimatedTokens)
			lastErr = err
		}
		e.coolOnRateLimit(admission.key, lastErr, retryAfter)
		if !providerPoolRetryable(lastErr) {
			return nil, lastErr
		}
		fallbackCount++
		if inference.HTTPStatusCode(lastErr) == http.StatusTooManyRequests {
			limitedCount++
		}
	}
	if lastErr == nil {
		if len(skips) > 0 {
			lastErr = providerPoolExhaustedError(skips)
			return nil, lastErr
		}
		lastErr = inference.NewHTTPStatusError(http.StatusServiceUnavailable, "model service has no available sources")
	}
	return nil, lastErr
}

func (e *providerPoolEngine) captureUsage(member config.ProviderPoolMember, fallbackCount, limitedCount int64) {
	e.rememberAffinity(member.ID)
	e.usage.set(member.Source, apiUsagePoolMetadata{
		PoolID:         e.poolID,
		PoolName:       e.poolName,
		PoolModel:      e.modelID,
		ActualMemberID: member.ID,
		MemberModel:    member.Model,
		Policy:         e.policy,
		FallbackCount:  fallbackCount,
		LimitedCount:   limitedCount,
	})
}

// captureFailure records the member whose error the request returned, so a
// failed request is attributed to it. When every member was skipped, member is
// nil and only the pool is recorded.
func (e *providerPoolEngine) captureFailure(member *config.ProviderPoolMember, fallbackCount, limitedCount int64) {
	metadata := apiUsagePoolMetadata{
		PoolID:        e.poolID,
		PoolName:      e.poolName,
		PoolModel:     e.modelID,
		Policy:        e.policy,
		FallbackCount: fallbackCount,
		LimitedCount:  limitedCount,
	}
	source := poolSource(e.poolID)
	if member != nil {
		metadata.ActualMemberID = member.ID
		metadata.MemberModel = member.Model
		source = member.Source
	}
	e.usage.setFailure(source, metadata)
}

func providerPoolMemberLabel(member config.ProviderPoolMember) string {
	if model := strings.TrimSpace(member.Model); model != "" {
		return model
	}
	return member.ID
}

func providerPoolExhaustedError(skips []string) error {
	message := "provider pool capacity is exhausted"
	if len(skips) > 0 {
		message += ": " + strings.Join(skips, "; ")
	}
	return inference.NewHTTPStatusError(http.StatusTooManyRequests, message)
}

func (e *providerPoolEngine) affinityCacheKey() string {
	if strings.TrimSpace(e.affinityKey) == "" {
		return ""
	}
	return e.poolID + "\x00" + e.affinityKey
}

func (e *providerPoolEngine) preferredMemberID() string {
	key := e.affinityCacheKey()
	if key == "" || e.mu == nil || e.affinity == nil {
		return ""
	}
	now := e.clock()
	e.mu.Lock()
	defer e.mu.Unlock()
	entry, ok := e.affinity[key]
	if !ok {
		return ""
	}
	if !entry.expiresAt.After(now) {
		delete(e.affinity, key)
		return ""
	}
	return entry.memberID
}

func (e *providerPoolEngine) rememberAffinity(memberID string) {
	key := e.affinityCacheKey()
	if key == "" || strings.TrimSpace(memberID) == "" || e.mu == nil || e.affinity == nil {
		return
	}
	now := e.clock()
	e.mu.Lock()
	defer e.mu.Unlock()
	for affinityKey, entry := range e.affinity {
		if !entry.expiresAt.After(now) {
			delete(e.affinity, affinityKey)
		}
	}
	e.affinity[key] = providerPoolAffinityEntry{
		memberID:  memberID,
		expiresAt: now.Add(providerPoolAffinityTTL),
	}
}

func providerPoolRetryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if strings.Contains(strings.ToLower(inference.HTTPErrorMessage(err)), "insufficient balance") {
		return true
	}
	status := inference.HTTPStatusCode(err)
	return status == 0 ||
		status == http.StatusUnauthorized ||
		status == http.StatusForbidden ||
		status == http.StatusPaymentRequired ||
		status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError
}

func requestPoolUsageSource(requested string, response *http.Response) string {
	if response == nil {
		return requested
	}
	if source := strings.TrimSpace(response.Header.Get(providerPoolMemberSourceHeader)); source != "" {
		return source
	}
	return requested
}

func requestPoolUsageMetadata(model, requested string, response *http.Response) *apiUsagePoolMetadata {
	if response == nil {
		return nil
	}
	pool, ok := providerPoolForRequest(model, requested)
	if !ok {
		return nil
	}
	memberSource := strings.TrimSpace(response.Header.Get(providerPoolMemberSourceHeader))
	if memberSource == "" {
		return nil
	}
	fallbackCount, _ := strconv.ParseInt(strings.TrimSpace(response.Header.Get(providerPoolFallbackCountHeader)), 10, 64)
	limitedCount, _ := strconv.ParseInt(strings.TrimSpace(response.Header.Get(providerPoolLimitedCountHeader)), 10, 64)
	return &apiUsagePoolMetadata{
		PoolID:        pool.ID,
		PoolName:      pool.Name,
		PoolModel:     pool.Model,
		MemberModel:   strings.TrimSpace(response.Header.Get(providerPoolMemberModelHeader)),
		Policy:        config.NormalizeProviderPoolPolicy(pool.Policy),
		FallbackCount: fallbackCount,
		LimitedCount:  limitedCount,
	}
}

func (e *providerPoolEngine) runtimeKey(memberID string) string {
	return e.poolID + "\x00" + memberID
}

func (e *providerPoolEngine) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

// admit atomically reserves request, token, and concurrency capacity. It never
// waits: unavailable members are skipped so routing can immediately fall back,
// and the returned reason says why a member was skipped.
func (e *providerPoolEngine) admit(member config.ProviderPoolMember, estimatedTokens int) (providerPoolAdmission, string) {
	if estimatedTokens < 1 {
		estimatedTokens = 1
	}
	now := e.clock()
	cutoff := now.Add(-time.Minute)
	key := e.runtimeKey(member.ID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runtime == nil {
		e.runtime = make(map[string]*providerPoolMemberRuntime)
	}
	state := e.runtime[key]
	if state == nil {
		state = &providerPoolMemberRuntime{}
		e.runtime[key] = state
	}
	state.requests = pruneProviderPoolRequests(state.requests, cutoff)
	state.tokens = pruneProviderPoolTokens(state.tokens, cutoff)
	switch {
	case now.Before(state.cooldown):
		return providerPoolAdmission{}, fmt.Sprintf("cooling down %s after a rate limit", state.cooldown.Sub(now).Round(time.Second))
	case member.MaxConcurrent > 0 && state.concurrent >= member.MaxConcurrent:
		return providerPoolAdmission{}, fmt.Sprintf("at the concurrency limit of %d", member.MaxConcurrent)
	case member.RequestsPM > 0 && len(state.requests) >= member.RequestsPM:
		return providerPoolAdmission{}, fmt.Sprintf("at the limit of %d requests per minute", member.RequestsPM)
	case member.TokensPM > 0 && providerPoolTokenTotal(state.tokens)+estimatedTokens > member.TokensPM:
		return providerPoolAdmission{}, fmt.Sprintf("at the limit of %d tokens per minute", member.TokensPM)
	}
	state.nextToken++
	state.requests = append(state.requests, now)
	state.tokens = append(state.tokens, providerPoolUsageEvent{id: state.nextToken, at: now, tokens: estimatedTokens})
	state.concurrent++
	return providerPoolAdmission{key: key, tokenID: state.nextToken, estimated: estimatedTokens}, ""
}

// complete replaces the admission estimate with actual total usage when known
// and releases concurrency. SSE responses retain their admission estimate.
func (e *providerPoolEngine) complete(admission providerPoolAdmission, actualTokens int) {
	if admission.key == "" {
		return
	}
	if actualTokens < 1 {
		actualTokens = admission.estimated
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.runtime[admission.key]
	if state == nil {
		return
	}
	if state.concurrent > 0 {
		state.concurrent--
	}
	for i := range state.tokens {
		if state.tokens[i].id == admission.tokenID {
			state.tokens[i].tokens = actualTokens
			break
		}
	}
}

func (e *providerPoolEngine) coolOnRateLimit(key string, err error, retryAfter string) {
	if key == "" || inference.HTTPStatusCode(err) != http.StatusTooManyRequests {
		return
	}
	now := e.clock()
	until := now.Add(time.Minute)
	if parsed, ok := parseProviderPoolRetryAfter(retryAfter, now); ok {
		until = parsed
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if state := e.runtime[key]; state != nil && until.After(state.cooldown) {
		state.cooldown = until
	}
}

func parseProviderPoolRetryAfter(value string, now time.Time) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.Atoi(value); value != "" && err == nil && seconds >= 0 {
		return now.Add(time.Duration(seconds) * time.Second), true
	}
	if at, err := http.ParseTime(value); value != "" && err == nil {
		if at.Before(now) {
			at = now
		}
		return at, true
	}
	return time.Time{}, false
}

func pruneProviderPoolRequests(events []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(events) && !events[i].After(cutoff) {
		i++
	}
	return events[i:]
}

func pruneProviderPoolTokens(events []providerPoolUsageEvent, cutoff time.Time) []providerPoolUsageEvent {
	i := 0
	for i < len(events) && !events[i].at.After(cutoff) {
		i++
	}
	return events[i:]
}

func providerPoolTokenTotal(events []providerPoolUsageEvent) int {
	total := 0
	for _, event := range events {
		total += event.tokens
	}
	return total
}

func positiveTokenLimit(limit int) int {
	if limit > 0 {
		return limit
	}
	return 0
}

func estimateProviderPoolTextTokens(text string) int {
	if strings.TrimSpace(text) == "" {
		return 1
	}
	return max(1, (len([]byte(text))+3)/4)
}

func estimateProviderPoolMessagesTokens(messages []inference.Message) int {
	total := 0
	for _, message := range messages {
		total += estimateProviderPoolValueTokens(message.Content)
		if message.ReasoningContent != "" {
			total += estimateProviderPoolTextTokens(message.ReasoningContent)
		}
	}
	return max(1, total)
}

const providerPoolImageTokenEstimate = 256

func isProviderPoolBase64DataURL(s string) bool {
	return strings.HasPrefix(s, "data:") && strings.Contains(s, ";base64,")
}

func estimateProviderPoolContentPartTokens(part inference.ContentPart) int {
	if part.Type == "image_url" || part.ImageURL != nil {
		return providerPoolImageTokenEstimate
	}
	return estimateProviderPoolTextTokens(part.Text)
}

func isProviderPoolMediaPart(part map[string]interface{}) bool {
	partType, _ := part["type"].(string)
	switch partType {
	case "image_url", "input_image", "image", "input_audio":
		return true
	case "base64":
		_, hasData := part["data"]
		return hasData
	}
	return false
}

func estimateProviderPoolValueTokens(value interface{}) int {
	switch value := value.(type) {
	case nil:
		return 0
	case string:
		if isProviderPoolBase64DataURL(value) {
			return providerPoolImageTokenEstimate
		}
		return estimateProviderPoolTextTokens(value)
	case []inference.ContentPart:
		total := 0
		for _, part := range value {
			total += estimateProviderPoolContentPartTokens(part)
		}
		return total
	case inference.ContentPart:
		return estimateProviderPoolContentPartTokens(value)
	case []interface{}:
		total := 0
		for _, item := range value {
			total += estimateProviderPoolValueTokens(item)
		}
		return total
	case []map[string]interface{}:
		total := 0
		for _, item := range value {
			total += estimateProviderPoolValueTokens(item)
		}
		return total
	case map[string]interface{}:
		if isProviderPoolMediaPart(value) {
			return providerPoolImageTokenEstimate
		}
		total := 0
		for key, item := range value {
			if key == "images" {
				if imgs, ok := item.([]interface{}); ok {
					total += len(imgs) * providerPoolImageTokenEstimate
					continue
				}
				if imgs, ok := item.([]string); ok {
					total += len(imgs) * providerPoolImageTokenEstimate
					continue
				}
			}
			total += estimateProviderPoolValueTokens(item)
		}
		return total
	default:
		body, err := json.Marshal(value)
		if err != nil {
			return estimateProviderPoolTextTokens(fmt.Sprint(value))
		}
		return estimateProviderPoolTextTokens(string(body))
	}
}

func estimateProviderPoolRequestTokens(body map[string]interface{}) int {
	input := 0
	for _, key := range []string{"messages", "input", "prompt"} {
		if value, ok := body[key]; ok {
			input += estimateProviderPoolValueTokens(value)
		}
	}
	if input == 0 {
		input = 1
	}
	limit := providerPoolInt(body["max_completion_tokens"])
	if limit == 0 {
		limit = providerPoolInt(body["max_tokens"])
	}
	return input + positiveTokenLimit(limit)
}

func providerPoolInt(value interface{}) int {
	switch value := value.(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		n, _ := value.Int64()
		return int(n)
	default:
		return 0
	}
}

func providerPoolActualTokens(body []byte, fallback int) int {
	var payload struct {
		Usage struct {
			TotalTokens      int `json:"total_tokens"`
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			InputTokens      int `json:"input_tokens"`
			OutputTokens     int `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return fallback
	}
	if payload.Usage.TotalTokens > 0 {
		return payload.Usage.TotalTokens
	}
	if total := payload.Usage.PromptTokens + payload.Usage.CompletionTokens; total > 0 {
		return total
	}
	if total := payload.Usage.InputTokens + payload.Usage.OutputTokens; total > 0 {
		return total
	}
	return fallback
}

func (e *providerPoolEngine) orderedMembers() []providerPoolEngineMember {
	members := make([]providerPoolEngineMember, 0, len(e.members))
	for _, member := range e.members {
		if !member.member.Disabled {
			members = append(members, member)
		}
	}
	if e.policy == config.ProviderPoolPolicyFixed {
		// A disabled first source must never switch to a different source.
		if len(e.members) == 0 || e.members[0].member.Disabled {
			return nil
		}
		return e.members[:1]
	}
	sort.SliceStable(members, func(i, j int) bool {
		return members[i].member.Priority < members[j].member.Priority
	})
	if len(members) < 2 {
		return members
	}
	if e.policy == config.ProviderPoolPolicyFailover {
		return members
	}
	if affinityMember := e.preferredMemberID(); affinityMember != "" {
		for i := range members {
			if members[i].member.ID == affinityMember {
				members[0], members[i] = members[i], members[0]
				return members
			}
		}
	}
	firstPriority := members[0].member.Priority
	end := 0
	for end < len(members) && (e.policy == config.ProviderPoolPolicyWeighted || members[end].member.Priority == firstPriority) {
		end++
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.current == nil {
		e.current = map[string]int{}
	}
	total := 0
	best := 0
	for i := 0; i < end; i++ {
		weight := members[i].member.Weight
		if weight < 1 {
			weight = 1
		}
		key := e.runtimeKey(members[i].member.ID)
		e.current[key] += weight
		total += weight
		if e.current[key] > e.current[e.runtimeKey(members[best].member.ID)] {
			best = i
		}
	}
	e.current[e.runtimeKey(members[best].member.ID)] -= total
	members[0], members[best] = members[best], members[0]
	return members
}

func (s *Server) newProviderPoolChatEngine(ctx context.Context, pool config.ProviderPool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string) (inference.Engine, error) {
	memberCtx := withoutProviderRouteSource(ctx)
	affinityKey := providerPoolUsageCaptureFromContext(ctx).affinityKey()
	members := make([]providerPoolEngineMember, 0, len(pool.Members))
	for _, member := range pool.Members {
		member := member
		if s.providerPoolSourceState(member) != "configured" {
			member.Disabled = true
		}
		members = append(members, providerPoolEngineMember{
			member: member,
			new: func() (inference.Engine, error) {
				return s.getChatEngine(memberCtx, member.Model, member.Source, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype)
			},
		})
	}
	return &providerPoolEngine{
		poolID: pool.ID, poolName: pool.Name, modelID: pool.Model,
		policy: config.NormalizeProviderPoolPolicy(pool.Policy), members: members,
		mu: &s.poolMu, current: s.poolCurrent, runtime: s.poolRuntime,
		affinity: s.poolAffinity, affinityKey: affinityKey,
		usage: providerPoolUsageCaptureFromContext(ctx),
	}, nil
}

func (s *Server) newProviderPoolEmbeddingEngine(ctx context.Context, pool config.ProviderPool, numCtx, nGPULayers int, dtype string) (inference.Engine, error) {
	memberCtx := withoutProviderRouteSource(ctx)
	members := make([]providerPoolEngineMember, 0, len(pool.Members))
	for _, member := range pool.Members {
		member := member
		if s.providerPoolSourceState(member) != "configured" {
			member.Disabled = true
		}
		members = append(members, providerPoolEngineMember{
			member: member,
			new: func() (inference.Engine, error) {
				return s.getEmbeddingEngine(memberCtx, member.Model, member.Source, numCtx, nGPULayers, dtype)
			},
		})
	}
	return &providerPoolEngine{
		poolID: pool.ID, poolName: pool.Name, modelID: pool.Model,
		policy: config.NormalizeProviderPoolPolicy(pool.Policy), members: members,
		mu: &s.poolMu, current: s.poolCurrent, runtime: s.poolRuntime,
		affinity: s.poolAffinity,
		usage:    providerPoolUsageCaptureFromContext(ctx),
	}, nil
}
