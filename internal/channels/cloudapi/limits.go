package cloudapi

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Defaults from Meta, read on 2026-11-28: 80 messages per second per business
// number (https://developers.facebook.com/documentation/business-messaging/whatsapp/throughput)
// and, per recipient, 1 message every 6 seconds with bursts of up to 45
// (https://developers.facebook.com/documentation/business-messaging/whatsapp/about-the-platform#rate-limits).
const (
	defaultRatePerSecond = 80
	defaultPairInterval  = 6 * time.Second
	defaultPairBurst     = 45
	maxPairs             = 10000
)

// sendLimits paces message sends of one business number. A send that would
// wait past its deadline fails as temporary, so the outbox retries it later.
type sendLimits struct {
	number    *rate.Limiter
	pairEvery rate.Limit
	pairBurst int

	mu    sync.Mutex
	pairs map[string]*rate.Limiter
}

func newSendLimits(opts map[string]string) (*sendLimits, error) {
	perSecond := float64(defaultRatePerSecond)
	if v := opts["rate_per_second"]; v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || f > 10000 {
			return nil, errors.New("cloudapi: rate_per_second must be a number between 0 and 10000")
		}
		perSecond = f
	}
	every := defaultPairInterval
	if v := opts["pair_interval"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > time.Hour {
			return nil, errors.New("cloudapi: pair_interval must be a duration such as 6s, at most 1h")
		}
		every = d
	}
	burst := defaultPairBurst
	if v := opts["pair_burst"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			return nil, errors.New("cloudapi: pair_burst must be between 1 and 1000")
		}
		burst = n
	}
	return &sendLimits{
		number:    rate.NewLimiter(rate.Limit(perSecond), max(1, int(perSecond))),
		pairEvery: rate.Every(every),
		pairBurst: burst,
		pairs:     map[string]*rate.Limiter{},
	}, nil
}

// wait blocks until both the recipient and the number may send once more.
func (l *sendLimits) wait(ctx context.Context, chatID string) error {
	if err := l.pair(chatID).Wait(ctx); err != nil {
		return errors.Join(errRetry, fmt.Errorf("cloudapi: recipient send rate: %w", err))
	}
	if err := l.number.Wait(ctx); err != nil {
		return errors.Join(errRetry, fmt.Errorf("cloudapi: number send rate: %w", err))
	}
	return nil
}

func (l *sendLimits) pair(chatID string) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	if p := l.pairs[chatID]; p != nil {
		return p
	}
	if len(l.pairs) >= maxPairs {
		// A full bucket is the same as a new one.
		now := time.Now()
		for k, p := range l.pairs {
			if p.TokensAt(now) >= float64(p.Burst()) {
				delete(l.pairs, k)
			}
		}
	}
	p := rate.NewLimiter(l.pairEvery, l.pairBurst)
	l.pairs[chatID] = p
	return p
}
