package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kh1011/creditproxy/pkg/contracts"
	"github.com/kh1011/creditproxy/pkg/pricing"
)

// testCatalogJSON prices the default at 1e6 pico per token both ways; with a
// 1e8-pico credit that is 100 tokens per credit, the old flat rate, so older
// tests keep their numbers. "gemini/pro" costs 4x on output.
const testCatalogJSON = `{
  "providers": [
    {"id": "mock", "models": [
      {"id": "mock", "platform": true, "available": true,
       "pricing": {"input_pico_usd_per_token": 1000000, "output_pico_usd_per_token": 1000000}}
    ]},
    {"id": "gemini", "models": [
      {"id": "pro", "platform": true, "available": true,
       "pricing": {"input_pico_usd_per_token": 1000000, "output_pico_usd_per_token": 4000000}},
      {"id": "unkeyed", "platform": true, "available": false,
       "pricing": {"input_pico_usd_per_token": 1000000, "output_pico_usd_per_token": 1000000}}
    ]}
  ],
  "platform": {"default": "mock/mock", "routes": {"next_line_v1": "gemini/pro"}}
}`

const testPicoPerCredit = 100 * pricing.PicoPerMicroUSD

func testPricing() pricingSource {
	c, err := pricing.Parse([]byte(testCatalogJSON))
	if err != nil {
		panic(err)
	}
	return staticPricing{catalog: c}
}

type failingPricing struct{}

func (failingPricing) Catalog(context.Context) (*pricing.Catalog, error) {
	return nil, errors.New("llmproxy down")
}

func TestCatalogCacheKeepsLastGoodCopyAndFailsClosedWithout(t *testing.T) {
	var calls, failing atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Internal-Token") != "internal" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if failing.Load() == 1 {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(testCatalogJSON))
	}))
	defer upstream.Close()

	cache := &catalogCache{
		client: upstream.Client(), url: upstream.URL,
		headers: map[string]string{"X-Internal-Token": "internal"}, ttl: time.Hour,
	}
	failing.Store(1)
	if _, err := cache.Catalog(context.Background()); err == nil {
		t.Fatal("no catalog ever fetched: want an error, not a guessed price")
	}
	failing.Store(0)
	if _, err := cache.Catalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Catalog(context.Background()); err != nil || calls.Load() != 2 {
		t.Fatalf("within ttl: err=%v calls=%d; want a cached hit", err, calls.Load())
	}
	cache.ttl = 0
	failing.Store(1)
	if c, err := cache.Catalog(context.Background()); err != nil || c == nil {
		t.Fatalf("refresh failed: want last good copy, got %v %v", c, err)
	}
}

func TestCatalogCacheServesStaleCopyWhileLlmproxyHangs(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			<-release // every refresh after the first hangs
		}
		w.Write([]byte(testCatalogJSON))
	}))
	defer upstream.Close()
	defer close(release)

	cache := &catalogCache{client: upstream.Client(), url: upstream.URL, ttl: time.Hour}
	if _, err := cache.Catalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	cache.mu.Lock()
	cache.nextRefresh = time.Time{} // the copy is now stale
	cache.mu.Unlock()

	// Concurrent requests all get the stale copy at once, and share one refresh.
	start := time.Now()
	for range 5 {
		if c, err := cache.Catalog(context.Background()); err != nil || c == nil {
			t.Fatalf("stale copy: got %v %v", c, err)
		}
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("requests waited %v on a hanging refresh", waited)
	}
	deadline := time.Now().Add(time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d; want the first fetch and one shared refresh", got)
	}
}

func TestCatalogCacheWaitsBeforeRetryingAFailedRefresh(t *testing.T) {
	var calls, failing atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if failing.Load() == 1 {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(testCatalogJSON))
	}))
	defer upstream.Close()

	cache := &catalogCache{client: upstream.Client(), url: upstream.URL, ttl: time.Hour}
	if _, err := cache.Catalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	failing.Store(1)
	cache.mu.Lock()
	cache.nextRefresh = time.Time{}
	cache.mu.Unlock()
	cache.Catalog(context.Background())
	deadline := time.Now().Add(time.Second)
	for {
		cache.mu.Lock()
		backedOff := cache.nextRefresh.After(time.Now())
		cache.mu.Unlock()
		if backedOff || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	for range 10 {
		if c, err := cache.Catalog(context.Background()); err != nil || c == nil {
			t.Fatalf("want last good copy, got %v %v", c, err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d; a failed refresh must wait before the next try", got)
	}
}

func TestCatalogCacheFirstLoadStopsWithTheCaller(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer upstream.Close()
	defer close(release)

	cache := &catalogCache{client: upstream.Client(), url: upstream.URL, ttl: time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := cache.Catalog(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v; want the caller's deadline", err)
	}
}

func TestChatBillsRequestedModelAtItsPrice(t *testing.T) {
	stub := &chatStub{llmEvents: []string{textDeltaEvent, usageEvent, doneEvent}}
	upstream := newChatStub(stub)
	defer upstream.Close()
	s := newChatServer(upstream.URL)

	body := chatBody(t, func(req *contracts.ChatRequest) { req.Model = "gemini/pro" })
	rr := httptest.NewRecorder()
	s.handleChat(rr, httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body)))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	_, committed, _, _ := stub.snapshot()
	// 200 prompt x 1e6 + 250 completion x 4e6 = 1.2e9 pico = 12 credits.
	if committed != 12 {
		t.Fatalf("committed = %d; want 12", committed)
	}
	if got := stub.ledgerPayload(t, "credits_committed")["priced_model"]; got != "gemini/pro" {
		t.Fatalf("priced_model = %v", got)
	}
	if !strings.Contains(rr.Body.String(), `"credits":12`) {
		t.Fatalf("usage frame should carry 12 credits: %s", rr.Body.String())
	}
}

func TestChatForwardsRequestedModelUpstream(t *testing.T) {
	var forwarded atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat" {
			var req contracts.ChatRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			forwarded.Store(req.Model)
		}
		http.Error(w, "stop here", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	s := newChatServer(upstream.URL)
	s.usageURL = newChatStub(&chatStub{}).URL

	body := chatBody(t, func(req *contracts.ChatRequest) { req.Model = "gemini/pro" })
	s.handleChat(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body)))
	if forwarded.Load() != "gemini/pro" {
		t.Fatalf("llmproxy saw model %v", forwarded.Load())
	}
}

func TestChatRefusesUnavailableModelBeforeReserving(t *testing.T) {
	for _, model := range []string{"gemini/unkeyed", "gemini/nope", "pro"} {
		stub := &chatStub{llmEvents: []string{textDeltaEvent, usageEvent, doneEvent}}
		upstream := newChatStub(stub)
		s := newChatServer(upstream.URL)
		body := chatBody(t, func(req *contracts.ChatRequest) { req.Model = model })
		rr := httptest.NewRecorder()
		s.handleChat(rr, httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body)))
		upstream.Close()
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "model_not_available") {
			t.Fatalf("%s: status=%d body=%s", model, rr.Code, rr.Body.String())
		}
		if reserved, _, _, _ := stub.snapshot(); reserved != 0 {
			t.Fatalf("%s: reserved %d before refusing", model, reserved)
		}
	}
}

func TestChatBYOKIgnoresModelPricing(t *testing.T) {
	stub := &chatStub{llmEvents: []string{textDeltaEvent, usageEvent, doneEvent}}
	upstream := newChatStub(stub)
	defer upstream.Close()
	s := newChatServer(upstream.URL)
	s.pricing = failingPricing{}

	body := chatBody(t, func(req *contracts.ChatRequest) {
		req.Model = "gemini/unkeyed"
		req.BYOKProvider, req.BYOKApiKey, req.BYOKModel = "gemini", "writer-key", "gemini-2.5-pro"
	})
	rr := httptest.NewRecorder()
	s.handleChat(rr, httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body)))
	if rr.Code != http.StatusOK {
		t.Fatalf("BYOK must not need pricing: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if reserved, committed, _, _ := stub.snapshot(); reserved != 0 || committed != 0 {
		t.Fatalf("BYOK touched credits: reserved=%d committed=%d", reserved, committed)
	}
}

func TestChatFailsClosedWhenPricingUnavailable(t *testing.T) {
	stub := &chatStub{llmEvents: []string{textDeltaEvent, usageEvent, doneEvent}}
	upstream := newChatStub(stub)
	defer upstream.Close()
	s := newChatServer(upstream.URL)
	s.pricing = failingPricing{}

	rr := httptest.NewRecorder()
	s.handleChat(rr, httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(chatRequestBody(t))))
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "pricing_unavailable") {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if reserved, _, _, _ := stub.snapshot(); reserved != 0 {
		t.Fatalf("reserved %d without a price", reserved)
	}
}

func TestGenerateBillsRouteAliasAtRoutedModelPrice(t *testing.T) {
	var committed atomic.Int64
	var pinned atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/reservations":
			var req contracts.ReservationRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			json.NewEncoder(w).Encode(contracts.ReservationResponse{ReservationID: req.ReservationID, Status: "reserved"})
		case r.URL.Path == "/v1/generate":
			var req contracts.GenerateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			pinned.Store(req.PricedModel)
			json.NewEncoder(w).Encode(contracts.GenerateResponse{
				Output: "hi", Model: "pro",
				Usage: contracts.GenerateUsage{PromptTokens: 200, CompletionTokens: 250, TotalTokens: 450},
			})
		case strings.HasSuffix(r.URL.Path, "/commit"):
			var req contracts.CommitReservationRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			committed.Store(req.ActualCredits)
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	defer upstream.Close()
	s := newChatServer(upstream.URL)

	rr := httptest.NewRecorder()
	s.handleGenerate(rr, httptest.NewRequest(http.MethodPost, "/v1/generate", strings.NewReader(
		`{"user_id":"user123","prompt":"hello","max_output_tokens":100,"route_alias":"next_line_v1"}`)))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if committed.Load() != 12 {
		t.Fatalf("committed = %d; want 12 at gemini/pro's price", committed.Load())
	}
	if pinned.Load() != "gemini/pro" {
		t.Fatalf("llmproxy was asked for %v; want the priced gemini/pro, not the alias alone", pinned.Load())
	}
}

// llmproxy resolves an implicit model from its own configuration, which can
// differ from the gateway's cached catalog mid-rollout. The gateway therefore
// names the model it priced the hold at, and nothing a caller sends replaces it.
func TestChatPinsTheModelItPricedUpstream(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*contracts.ChatRequest)
		want   string
	}{
		{"route", func(r *contracts.ChatRequest) { r.RouteAlias = "next_line_v1" }, "gemini/pro"},
		{"default", func(r *contracts.ChatRequest) {}, "mock/mock"},
		{"selected", func(r *contracts.ChatRequest) { r.Model = "gemini/pro" }, "gemini/pro"},
		{"caller cannot pin", func(r *contracts.ChatRequest) {
			r.RouteAlias = "next_line_v1"
			r.PricedModel = "mock/mock"
		}, "gemini/pro"},
		{"byok is not pinned", func(r *contracts.ChatRequest) {
			r.BYOKProvider, r.BYOKApiKey = "openai", "writer-key"
			r.PricedModel = "gemini/pro"
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pinned atomic.Value
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/chat" {
					var req contracts.ChatRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					pinned.Store(req.PricedModel)
				}
				http.Error(w, "stop here", http.StatusServiceUnavailable)
			}))
			defer upstream.Close()
			s := newChatServer(upstream.URL)
			s.usageURL = newChatStub(&chatStub{}).URL

			body := chatBody(t, tc.mutate)
			s.handleChat(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body)))
			if pinned.Load() != tc.want {
				t.Fatalf("llmproxy was pinned to %q; want %q", pinned.Load(), tc.want)
			}
		})
	}
}
