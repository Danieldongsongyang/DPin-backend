package billing_setting

// Built-in token prices use actual USD per million tokens. Keep new model
// defaults here instead of splitting them across the legacy ratio tables.
var builtinBillingExpr = map[string]string{
	// https://docs.typesafe.ai/models — input $0.042/M tokens; output is free.
	"jev-latest":  `tier("standard", p * 0.042)`,
	"jev-preview": `tier("standard", p * 0.042)`,
	"jev-1.13.0":  `tier("standard", p * 0.042)`,
	// https://api-docs.deepseek.com/quick_start/pricing/ (2026-10-29).
	// Standard gateway defaults use the published peak USD/M rates. Provider
	// off-peak/holiday discounts are not inferred; explicit admin prices win.
	// The legacy v4-flash name is served and priced as deepseek-flash upstream.
	"deepseek-flash":    `tier("standard_peak", p * 0.3 + cr * 0.006 + c * 1.2)`,
	"deepseek-v4-flash": `tier("standard_peak", p * 0.3 + cr * 0.006 + c * 1.2)`,
	// https://developers.openai.com/api/docs/pricing (Standard, 2026-09-09).
	// The Images API reports image output in output_tokens, normalized to c.
	"gpt-image-2":            `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	"gpt-image-2.5-sunburst": `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	"gpt-image-2.5-flare":    `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	// https://developers.openai.com/api/docs/models/gpt-6-astra
	// Standard pricing; the long-context rates apply to the whole request.
	// Do not infer service-tier discounts from incoming request parameters:
	// channels filter service_tier by default, so it may not reach the upstream.
	"gpt-6-astra": `len <= 272000 ? tier("standard", p * 10 + c * 50 + cr * 1 + cc * 12.5) : tier("long_context", p * 20 + c * 75 + cr * 2 + cc * 25)`,
	// https://developers.openai.com/api/docs/models/gpt-6-luna (2026-11-05).
	// Standard USD/M token rates, including the whole-request 272K boundary.
	"gpt-6-luna": `len <= 272000 ? tier("standard", p * 0.1 + c * 0.5 + cr * 0.01 + cc * 0.125) : tier("long_context", p * 0.2 + c * 0.75 + cr * 0.02 + cc * 0.25)`,
}
