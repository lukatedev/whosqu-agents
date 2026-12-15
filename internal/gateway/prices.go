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
	const (
		date      = DefaultPriceDate
		dateNov30 = "2026-11-30"
		dateDec04 = "2026-12-04"
	)
	prices := map[string]Price{
		"gemini/gemini-2.5-flash":       {Date: date, Input: 300_000, CachedInput: 30_000, Output: 2_500_000, Search: 35_000},
		"gemini/gemini-2.5-flash-lite":  {Date: date, Input: 100_000, CachedInput: 10_000, Output: 400_000, Search: 35_000},
		"gemini/gemini-2.5-pro":         {Date: date, Input: 2_500_000, CachedInput: 250_000, Output: 15_000_000, Search: 35_000},
		"gemini/gemini-3-flash-preview": {Date: date, Input: 500_000, CachedInput: 50_000, Output: 3_000_000, Search: 14_000},
		"gemini/gemini-3.1-flash-lite":  {Date: date, Input: 500_000, CachedInput: 50_000, Output: 1_500_000, Search: 14_000},
		"gemini/gemini-3.5-flash-lite":  {Date: date, Input: 300_000, CachedInput: 30_000, Output: 2_500_000, Search: 14_000},
		"gemini/gemini-3.8-flash":       {Date: date, Input: 1_500_000, CachedInput: 150_000, Output: 7_500_000, Search: 14_000},
		"gemini/gemini-4-carbon":        {Date: date, Input: 4_000_000, CachedInput: 200_000, Output: 20_000_000, Search: 14_000},
		"gemini/gemini-4-argon":         {Date: date, Input: 4_000_000, CachedInput: 200_000, Output: 20_000_000, Search: 14_000},
		"gemini/gemini-4-neon":          {Date: date, Input: 3_000_000, CachedInput: 150_000, Output: 15_000_000, Search: 14_000},
		"gemini/gemini-4-hydrogen":      {Date: date, Input: 1_500_000, CachedInput: 75_000, Output: 7_500_000, Search: 14_000},
		// Speech (text in, audio out), Standard tier, from
		// https://aistudio.google.com/docs/pricing on 2026-12-14. These rates
		// hold through 2026-12-31; from 2027-01-01 Google doubles them
		// (flash-tts $1.00/$18.00, flash-lite-tts $1.00/$12.00 per 1M).
		"gemini/gemini-3.8-flash-tts":      {Date: "2026-12-14", Input: 500_000, Output: 9_000_000},
		"gemini/gemini-3.8-flash-lite-tts": {Date: "2026-12-14", Input: 500_000, Output: 6_000_000},
		"gemini/gemini-embedding-001":      {Date: date, Input: 150_000, CachedInput: 150_000},
		"gemini/gemini-embedding-2":        {Date: date, Input: 200_000, CachedInput: 200_000},
		"anthropic/claude-sonnet-4-6":      {Date: date, Input: 3_000_000, CachedInput: 300_000, Output: 15_000_000},
		"anthropic/claude-haiku-4-5":       {Date: date, Input: 1_000_000, CachedInput: 100_000, Output: 5_000_000},
		"anthropic/claude-fable-5-2":       {Date: dateNov30, Input: 8_000_000, CachedInput: 200_000, Output: 40_000_000, Search: 10_000},
		"anthropic/claude-opus-5-5":        {Date: dateNov30, Input: 4_000_000, CachedInput: 200_000, Output: 20_000_000, Search: 10_000},
		"anthropic/claude-sonnet-5-5":      {Date: dateNov30, Input: 2_000_000, CachedInput: 100_000, Output: 10_000_000, Search: 10_000},
		"anthropic/claude-haiku-5-5":       {Date: dateNov30, Input: 100_000, CachedInput: 10_000, Output: 500_000, Search: 10_000},
		"openai/gpt-5":                     {Date: date, Input: 1_250_000, CachedInput: 125_000, Output: 10_000_000},
		"openai/gpt-5-mini":                {Date: date, Input: 250_000, CachedInput: 25_000, Output: 2_000_000},
		"responses/gpt-5":                  {Date: date, Input: 1_250_000, CachedInput: 125_000, Output: 10_000_000},
		"responses/gpt-5-mini":             {Date: date, Input: 250_000, CachedInput: 25_000, Output: 2_000_000},
	}
	for k, p := range map[string]Price{
		"gpt-6.2-sol":            {Date: dateNov30, Input: 2_000_000, CachedInput: 100_000, Output: 10_000_000, Search: 10_000},
		"gpt-6.1-sol":            {Date: dateNov30, Input: 2_000_000, CachedInput: 100_000, Output: 10_000_000, Search: 10_000},
		"gpt-6.1-terra":          {Date: dateNov30, Input: 1_000_000, CachedInput: 50_000, Output: 5_000_000, Search: 10_000},
		"gpt-6-luna":             {Date: dateNov30, Input: 100_000, CachedInput: 10_000, Output: 500_000, Search: 10_000},
		"gpt-5.4-mini":           {Date: dateNov30, Input: 750_000, CachedInput: 75_000, Output: 4_500_000, Search: 10_000},
		"gpt-5.4-nano":           {Date: dateNov30, Input: 200_000, CachedInput: 20_000, Output: 1_250_000, Search: 10_000},
		"text-embedding-3-small": {Date: dateNov30, Input: 20_000, CachedInput: 20_000},
		"text-embedding-3-large": {Date: dateNov30, Input: 130_000, CachedInput: 130_000},
	} {
		prices["openai/"+k] = p
		prices["responses/"+k] = p
	}
	for k, p := range map[string]Price{
		"deepseek-v4.1-flash": {Date: dateDec04, Input: 150_000, CachedInput: 3_000, Output: 600_000},
		"deepseek-v4-pro":     {Date: dateDec04, Input: 660_000, CachedInput: 22_000, Output: 1_980_000},
		"glm-5.3":             {Date: dateDec04, Input: 1_400_000, CachedInput: 260_000, Output: 4_400_000},
		"glm-5.3-flash":       {Date: dateDec04, Input: 150_000, CachedInput: 30_000, Output: 500_000},
		"glm-5.4":             {Date: dateDec04, Input: 1_400_000, CachedInput: 260_000, Output: 4_400_000},
		"hy3":                 {Date: dateDec04, Input: 140_000, CachedInput: 35_000, Output: 580_000},
		"hy4":                 {Date: dateDec04, Input: 834_000, CachedInput: 42_000, Output: 2_501_000},
		"hy4-flash":           {Date: dateDec04, Input: 70_000, CachedInput: 3_000, Output: 281_000},
		"kimi-k3":             {Date: dateDec04, Input: 3_000_000, CachedInput: 300_000, Output: 15_000_000},
		"kimi-k3.1-pro":       {Date: dateDec04, Input: 2_000_000, CachedInput: 200_000, Output: 10_000_000},
		"longcat-2.5":         {Date: dateDec04, Input: 300_000, CachedInput: 6_000, Output: 1_200_000},
		"mimo-v2.6-flash":     {Date: dateDec04, Input: 140_000, CachedInput: 2_800, Output: 280_000},
		"mimo-v2.6-pro":       {Date: dateDec04, Input: 435_000, CachedInput: 3_625, Output: 870_000},
		"minimax-m3.1-flash":  {Date: dateDec04, Input: 150_000, CachedInput: 15_000, Output: 600_000},
		"minimax-m4":          {Date: dateDec04, Input: 800_000, CachedInput: 50_000, Output: 3_100_000},
		"step-5":              {Date: dateDec04, Input: 1_000_000, CachedInput: 100_000, Output: 2_700_000},
	} {
		prices["opencode-go/"+k] = p
	}
	return prices
}
