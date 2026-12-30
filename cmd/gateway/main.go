package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	authn "github.com/kh1011/creditproxy/pkg/auth"
	"github.com/kh1011/creditproxy/pkg/contracts"
	"github.com/kh1011/creditproxy/pkg/httpx"
	"github.com/kh1011/creditproxy/pkg/ids"
	"github.com/kh1011/creditproxy/pkg/pricing"
	"github.com/kh1011/creditproxy/pkg/tokens"
	"github.com/kh1011/creditproxy/pkg/version"
	"golang.org/x/time/rate"
)

// generateTimeout bounds the wait for llmproxy. It must stay above the
// adapter's PROVIDER_TIMEOUT_SECONDS (120), so the adapter gives up first and
// answers, and below generateHoldTTLSeconds, so the hold can still be settled.
const (
	generateTimeout        = 150 * time.Second
	generateHoldTTLSeconds = 180
)

type server struct {
	usageURL  string
	llmURL    string
	ledgerURL string
	client    *http.Client
	// llmClient carries /v1/generate, which waits on a provider; client is for
	// the quick internal calls.
	llmClient       *http.Client
	verifier        *authn.Verifier
	maxOutputTokens int64
	maxPromptChars  int
	maxChatInput    int
	// picoPerCredit is one credit's value in picodollars (CREDIT_MICRO_USD).
	picoPerCredit int64
	pricing       pricingSource
	rateLimiter   *userRateLimiter
	internalToken string

	streamClient             *http.Client
	chatRateLimiter          *userRateLimiter
	platformInferenceEnabled bool
	localUnmetered           bool
	allowForceMock           bool
}

func main() {
	addr := getenv("GATEWAY_ADDR", ":8080")
	authMode, err := authn.ParseMode(os.Getenv("AUTH_MODE"))
	if err != nil {
		log.Fatal(err)
	}
	authConfig := authn.Config{
		Mode:                    authMode,
		GCPAudience:             getenv("GCP_AUDIENCE", ""),
		AllowedCallerIdentities: splitCSV(getenv("GCP_ALLOWED_CALLER_SA", "")),
		FirebaseProjectID:       getenv("FIREBASE_PROJECT_ID", ""),
	}
	if err := authConfig.Validate(); err != nil {
		log.Fatal(err)
	}
	picoPerCredit, err := creditPicoFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	allowForceMock, err := allowForceMockFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	if authMode == authn.ModeDev {
		log.Printf("WARNING: AUTH_MODE=dev accepts any caller and trusts the user_id in the request body; never expose this gateway beyond localhost")
	}
	s := &server{
		usageURL:        strings.TrimRight(getenv("USAGE_SERVICE_URL", "http://usage:8081"), "/"),
		llmURL:          strings.TrimRight(getenv("LLM_PROXY_URL", "http://llmproxy:8082"), "/"),
		ledgerURL:       strings.TrimRight(getenv("LEDGER_SERVICE_URL", "http://ledger:8083"), "/"),
		client:          httpx.NewHTTPClient(30 * time.Second),
		llmClient:       httpx.NewHTTPClient(generateTimeout),
		verifier:        authn.NewVerifier(authConfig),
		maxOutputTokens: getenvInt64("MAX_OUTPUT_TOKENS", 8192),
		maxPromptChars:  int(getenvInt64("MAX_PROMPT_CHARS", 64000)),
		maxChatInput:    int(getenvInt64("MAX_CHAT_INPUT_BYTES", 262144)),
		picoPerCredit:   picoPerCredit,
		rateLimiter:     newUserRateLimiter(int(getenvInt64("MAX_REQUESTS_PER_MINUTE_PER_USER", 10))),
		internalToken:   strings.TrimSpace(os.Getenv("INTERNAL_SERVICE_TOKEN")),

		streamClient: httpx.NewStreamingHTTPClient(generateTimeout),
		// One assistant run is several /v1/chat calls, so chat gets its own
		// bucket; sharing /v1/generate's limit of 10/min would trip on a
		// writer's second question.
		chatRateLimiter:          newUserRateLimiter(int(getenvInt64("MAX_CHAT_REQUESTS_PER_MINUTE_PER_USER", 60))),
		platformInferenceEnabled: getenvBool("PLATFORM_INFERENCE_ENABLED", true),
		localUnmetered:           getenvBool("LOCAL_UNMETERED", false),
		allowForceMock:           allowForceMock,
	}

	s.pricing = &catalogCache{
		client:  s.client,
		url:     s.llmURL + "/v1/providers",
		headers: s.llmHeaders(),
		ttl:     time.Minute,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/v1/generate", s.handleGenerate)
	mux.HandleFunc("/v1/chat", s.handleChat)
	mux.HandleFunc("/v1/providers", s.handleProviders)
	mux.HandleFunc("/v1/providers/validate", s.handleProviderValidation)
	mux.HandleFunc("/v1/users/", s.handleUserBalance)
	mux.HandleFunc("/v1/admin/usage/daily", s.handleAdminUsageDaily)
	mux.HandleFunc("/v1/admin/platform/today", s.handleAdminPlatformToday)
	mux.HandleFunc("/v1/admin/usage/users", s.handleAdminUsageUsers)
	mux.HandleFunc("/v1/admin/usage/users/", s.handleAdminUsageUser)
	mux.HandleFunc("/v1/admin/users/", s.handleAdminUserBalance)

	log.Printf("gateway listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func classifyReservationStatus(err error) int {
	var upErr *httpx.UpstreamError
	if errors.As(err, &upErr) {
		switch upErr.StatusCode {
		case http.StatusPaymentRequired, http.StatusTooManyRequests:
			return upErr.StatusCode
		}
	}
	return http.StatusServiceUnavailable
}

func classifyGenerationStatus(err error) int {
	var upErr *httpx.UpstreamError
	if errors.As(err, &upErr) {
		switch upErr.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusNotFound, http.StatusNotImplemented:
			return upErr.StatusCode
		}
	}
	return http.StatusBadGateway
}

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"version": version.Version,
		"commit":  version.Commit,
	})
}

func (s *server) handleGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req contracts.GenerateRequest
	if err := httpx.ReadJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Prompt == "" {
		http.Error(w, "prompt is required", http.StatusBadRequest)
		return
	}
	billingUserID, authErr := s.verifier.ResolveBillingUser(r.Context(), r, req.UserID)
	if authErr != nil {
		http.Error(w, authErr.Message, authErr.StatusCode)
		return
	}
	if req.ForceMock && !s.allowForceMock {
		http.Error(w, "force_mock is not enabled", http.StatusBadRequest)
		return
	}
	if req.MaxOutputTokens <= 0 {
		req.MaxOutputTokens = 256
	}
	if req.MaxOutputTokens > s.maxOutputTokens {
		http.Error(w, fmt.Sprintf("max_output_tokens must be <= %d", s.maxOutputTokens), http.StatusBadRequest)
		return
	}
	if len(req.Prompt) > s.maxPromptChars {
		http.Error(w, fmt.Sprintf("prompt must be <= %d characters", s.maxPromptChars), http.StatusBadRequest)
		return
	}
	if !s.rateLimiter.Allow(billingUserID) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = ids.New("idem")
	}

	// Correlation id for tying a client-facing generic error back to the
	// detailed server log (we never echo upstream error bodies to the caller).
	reqID := ids.New("req")

	isBYOK := req.BYOKProvider != "" && req.BYOKApiKey != ""
	if !validRouteAlias(req.RouteAlias) {
		http.Error(w, "invalid route alias", http.StatusBadRequest)
		return
	}
	feature := usageFeature(req.Feature)

	if !isBYOK && !req.ForceMock && !s.platformInferenceEnabled {
		http.Error(w, "platform inference is disabled (ref "+reqID+")", http.StatusServiceUnavailable)
		return
	}

	promptToks, estimatedTokens := tokens.Ceiling(len(req.Prompt), req.MaxOutputTokens)
	var (
		estimatedCredits int64
		pricedModel      string
		price            pricing.Price
	)
	reservationID := ""

	if !isBYOK {
		var status int
		var code string
		pricedModel, price, status, code = s.resolvePrice(r.Context(), "", req.RouteAlias)
		if status != 0 {
			http.Error(w, code+" (ref "+reqID+")", status)
			return
		}
		estimatedCredits = s.estimateCredits(promptToks, req.MaxOutputTokens, price)
		reservationID = ids.New("res")
		reserveReq := contracts.ReservationRequest{
			ReservationID:    reservationID,
			UserID:           billingUserID,
			EstimatedCredits: estimatedCredits,
			TTLSeconds:       generateHoldTTLSeconds,
		}
		var reserveResp contracts.ReservationResponse
		if err := httpx.PostJSON(r.Context(), s.client, s.usageURL+"/v1/reservations", reserveReq, &reserveResp, nil); err != nil {
			log.Printf("reserve credits failed req=%s user=%s: %v", reqID, billingUserID, err)
			http.Error(w, "unable to reserve credits (ref "+reqID+")", classifyReservationStatus(err))
			return
		}
		_ = s.emitLedgerEvent(r.Context(), contracts.LedgerEventRequest{
			IdempotencyKey: req.IdempotencyKey + ":reserve",
			UserID:         billingUserID,
			ReservationID:  reservationID,
			EventType:      "credits_reserved",
			Credits:        estimatedCredits,
			Payload:        map[string]any{"prompt_tokens": promptToks, "estimated_total_tokens": estimatedTokens, "feature": feature, "route_alias": req.RouteAlias, "priced_model": pricedModel},
		})
	}

	genReq := contracts.GenerateRequest{
		UserID:          billingUserID,
		Prompt:          req.Prompt,
		MaxOutputTokens: req.MaxOutputTokens,
		Temperature:     req.Temperature,
		ForceMock:       req.ForceMock,
		ReservationID:   reservationID,
		IdempotencyKey:  req.IdempotencyKey,
		BYOKProvider:    req.BYOKProvider,
		BYOKApiKey:      req.BYOKApiKey,
		BYOKModel:       req.BYOKModel,
		RouteAlias:      req.RouteAlias,
		// Run the model the hold was priced at, not a route llmproxy resolves
		// again from its own configuration.
		PricedModel: pricedModel,
	}
	var llmHeaders map[string]string
	if s.internalToken != "" {
		llmHeaders = map[string]string{"X-Internal-Token": s.internalToken}
	}
	var genResp contracts.GenerateResponse
	err := httpx.PostJSON(r.Context(), s.llmClient, s.llmURL+"/v1/generate", genReq, &genResp, llmHeaders)
	// Settle even when the caller has hung up, which cancels r.Context().
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), settleTimeout)
	defer cancel()
	if err != nil {
		if !isBYOK {
			s.settleFailedGenerate(settleCtx, err, contracts.LedgerEventRequest{
				IdempotencyKey: req.IdempotencyKey,
				UserID:         billingUserID,
				ReservationID:  reservationID,
				Credits:        estimatedCredits,
				Payload:        map[string]any{"reason": "llm_failure", "feature": feature, "route_alias": req.RouteAlias, "priced_model": pricedModel},
			})
		}
		log.Printf("llm proxy failed req=%s user=%s byok=%t: %v", reqID, billingUserID, isBYOK, err)
		http.Error(w, "upstream generation failed (ref "+reqID+")", classifyGenerationStatus(err))
		return
	}

	// Reconcile to the provider's real usage (llmproxy reports actual tokens when
	// the provider returns them; otherwise a heuristic estimate). BYOK costs none.
	var actualCredits int64
	if !isBYOK {
		actualCredits = s.creditsFor(genResp.Usage, price)
		if err := s.commitReservation(settleCtx, billingUserID, reservationID, actualCredits); err != nil {
			_ = s.emitLedgerEvent(settleCtx, contracts.LedgerEventRequest{
				IdempotencyKey: req.IdempotencyKey + ":commit_failed",
				UserID:         billingUserID,
				ReservationID:  reservationID,
				EventType:      "commit_failed",
				Credits:        actualCredits,
				Payload:        map[string]any{"error": err.Error(), "feature": feature},
			})
			log.Printf("commit reservation failed req=%s user=%s res=%s: %v", reqID, billingUserID, reservationID, err)
			http.Error(w, "commit reservation failed (ref "+reqID+")", http.StatusConflict)
			return
		}
	}

	eventType := "credits_committed"
	if isBYOK {
		eventType = "byok_generate"
	}
	_ = s.emitLedgerEvent(settleCtx, contracts.LedgerEventRequest{
		IdempotencyKey: req.IdempotencyKey + ":commit",
		UserID:         billingUserID,
		ReservationID:  reservationID,
		EventType:      eventType,
		Credits:        actualCredits,
		Payload: map[string]any{
			"estimated_credits": estimatedCredits,
			"actual_tokens":     genResp.Usage,
			"model":             genResp.Model,
			"priced_model":      pricedModel,
			"byok":              isBYOK,
			"feature":           feature,
			"route_alias":       req.RouteAlias,
		},
	})

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"reservation_id":    reservationID,
		"idempotency_key":   req.IdempotencyKey,
		"estimated_credits": estimatedCredits,
		"actual_credits":    actualCredits,
		"byok":              isBYOK,
		"response":          genResp,
	})
}

// settleFailedGenerate closes the hold of a failed /v1/generate. event carries
// the bare idempotency key; the suffix and type are set here.
func (s *server) settleFailedGenerate(ctx context.Context, cause error, event contracts.LedgerEventRequest) {
	key := event.IdempotencyKey
	var err error
	if httpx.OutcomeUnknown(cause) {
		event.IdempotencyKey, event.EventType = key+":commit", "credits_committed_unknown"
		err = s.commitReservation(ctx, event.UserID, event.ReservationID, event.Credits)
	} else {
		event.IdempotencyKey, event.EventType = key+":release", "credits_released"
		err = s.releaseReservation(ctx, event.UserID, event.ReservationID, "llm_failure")
	}
	if err != nil {
		log.Printf("settle failed generate res=%s event=%s: %v", event.ReservationID, event.EventType, err)
		event.IdempotencyKey, event.EventType = key+":settle_failed", "commit_failed"
	}
	_ = s.emitLedgerEvent(ctx, event)
}

// handleUserBalance proxies GET /v1/users/{userId}/balance to the usage service.
// The path-supplied user id is authenticated/cross-checked against the caller's
// forwarded identity via the same verifier used by generate.
func (s *server) handleUserBalance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/users/")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[1] != "balance" || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	billingUserID, authErr := s.verifier.ResolveBillingUser(r.Context(), r, parts[0])
	if authErr != nil {
		http.Error(w, authErr.Message, authErr.StatusCode)
		return
	}

	reqID := ids.New("req")
	var balance contracts.BalanceResponse
	url := fmt.Sprintf("%s/v1/users/%s/balance", s.usageURL, billingUserID)
	if err := httpx.GetJSON(r.Context(), s.client, url, &balance, nil); err != nil {
		log.Printf("balance lookup failed req=%s user=%s: %v", reqID, billingUserID, err)
		http.Error(w, "unable to fetch balance (ref "+reqID+")", classifyReservationStatus(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, balance)
}

func (s *server) commitReservation(ctx context.Context, userID, reservationID string, actualCredits int64) error {
	url := fmt.Sprintf("%s/v1/reservations/%s/commit?user_id=%s", s.usageURL, reservationID, userID)
	return httpx.PostJSON(ctx, s.client, url, contracts.CommitReservationRequest{ActualCredits: actualCredits}, &map[string]any{}, nil)
}

func (s *server) releaseReservation(ctx context.Context, userID, reservationID, reason string) error {
	url := fmt.Sprintf("%s/v1/reservations/%s/release?user_id=%s", s.usageURL, reservationID, userID)
	return httpx.PostJSON(ctx, s.client, url, contracts.ReleaseReservationRequest{Reason: reason}, &map[string]any{}, nil)
}

// emitLedgerEvent is best-effort: callers never fail a request over it. A lost
// event is logged with a stable prefix so usage reports can measure the gap.
func (s *server) emitLedgerEvent(ctx context.Context, event contracts.LedgerEventRequest) error {
	err := httpx.PostJSON(ctx, s.client, s.ledgerURL+"/v1/events", event, &map[string]any{}, nil)
	if err != nil {
		log.Printf("ledger_event_dropped type=%s user=%s key=%s: %v", event.EventType, event.UserID, event.IdempotencyKey, err)
	}
	return err
}

func getenv(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func getenvBool(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	return strings.EqualFold(raw, "true")
}

// allowForceMockFromEnv reads ALLOW_FORCE_MOCK. A mock run is unmetered and
// ignores the kill switch, so the setting is for local stacks and tests only
// and is refused on Cloud Run, which always sets K_SERVICE.
func allowForceMockFromEnv() (bool, error) {
	allowed := getenvBool("ALLOW_FORCE_MOCK", false)
	if allowed && os.Getenv("K_SERVICE") != "" {
		return false, errors.New("ALLOW_FORCE_MOCK must not be set on Cloud Run")
	}
	return allowed, nil
}

// creditPicoFromEnv reads CREDIT_MICRO_USD, one credit's value in
// micro-dollars, as picodollars. Unlike other settings a bad value stops the
// gateway instead of falling back: every charge scales with it, and a value
// past the int64 range of the conversion would wrap and bill at a guess.
func creditPicoFromEnv() (int64, error) {
	raw := strings.TrimSpace(os.Getenv("CREDIT_MICRO_USD"))
	if raw == "" {
		return 100 * pricing.PicoPerMicroUSD, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 || value > math.MaxInt64/pricing.PicoPerMicroUSD {
		return 0, fmt.Errorf("CREDIT_MICRO_USD must be a whole number from 1 to %d, got %q",
			int64(math.MaxInt64/pricing.PicoPerMicroUSD), raw)
	}
	return value * pricing.PicoPerMicroUSD, nil
}

func getenvInt64(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

type userRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*limiterEntry
	limit   rate.Limit
	burst   int
}

type limiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

func newUserRateLimiter(requestsPerMinute int) *userRateLimiter {
	if requestsPerMinute <= 0 {
		requestsPerMinute = 10
	}
	limit := rate.Every(time.Minute / time.Duration(requestsPerMinute))
	return &userRateLimiter{
		buckets: make(map[string]*limiterEntry),
		limit:   limit,
		burst:   requestsPerMinute,
	}
}

func (r *userRateLimiter) Allow(userID string) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false
	}
	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	entry, ok := r.buckets[userID]
	if !ok {
		entry = &limiterEntry{
			limiter:  rate.NewLimiter(r.limit, r.burst),
			lastSeen: now,
		}
		r.buckets[userID] = entry
	}
	entry.lastSeen = now

	for id, candidate := range r.buckets {
		if now.Sub(candidate.lastSeen) > 10*time.Minute {
			delete(r.buckets, id)
		}
	}

	return entry.limiter.Allow()
}
