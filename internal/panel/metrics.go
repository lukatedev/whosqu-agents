package panel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

type approvalPreview struct {
	AgentID   string
	ID        string
	ToolName  string
	Args      string
	ExpiresAt time.Time
}

type convPreview struct {
	AgentID      string
	ID           string `json:"id"`
	Channel      string `json:"channel"`
	ChatID       string `json:"chat_id"`
	ProfileID    string `json:"profile_id"`
	LastActivity int64  `json:"last_activity_at"`
}

type approvalView struct {
	ID        string    `json:"id"`
	Profile   string    `json:"profile"`
	Channel   string    `json:"channel"`
	Tool      string    `json:"tool"`
	Summary   string    `json:"summary"`
	Execution bool      `json:"execution"`
	ExpiresAt time.Time `json:"expires_at"`
}

// hostedUsage is the only usage a client on a studio_hosted plan sees: requests
// against the plan limit, never costs, tokens or models.
type hostedUsage struct {
	Used, Limit, Percent int
	HasLimit             bool
}

func (h *hostedUsage) add(used, limit int) {
	h.Used += used
	h.Limit += limit
	h.HasLimit = h.Limit > 0
	h.Percent = 0
	if h.HasLimit {
		h.Percent = min(100, max(0, h.Used*100/h.Limit))
	}
}

// usageReply is the union of both usage shapes of GET /v1/agents/{id}/usage.
type usageReply struct {
	Usage []struct {
		Day          string `json:"day"`
		Requests     int    `json:"requests"`
		CostMicroUSD int64  `json:"cost_micro_usd"`
	} `json:"usage"`
	RequestsUsed  *int `json:"requests_used"`
	RequestsLimit int  `json:"requests_limit"`
}

func agentInitials(name string) string {
	parts := strings.Fields(strings.TrimSpace(name))
	if len(parts) == 0 {
		return "AG"
	}
	if len(parts) == 1 {
		r := []rune(parts[0])
		if len(r) >= 2 {
			return strings.ToUpper(string(r[:2]))
		}
		return strings.ToUpper(string(r))
	}
	return strings.ToUpper(string([]rune(parts[0])[0]) + string([]rune(parts[1])[0]))
}

func (s *Server) populateDashboardMetrics(ctx context.Context, se *sessionEntry, d *dashboardData) {
	sort.Slice(d.Agents, func(i, j int) bool { return d.Agents[i].ID < d.Agents[j].ID })
	d.TotalCount = len(d.Agents)
	for _, a := range d.Agents {
		if a.Paused {
			d.PausedCount++
		} else {
			d.ActiveCount++
		}
	}

	now := s.now().UTC()
	today := now.Format(time.DateOnly)
	dayMap := map[string]*usageDay{}
	for i := 29; i >= 0; i-- {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		dayMap[day] = &usageDay{Day: day}
	}

	limit := len(d.Agents)
	if limit > 10 {
		limit = 10
	}

	var costTodayMicro int64
	var budgetDaily float64
	var hasBudget bool

	for _, ag := range d.Agents[:limit] {
		if code, data, err := s.callAdmin(ctx, se.cred(), http.MethodGet, "/v1/agents/"+ag.ID+"/usage?days=30", nil); err == nil && code == http.StatusOK {
			var u usageReply
			if json.Unmarshal(data, &u) == nil {
				if u.RequestsUsed != nil {
					if d.HostedUsage == nil {
						d.HostedUsage = &hostedUsage{}
					}
					d.HostedUsage.add(*u.RequestsUsed, u.RequestsLimit)
				}
				for _, row := range u.Usage {
					if row.Day == today {
						d.MessagesToday += row.Requests
						costTodayMicro += row.CostMicroUSD
					}
					if slot, ok := dayMap[row.Day]; ok {
						slot.Requests += row.Requests
						slot.CostMicroUSD += row.CostMicroUSD
					}
				}
			}
		}

		if se.role != "studio" {
			continue
		}

		if code, data, err := s.callAdmin(ctx, se.cred(), http.MethodGet, "/v1/agents/"+ag.ID+"/budget", nil); err == nil && code == http.StatusOK {
			var b struct {
				DailyUSD float64 `json:"daily_usd"`
			}
			if json.Unmarshal(data, &b) == nil && b.DailyUSD > 0 {
				budgetDaily += b.DailyUSD
				hasBudget = true
			}
		}

		if code, data, err := s.callAdmin(ctx, se.cred(), http.MethodGet, "/v1/agents/"+ag.ID+"/approvals", nil); err == nil && code == http.StatusOK {
			var ap struct {
				Approvals []approvalView `json:"approvals"`
			}
			if json.Unmarshal(data, &ap) == nil {
				d.PendingApprovals += len(ap.Approvals)
				for _, item := range ap.Approvals {
					if len(d.ApprovalPreviews) < 4 {
						d.ApprovalPreviews = append(d.ApprovalPreviews, approvalPreview{
							AgentID:   ag.ID,
							ID:        item.ID,
							ToolName:  item.Tool,
							Args:      item.Summary,
							ExpiresAt: item.ExpiresAt,
						})
					}
				}
			}
		}

		if code, data, err := s.callAdmin(ctx, se.cred(), http.MethodGet, "/v1/agents/"+ag.ID+"/logs?n=20", nil); err == nil && code == http.StatusOK {
			var lg struct {
				Logs []panelLog `json:"logs"`
			}
			if json.Unmarshal(data, &lg) == nil {
				for _, l := range lg.Logs {
					if l.Error != "" || l.Decision == "deny" {
						d.ErrorsCount++
					}
				}
			}
		}

		if code, data, err := s.callAdmin(ctx, se.cred(), http.MethodGet, "/v1/agents/"+ag.ID+"/conversations", nil); err == nil && code == http.StatusOK {
			var cv struct {
				Conversations []convPreview `json:"conversations"`
			}
			if json.Unmarshal(data, &cv) == nil {
				for _, c := range cv.Conversations {
					c.AgentID = ag.ID
					d.RecentConvs = append(d.RecentConvs, c)
				}
			}
		}
	}

	sort.Slice(d.RecentConvs, func(i, j int) bool {
		return d.RecentConvs[i].LastActivity > d.RecentConvs[j].LastActivity
	})
	if len(d.RecentConvs) > 6 {
		d.RecentConvs = d.RecentConvs[:6]
	}

	d.CostTodayFormatted = fmt.Sprintf("$%.2f", float64(costTodayMicro)/1_000_000.0)
	if hasBudget {
		d.BudgetSubtitle = fmt.Sprintf("of $%.2f daily budget", budgetDaily)
	} else {
		d.BudgetSubtitle = "No daily budget set"
	}

	series30 := make([]usageDay, 0, 30)
	for i := 29; i >= 0; i-- {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		series30 = append(series30, *dayMap[day])
	}
	series7 := series30[23:]
	series1 := series30[29:]

	var msgSpark, costSpark []float64
	for _, s7 := range series7 {
		d.Messages7d += s7.Requests
		msgSpark = append(msgSpark, float64(s7.Requests))
		costSpark = append(costSpark, float64(s7.CostMicroUSD)/1_000_000.0)
	}
	d.MessagesSpark = buildSparkline(msgSpark)
	d.CostSpark = buildSparkline(costSpark)
	d.Chart1D = buildChartPanel("1D", series1)
	d.Chart1W = buildChartPanel("1W", series7)
	d.Chart1M = buildChartPanel("1M", series30)
}
