package cloudapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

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

// authFailure reports a credential or permission problem: an expired or revoked
// access token (code 190, HTTP 401), a permission denial (code 10) or a
// permission error (codes 200-299). It does not fix itself, but fixing the token
// makes the message deliverable, so it is retried and the operator is alerted
// instead of dead-lettering every queued reply.
func authFailure(status, code int) bool {
	return status == http.StatusUnauthorized || code == 190 || code == 10 || (code >= 200 && code <= 299)
}

// classify reports whether an error code must be retried with backoff.
func classify(status, code int) (retry bool) {
	switch {
	case authFailure(status, code), retryCodes[code]:
		return true
	case permanentCodes[code], code >= 132000 && code <= 132016: // template errors
		return false
	}
	// Unknown codes: Meta's own 429 and 5xx answers are temporary.
	return status == http.StatusTooManyRequests || status >= 500
}

// errRetry marks a failure the outbox retries with backoff.
var errRetry = errors.New("cloudapi: temporary failure, retried with backoff")

// errAuth marks a credential or permission failure (always also errRetry): the
// operator must renew the access token or fix the app permissions.
var errAuth = errors.New("cloudapi: access token or permission rejected; renew the credential")

func parseAPIError(status int, body []byte) error {
	var apiErr struct {
		Error struct {
			Type      string `json:"type"`
			Code      int    `json:"code"`
			Subcode   int    `json:"error_subcode"`
			FBTraceID string `json:"fbtrace_id"`
		} `json:"error"`
	}
	parseErr := json.Unmarshal(body, &apiErr)

	msg := "cloudapi: http " + strconv.Itoa(status)
	if parseErr != nil {
		msg += " (body is not a Graph API error)"
	}
	if x := apiErr.Error; x.Code != 0 {
		msg += " code " + strconv.Itoa(x.Code)
		if x.Subcode != 0 {
			msg += "/" + strconv.Itoa(x.Subcode)
		}
		if x.Type != "" {
			msg += " " + x.Type
		}
		if x.FBTraceID != "" {
			msg += " fbtrace_id " + x.FBTraceID
		}
	}
	err := errors.New(msg)
	if authFailure(status, apiErr.Error.Code) {
		return errors.Join(errRetry, errAuth, err)
	}
	if classify(status, apiErr.Error.Code) {
		return errors.Join(errRetry, err)
	}
	return errors.Join(channels.ErrPermanent, err)
}

// apiError builds the error of an API answer and alerts the operator when the
// credential was rejected.
func (c *Channel) apiError(ctx context.Context, status int, body []byte) error {
	err := parseAPIError(status, body)
	if errors.Is(err, errAuth) {
		now := c.now().UnixNano()
		last := c.authFailureLog.Load()
		if now-last >= int64(time.Minute) && c.authFailureLog.CompareAndSwap(last, now) {
			c.log.Error("cloudapi: access token or permission rejected; messages are retried until the credential is fixed",
				"account", c.account, "error", err)
			c.deps.RecordAudit(ctx, "cloudapi_auth", "deny", "access token or permission rejected; renew the credential")
		}
	}
	return err
}
