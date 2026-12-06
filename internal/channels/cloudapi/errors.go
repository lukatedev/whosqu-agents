package cloudapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/lukatedev/whosqu-agents/internal/channels"
)

// Error classes follow Meta's error code reference, read on 2026-11-28:
// https://developers.facebook.com/documentation/business-messaging/whatsapp/support/error-codes
// An error response means Meta did not accept the message, so a retry cannot
// duplicate it.

// retryCodes are temporary: throttling, rate limits and outages.
var retryCodes = map[int]bool{
	2:      true, // temporary downtime or overload
	4:      true, // app API call rate limit
	80007:  true, // WhatsApp Business Account rate limit
	130429: true, // Cloud API throughput reached
	131000: true, // unknown error; "Try again"
	131016: true, // service temporarily unavailable
	131056: true, // pair rate limit: too many messages to the same recipient
	131057: true, // account in maintenance mode (throughput upgrade)
	133004: true, // server temporarily unavailable
}

// permanentCodes are never retried, whatever the HTTP status.
var permanentCodes = map[int]bool{
	130403: true, // the business blocked the recipient
	131026: true, // undeliverable: not on WhatsApp, old version or terms not accepted
	131047: true, // more than 24 h since the last user message: send a template
	131048: true, // spam rate limit: restricted for quality, not a timing issue
	131049: true, // marketing not delivered for ecosystem health; a retry does not help
	131050: true, // the recipient stopped marketing messages
	131053: true, // media upload failed
}

// classify reports whether an error code must be retried with backoff.
func classify(status, code int) (retry bool) {
	switch {
	case retryCodes[code]:
		return true
	case permanentCodes[code], code >= 132000 && code <= 132016: // template errors
		return false
	}
	// Unknown codes: Meta's own 429 and 5xx answers are temporary.
	return status == http.StatusTooManyRequests || status >= 500
}

// errRetry marks a failure the outbox retries with backoff.
var errRetry = errors.New("cloudapi: temporary failure, retried with backoff")

func parseAPIError(status int, body []byte) error {
	var apiErr struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &apiErr)

	msg := "cloudapi: http " + strconv.Itoa(status)
	if apiErr.Error.Code != 0 {
		msg += " code " + strconv.Itoa(apiErr.Error.Code)
	}
	if classify(status, apiErr.Error.Code) {
		return errors.Join(errRetry, errors.New(msg))
	}
	return errors.Join(channels.ErrPermanent, errors.New(msg))
}
