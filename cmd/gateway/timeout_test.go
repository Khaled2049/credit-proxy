package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kh1011/creditproxy/pkg/httpx"
)

// slowLLM serves the billing calls from stub and handles llmproxy's routes
// with llm.
func slowLLM(t *testing.T, stub *chatStub, llm http.HandlerFunc) *server {
	t.Helper()
	billing := newChatStub(stub)
	t.Cleanup(billing.Close)
	upstream := httptest.NewServer(llm)
	t.Cleanup(upstream.Close)
	s := newChatServer(billing.URL)
	s.llmURL = upstream.URL
	s.llmClient = httpx.NewHTTPClient(100 * time.Millisecond)
	s.streamClient = httpx.NewStreamingHTTPClient(100 * time.Millisecond)
	return s
}

func postAll(t *testing.T, s *server, ctx context.Context) map[string]func() int {
	t.Helper()
	streamed := chatRequestBody(t)
	call := func(handler http.HandlerFunc, path, body string) func() int {
		return func() int {
			rr := httptest.NewRecorder()
			handler(rr, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx))
			return rr.Code
		}
	}
	return map[string]func() int{
		"generate": call(s.handleGenerate, "/v1/generate", `{"user_id":"user123","prompt":"hello"}`),
		"buffered": call(s.handleChat, "/v1/chat", strings.Replace(streamed, `"stream":true`, `"stream":false`, 1)),
		"streamed": call(s.handleChat, "/v1/chat", streamed),
	}
}

// Once llmproxy has the request, silence does not mean the provider did no
// work, so the platform must not hand the credits back.
func TestUnansweredCallCommitsFullHold(t *testing.T) {
	stall := func(_ http.ResponseWriter, r *http.Request) { time.Sleep(300 * time.Millisecond) }
	gatewayTimeout := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "provider_timeout", http.StatusGatewayTimeout)
	}
	for name, llm := range map[string]http.HandlerFunc{"stall": stall, "504": gatewayTimeout} {
		for _, route := range []string{"generate", "buffered", "streamed"} {
			t.Run(name+"/"+route, func(t *testing.T) {
				stub := &chatStub{}
				if code := postAll(t, slowLLM(t, stub, llm), context.Background())[route](); code != http.StatusBadGateway {
					t.Fatalf("status = %d, want 502", code)
				}
				assertFullHold(t, stub)
			})
		}
	}
}

func TestCallerHangupStillSettles(t *testing.T) {
	for _, route := range []string{"generate", "buffered", "streamed"} {
		t.Run(route, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stub := &chatStub{}
			s := slowLLM(t, stub, func(http.ResponseWriter, *http.Request) {
				cancel()
				time.Sleep(50 * time.Millisecond)
			})
			postAll(t, s, ctx)[route]()
			assertFullHold(t, stub)
		})
	}
}

func assertFullHold(t *testing.T, stub *chatStub) {
	t.Helper()
	reserved, committed, commits, releases := stub.snapshot()
	if commits != 1 || releases != 0 || committed != reserved || reserved == 0 {
		t.Fatalf("reserved=%d committed=%d commits=%d releases=%d, want the full hold committed once", reserved, committed, commits, releases)
	}
	if !stub.hasLedgerEvent("credits_committed_unknown") {
		t.Fatal("no credits_committed_unknown ledger event")
	}
}

// A definite refusal, or a request that never left, costs nothing.
func TestRefusedCallReleasesHold(t *testing.T) {
	for _, route := range []string{"generate", "buffered", "streamed"} {
		for _, name := range []string{"refused", "unreachable"} {
			t.Run(name+"/"+route, func(t *testing.T) {
				stub := &chatStub{}
				s := slowLLM(t, stub, func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "provider_unavailable", http.StatusServiceUnavailable)
				})
				if name == "unreachable" {
					s.llmURL = "http://127.0.0.1:1"
				}
				postAll(t, s, context.Background())[route]()
				if _, _, commits, releases := stub.snapshot(); commits != 0 || releases != 1 {
					t.Fatalf("commits=%d releases=%d, want one release", commits, releases)
				}
			})
		}
	}
}
