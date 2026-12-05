package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/kh1011/creditproxy/pkg/contracts"
	"github.com/kh1011/creditproxy/pkg/pricing"
)

// pricingSource supplies the price catalog. Tests inject a fixed one.
type pricingSource interface {
	Catalog(ctx context.Context) (*pricing.Catalog, error)
}

type staticPricing struct{ catalog *pricing.Catalog }

func (s staticPricing) Catalog(context.Context) (*pricing.Catalog, error) { return s.catalog, nil }

// catalogCache reads llmproxy's /v1/providers and keeps it for ttl. A failed
// refresh keeps serving the last good copy; with none, metered calls are
// refused rather than billed at a guessed price.
type catalogCache struct {
	client  *http.Client
	url     string
	headers map[string]string
	ttl     time.Duration

	mu        sync.Mutex
	cached    *pricing.Catalog
	fetchedAt time.Time
}

func (c *catalogCache) Catalog(ctx context.Context) (*pricing.Catalog, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil && time.Since(c.fetchedAt) < c.ttl {
		return c.cached, nil
	}
	fresh, err := c.fetch(ctx)
	if err != nil {
		if c.cached != nil {
			log.Printf("pricing catalog refresh failed, keeping last copy: %v", err)
			return c.cached, nil
		}
		return nil, err
	}
	c.cached, c.fetchedAt = fresh, time.Now()
	return fresh, nil
}

func (c *catalogCache) fetch(ctx context.Context) (*pricing.Catalog, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return pricing.Parse(raw)
}

// resolvePrice prices a platform-billed request. It returns the HTTP status and
// error code to send when the request can't be priced.
func (s *server) resolvePrice(ctx context.Context, requested, routeAlias string) (string, pricing.Price, int, string) {
	catalog, err := s.pricing.Catalog(ctx)
	if err != nil {
		log.Printf("pricing catalog unavailable: %v", err)
		return "", pricing.Price{}, http.StatusServiceUnavailable, "pricing_unavailable"
	}
	model, price, err := catalog.Resolve(requested, routeAlias)
	switch {
	case errors.Is(err, pricing.ErrModelNotAvailable):
		return "", pricing.Price{}, http.StatusBadRequest, "model_not_available"
	case err != nil:
		log.Printf("platform model unpriced route=%q: %v", routeAlias, err)
		return "", pricing.Price{}, http.StatusServiceUnavailable, "pricing_unavailable"
	}
	return model, price, 0, ""
}

// creditsFor converts usage to credits at the request's price.
func (s *server) creditsFor(u contracts.GenerateUsage, price pricing.Price) int64 {
	return pricing.Credits(u.PromptTokens, u.CompletionTokens, u.TotalTokens, price, s.picoPerCredit)
}

// estimateCredits is the reservation ceiling: the prompt bound at the input
// rate plus every allowed output token at the output rate.
func (s *server) estimateCredits(promptTokens, maxOutput int64, price pricing.Price) int64 {
	return pricing.Credits(promptTokens, max(maxOutput, 0), promptTokens+max(maxOutput, 0), price, s.picoPerCredit)
}
