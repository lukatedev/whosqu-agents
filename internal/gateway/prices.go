package gateway

import (
	"errors"
	"math"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Price expresses token rates in micro-USD per million tokens and grounding
// in micro-USD per search. Thinking tokens use the output rate.
type Price struct {
	Date                               string
	Input, CachedInput, Output, Search int64
}

var ErrPrice = errors.New("model has no applicable price")

func (p Price) valid() bool {
	_, err := time.Parse(time.DateOnly, p.Date)
	return err == nil && p.Input >= 0 && p.CachedInput >= 0 && p.CachedInput <= p.Input && p.Output >= 0 && p.Search >= 0
}

func (p Price) cost(usage core.Usage, searches int) (int64, error) {
	if usage.InputTokens < 0 || usage.CachedTokens < 0 || usage.CachedTokens > usage.InputTokens ||
		usage.OutputTokens < 0 || usage.ThinkingTokens < 0 || searches < 0 {
		return 0, errors.New("invalid model usage")
	}
	const million = 1_000_000
	var numerator int64
	for _, line := range []struct {
		units int
		rate  int64
	}{
		{usage.InputTokens - usage.CachedTokens, p.Input},
		{usage.CachedTokens, p.CachedInput},
		{usage.OutputTokens, p.Output},
		{usage.ThinkingTokens, p.Output},
	} {
		if line.rate != 0 && int64(line.units) > (math.MaxInt64-numerator)/line.rate {
			return 0, errors.New("model usage cost overflow")
		}
		numerator += int64(line.units) * line.rate
	}
	cost := numerator / million
	if numerator%million != 0 {
		cost++
	}
	if p.Search != 0 && int64(searches) > (math.MaxInt64-cost)/p.Search {
		return 0, errors.New("model search cost overflow")
	}
	return cost + int64(searches)*p.Search, nil
}

// DefaultPriceDate is the verification date of the baseline catalog.
const DefaultPriceDate = "2026-11-27"

// DefaultPrices returns the baseline catalog. Assembly may supply a dated
// replacement table for configured models and provider contracts.
func DefaultPrices() map[string]Price {
	const date = DefaultPriceDate
	return map[string]Price{
		"gemini/gemini-2.5-flash":       {Date: date, Input: 300_000, CachedInput: 30_000, Output: 2_500_000, Search: 35_000},
		"gemini/gemini-2.5-flash-lite":  {Date: date, Input: 100_000, CachedInput: 10_000, Output: 400_000, Search: 35_000},
		"gemini/gemini-2.5-pro":         {Date: date, Input: 2_500_000, CachedInput: 250_000, Output: 15_000_000, Search: 35_000},
		"gemini/gemini-3-flash-preview": {Date: date, Input: 500_000, CachedInput: 50_000, Output: 3_000_000, Search: 14_000},
		"gemini/gemini-embedding-001":   {Date: date, Input: 150_000, CachedInput: 150_000},
		"anthropic/claude-sonnet-4-6":   {Date: date, Input: 3_000_000, CachedInput: 300_000, Output: 15_000_000},
		"anthropic/claude-haiku-4-5":    {Date: date, Input: 1_000_000, CachedInput: 100_000, Output: 5_000_000},
		"openai/gpt-5":                  {Date: date, Input: 1_250_000, CachedInput: 125_000, Output: 10_000_000},
		"openai/gpt-5-mini":             {Date: date, Input: 250_000, CachedInput: 25_000, Output: 2_000_000},
		"responses/gpt-5":               {Date: date, Input: 1_250_000, CachedInput: 125_000, Output: 10_000_000},
		"responses/gpt-5-mini":          {Date: date, Input: 250_000, CachedInput: 25_000, Output: 2_000_000},
	}
}
