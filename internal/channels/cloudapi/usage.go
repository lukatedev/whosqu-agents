package cloudapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// PriceSource is where the built-in price was read.
const PriceSource = "https://developers.facebook.com/documentation/business-messaging/whatsapp/pricing"

// defaultPrice is Meta's list rate of a service message to Colombia (+57),
// effective 2026-10-01 by Messaging account timezone.
var defaultPrice = Price{Market: "57", Micro: 2_945_500, Currency: "COP", Date: "2026-10-01"}

// defaultFreeService is Meta's monthly free tier of delivered service messages
// per business number.
const defaultFreeService = 1000

// Price is the dated rate of one billable service message to one market.
type Price struct {
	Market   string `json:"market"` // country calling code of the recipient, e.g. 57
	Micro    int64  `json:"amount_micro"`
	Currency string `json:"currency"`
	Date     string `json:"date"` // when the rate was taken from Meta's rate card
}

type pricing struct {
	price *Price
	free  int
	loc   *time.Location // nil: the agent timezone
}

// pricingOptions reads the price, free tier and billing timezone of a channel.
func pricingOptions(opts map[string]string) (pricing, error) {
	p := pricing{price: &defaultPrice, free: defaultFreeService}
	keys := []string{"service_price", "service_price_currency", "service_price_date", "service_price_market"}
	set := 0
	for _, k := range keys {
		if opts[k] != "" {
			set++
		}
	}
	switch {
	case set == len(keys):
		micro, err := parseMicro(opts["service_price"])
		if err != nil {
			return p, errors.New("cloudapi: service_price must be a decimal amount such as 2.9455")
		}
		if _, err := time.Parse(time.DateOnly, opts["service_price_date"]); err != nil {
			return p, errors.New("cloudapi: service_price_date must be a date such as 2026-10-01")
		}
		cur, market := opts["service_price_currency"], opts["service_price_market"]
		if len(cur) != 3 || strings.ToUpper(cur) != cur {
			return p, errors.New("cloudapi: service_price_currency must be a code such as COP")
		}
		if _, err := strconv.ParseUint(market, 10, 16); err != nil {
			return p, errors.New("cloudapi: service_price_market must be a calling code such as 57")
		}
		p.price = &Price{Market: market, Micro: micro, Currency: cur, Date: opts["service_price_date"]}
	case set != 0:
		return p, fmt.Errorf("cloudapi: %s must be set together", strings.Join(keys, ", "))
	}
	if v := opts["free_service_messages"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return p, errors.New("cloudapi: free_service_messages must be a whole number")
		}
		p.free = n
	}
	if v := opts["billing_timezone"]; v != "" {
		loc, err := time.LoadLocation(v)
		if err != nil {
			return p, errors.New("cloudapi: billing_timezone must be an IANA zone such as America/Bogota")
		}
		p.loc = loc
	}
	return p, nil
}

// parseMicro reads a non-negative decimal with at most 6 decimals.
func parseMicro(s string) (int64, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > 6 || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, errors.New("invalid amount")
	}
	frac += strings.Repeat("0", 6-len(frac))
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w > 1e9 {
		return 0, errors.New("invalid amount")
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil || f < 0 {
		return 0, errors.New("invalid amount")
	}
	return w*1_000_000 + f, nil
}

// marketOf returns the priced market when the recipient phone number is in it.
func (p pricing) marketOf(chatID string) string {
	if p.price == nil || looksLikeBSUID(chatID) || !strings.HasPrefix(chatID, p.price.Market) {
		return ""
	}
	return p.price.Market
}

// MonthUsage is the messaging of one business number in one calendar month.
type MonthUsage struct {
	Account       string `json:"account,omitempty"`
	PhoneNumberID string `json:"phone_number_id,omitempty"`
	Month         string `json:"month"` // YYYY-MM in the billing timezone
	Timezone      string `json:"timezone"`
	// Delivered non-template messages, which need an open 24 h window.
	ServiceMessages int `json:"service_messages"`
	FreeTier        int `json:"free_tier"`
	// Billable service messages: Meta's pricing object when present, else
	// estimated as those past the free tier.
	BillableService int `json:"billable_service"`
	// Service messages whose billing came from Meta's pricing object.
	ReportedByMeta int `json:"reported_by_meta"`
	// Billable service messages to a market without a configured price.
	UnpricedBillable int    `json:"unpriced_billable"`
	Price            *Price `json:"price"`
	// Estimated cost in millionths of Price.Currency; null when unknown.
	CostMicro        *int64 `json:"cost_micro"`
	TemplateMessages int    `json:"template_messages"`
	TemplateBillable int    `json:"template_billable_by_meta"` // cost not estimated
}

// UsageSpec names one Cloud API number: its account, phone number id and the
// channel options (pricing and billing timezone).
type UsageSpec struct {
	Account       string
	PhoneNumberID string
	Options       map[string]string
}

// Usage counts delivered messages per Cloud API number and calendar month,
// over the last months months including the current one. timezone is the
// tenant timezone, used when a number sets no billing_timezone.
func Usage(ctx context.Context, specs []UsageSpec, timezone string, db *sql.DB, months int, now time.Time) ([]MonthUsage, error) {
	out := []MonthUsage{}
	for _, ch := range specs {
		p, err := pricingOptions(ch.Options)
		if err != nil {
			return nil, err
		}
		loc := p.loc
		if loc == nil {
			if loc, err = time.LoadLocation(timezone); err != nil {
				return nil, err
			}
		}
		t := now.In(loc)
		start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, 1-months, 0)
		got, err := usageOf(ctx, db, ch.Account, ch.PhoneNumberID, p, loc, start)
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	return out, nil
}

func usageOf(ctx context.Context, db *sql.DB, account, phoneID string, p pricing, loc *time.Location, start time.Time) ([]MonthUsage, error) {
	rows, err := db.QueryContext(ctx, `SELECT kind, market, delivered_at, pricing_billable FROM cloudapi_delivery
		WHERE account = ? AND phone_number_id = ? AND delivered_at >= ? ORDER BY delivered_at, id`,
		account, phoneID, start.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MonthUsage
	for rows.Next() {
		var kind, market string
		var at int64
		var billable sql.NullBool
		if err := rows.Scan(&kind, &market, &at, &billable); err != nil {
			return nil, err
		}
		month := time.Unix(at, 0).In(loc).Format("2006-01")
		if len(out) == 0 || out[len(out)-1].Month != month {
			out = append(out, MonthUsage{Account: account, PhoneNumberID: phoneID, Month: month,
				Timezone: loc.String(), FreeTier: p.free, Price: p.price})
		}
		u := &out[len(out)-1]
		if kind == "template" {
			u.TemplateMessages++
			if billable.Valid && billable.Bool {
				u.TemplateBillable++
			}
			continue
		}
		u.ServiceMessages++
		charged := u.ServiceMessages > p.free
		if billable.Valid {
			u.ReportedByMeta++
			charged = billable.Bool
		}
		if !charged {
			continue
		}
		u.BillableService++
		if p.price == nil || market != p.price.Market {
			u.UnpricedBillable++
		}
	}
	for i := range out {
		u := &out[i]
		if u.UnpricedBillable == 0 {
			var cost int64
			if p.price != nil {
				cost = int64(u.BillableService) * p.price.Micro
			}
			u.CostMicro = &cost
		}
	}
	return out, rows.Err()
}
