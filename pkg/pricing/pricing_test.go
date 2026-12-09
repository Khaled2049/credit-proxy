package pricing

import (
	"errors"
	"testing"
)

const catalogJSON = `{
  "providers": [
    {"id": "gemini", "models": [
      {"id": "lite", "platform": true, "available": true,
       "pricing": {"input_pico_usd_per_token": 300000, "output_pico_usd_per_token": 2500000}},
      {"id": "pro", "platform": true, "available": true,
       "pricing": {"input_pico_usd_per_token": 1250000, "output_pico_usd_per_token": 10000000}},
      {"id": "unkeyed", "platform": true, "available": false,
       "pricing": {"input_pico_usd_per_token": 1, "output_pico_usd_per_token": 1}},
      {"id": "private", "platform": false, "available": false,
       "pricing": {"input_pico_usd_per_token": 1, "output_pico_usd_per_token": 1}},
      {"id": "unpriced", "platform": true, "available": false, "pricing": null},
      {"id": "absurd", "platform": true, "available": true,
       "pricing": {"input_pico_usd_per_token": -5, "output_pico_usd_per_token": 1}}
    ]}
  ],
  "platform": {"default": "gemini/lite", "routes": {"next_line_v1": "gemini/pro", "broken_v1": "gemini/unpriced"}}
}`

func mustParse(t *testing.T) *Catalog {
	t.Helper()
	c, err := Parse([]byte(catalogJSON))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestResolvePrecedence(t *testing.T) {
	c := mustParse(t)
	cases := []struct {
		requested, route, want string
	}{
		{"", "", "gemini/lite"},
		{"", "next_line_v1", "gemini/pro"},
		{"", "unknown_alias", "gemini/lite"},
		{"gemini/pro", "", "gemini/pro"},
		{"gemini/lite", "next_line_v1", "gemini/lite"},
	}
	for _, tc := range cases {
		got, _, err := c.Resolve(tc.requested, tc.route)
		if err != nil || got != tc.want {
			t.Errorf("Resolve(%q, %q) = %q, %v; want %q", tc.requested, tc.route, got, err, tc.want)
		}
	}
}

func TestResolveRefusesRequestedModelsPlatformCannotServe(t *testing.T) {
	c := mustParse(t)
	for _, requested := range []string{"gemini/unkeyed", "gemini/private", "gemini/unpriced", "gemini/absurd", "gemini/nope", "lite"} {
		if _, _, err := c.Resolve(requested, ""); !errors.Is(err, ErrModelNotAvailable) {
			t.Errorf("Resolve(%q) err = %v; want ErrModelNotAvailable", requested, err)
		}
	}
}

func TestResolveFailsClosedOnUnpricedPlatformModel(t *testing.T) {
	c := mustParse(t)
	if _, _, err := c.Resolve("", "broken_v1"); !errors.Is(err, ErrUnpriced) {
		t.Fatalf("err = %v; want ErrUnpriced", err)
	}
	empty, _ := Parse([]byte(`{"providers": [], "platform": {}}`))
	if _, _, err := empty.Resolve("", ""); !errors.Is(err, ErrUnpriced) {
		t.Fatalf("empty catalog err = %v; want ErrUnpriced", err)
	}
}

func TestCredits(t *testing.T) {
	lite := Price{InputPicoUSDPerToken: 300_000, OutputPicoUSDPerToken: 2_500_000}
	const credit = 100 * PicoPerMicroUSD // $0.0001
	cases := []struct {
		name                      string
		prompt, completion, total int64
		want                      int64
	}{
		{"no usage", 0, 0, 0, 0},
		// 1000 x 3e5 + 1000 x 2.5e6 = 2.8e9 pico; / 1e8 per credit = 28.
		{"split usage", 1000, 1000, 2000, 28},
		{"rounds up", 1, 0, 1, 1},
		// Unsplit tokens are charged at the higher (output) rate.
		{"total only", 0, 0, 1000, 25},
		{"total below parts", 1000, 1000, 5, 28},
		{"negative ignored", -50, 1000, 1000, 25},
	}
	for _, tc := range cases {
		if got := Credits(tc.prompt, tc.completion, tc.total, lite, credit); got != tc.want {
			t.Errorf("%s: Credits = %d; want %d", tc.name, got, tc.want)
		}
	}
}

func TestCreditsClampsUntrustedUsage(t *testing.T) {
	p := Price{InputPicoUSDPerToken: maxPicoPerToken, OutputPicoUSDPerToken: maxPicoPerToken}
	got := Credits(1<<62, 1<<62, 1<<62, p, 1)
	if got <= 0 {
		t.Fatalf("Credits overflowed to %d", got)
	}
}

// With equal input and output prices of 1e6 pico and a 1e8-pico credit, 100
// tokens cost one credit: the flat rate the gateway used before per-model pricing.
func TestCreditsMatchesFlatRateWhenPricesEqual(t *testing.T) {
	flat := Price{InputPicoUSDPerToken: 1_000_000, OutputPicoUSDPerToken: 1_000_000}
	if got := Credits(200, 250, 450, flat, 100*PicoPerMicroUSD); got != 5 {
		t.Fatalf("Credits = %d; want 5", got)
	}
}
