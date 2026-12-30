package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestForceMockIsRefusedUnlessEnabled(t *testing.T) {
	called := false
	s := slowLLM(t, &chatStub{}, func(http.ResponseWriter, *http.Request) { called = true })
	chat := strings.Replace(chatRequestBody(t), `"version":1`, `"version":1,"force_mock":true`, 1)
	for _, tc := range []struct {
		handler    http.HandlerFunc
		path, body string
	}{
		{s.handleGenerate, "/v1/generate", `{"user_id":"user123","prompt":"hello","force_mock":true}`},
		{s.handleChat, "/v1/chat", chat},
	} {
		rr := httptest.NewRecorder()
		tc.handler(rr, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "force_mock") {
			t.Errorf("%s: status = %d body = %q, want a 400 naming force_mock", tc.path, rr.Code, rr.Body.String())
		}
	}
	if called {
		t.Error("a refused mock request reached llmproxy")
	}
}

func TestAllowForceMockIsRefusedOnCloudRun(t *testing.T) {
	t.Setenv("K_SERVICE", "")
	t.Setenv("ALLOW_FORCE_MOCK", "true")
	if allowed, err := allowForceMockFromEnv(); err != nil || !allowed {
		t.Fatalf("local: got %t %v, want enabled", allowed, err)
	}
	t.Setenv("K_SERVICE", "credit-proxy-gateway")
	if _, err := allowForceMockFromEnv(); err == nil {
		t.Fatal("ALLOW_FORCE_MOCK was accepted on Cloud Run")
	}
	t.Setenv("ALLOW_FORCE_MOCK", "")
	if allowed, err := allowForceMockFromEnv(); err != nil || allowed {
		t.Fatalf("unset: got %t %v, want disabled", allowed, err)
	}
}
