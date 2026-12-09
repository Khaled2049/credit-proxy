// Package pricing turns token usage into credits at each model's published
// price. Prices come from llmproxy's catalog (a reviewed snapshot of public
// price data), never from a request.
package pricing

import (
	"encoding/json"
	"errors"
	"fmt"
)

// PicoPerMicroUSD converts a credit's value in micro-dollars to picodollars.
const PicoPerMicroUSD = 1_000_000

// Provider-reported usage is untrusted; clamping keeps the arithmetic far from
// int64 overflow (1e9 tokens x 1e9 pico x 3 terms < 9.2e18).
const (
	maxTokens       = 1_000_000_000
	maxPicoPerToken = 1_000_000_000
)

var (
	// ErrModelNotAvailable: a requested model is unknown, not offered to
	// platform users, unpriced, or has no platform credential.
	ErrModelNotAvailable = errors.New("model not available")
	// ErrUnpriced: the platform's own default or routed model has no price.
	ErrUnpriced = errors.New("platform model is unpriced")
)

// Price is the cost of one token, in picodollars (1e-12 USD).
type Price struct {
	InputPicoUSDPerToken  int64 `json:"input_pico_usd_per_token"`
	OutputPicoUSDPerToken int64 `json:"output_pico_usd_per_token"`
}

type model struct {
	platform  bool
	available bool
	price     *Price
}

// Catalog is the part of llmproxy's /v1/providers response billing needs.
type Catalog struct {
	Default string
	Routes  map[string]string
	models  map[string]model
}

type wireCatalog struct {
	Providers []struct {
		ID     string `json:"id"`
		Models []struct {
			ID        string `json:"id"`
			Platform  bool   `json:"platform"`
			Available bool   `json:"available"`
			Pricing   *Price `json:"pricing"`
		} `json:"models"`
	} `json:"providers"`
	Platform struct {
		Default string            `json:"default"`
		Routes  map[string]string `json:"routes"`
	} `json:"platform"`
}

// Parse reads llmproxy's catalog JSON.
func Parse(raw []byte) (*Catalog, error) {
	var wire wireCatalog
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode catalog: %w", err)
	}
	c := &Catalog{Default: wire.Platform.Default, Routes: wire.Platform.Routes, models: map[string]model{}}
	for _, p := range wire.Providers {
		for _, m := range p.Models {
			price := m.Pricing
			if price != nil && (price.InputPicoUSDPerToken < 0 || price.OutputPicoUSDPerToken < 0 ||
				price.InputPicoUSDPerToken > maxPicoPerToken || price.OutputPicoUSDPerToken > maxPicoPerToken) {
				price = nil
			}
			c.models[p.ID+"/"+m.ID] = model{platform: m.Platform, available: m.Available, price: price}
		}
	}
	return c, nil
}

// Resolve picks the model a platform-billed request runs on and its price:
// the requested model, else the route's, else the platform default.
func (c *Catalog) Resolve(requested, routeAlias string) (string, Price, error) {
	if requested != "" {
		m, ok := c.models[requested]
		if !ok || !m.platform || !m.available || m.price == nil {
			return "", Price{}, ErrModelNotAvailable
		}
		return requested, *m.price, nil
	}
	id := c.Default
	if routed := c.Routes[routeAlias]; routeAlias != "" && routed != "" {
		id = routed
	}
	m, ok := c.models[id]
	if id == "" || !ok || m.price == nil {
		return "", Price{}, ErrUnpriced
	}
	return id, *m.price, nil
}

// Credits converts usage to credits (ceil, at least 1 for any usage). Tokens
// the provider did not split into prompt and completion are charged at the
// higher of the two rates.
func Credits(promptTokens, completionTokens, totalTokens int64, p Price, picoPerCredit int64) int64 {
	promptTokens = clamp(promptTokens)
	completionTokens = clamp(completionTokens)
	totalTokens = clamp(totalTokens)
	if totalTokens < promptTokens+completionTokens {
		totalTokens = promptTokens + completionTokens
	}
	if totalTokens == 0 {
		return 0
	}
	if picoPerCredit < 1 {
		picoPerCredit = 1
	}
	unsplit := totalTokens - promptTokens - completionTokens
	cost := promptTokens*p.InputPicoUSDPerToken +
		completionTokens*p.OutputPicoUSDPerToken +
		unsplit*max(p.InputPicoUSDPerToken, p.OutputPicoUSDPerToken)
	return max(1, (cost+picoPerCredit-1)/picoPerCredit)
}

func clamp(tokens int64) int64 {
	return min(max(tokens, 0), maxTokens)
}
