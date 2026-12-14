package builtin

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/analyst"
)

// OwnerBriefing builds the text of the daily owner briefing from the same data
// as owner_business_summary (last 24 hours) and owner_pending_items: counts and
// ids only, never customer names, phone numbers or message text. It reads only
// the given agent database.
func OwnerBriefing(ctx context.Context, db *sql.DB, now time.Time) (string, error) {
	s, err := buildOwnerSummary(ctx, db, "24h", now.Add(-24*time.Hour), now)
	if err != nil {
		return "", err
	}
	p, err := buildOwnerPending(ctx, db, now)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("Resumen diario del negocio (últimas 24 horas)\n")
	fmt.Fprintf(&b, "Conversaciones activas: %d. Mensajes recibidos: %d, enviados: %d. Contactos nuevos: %d.\n",
		s.Conversations, s.InboundMessages, s.OutboundMessages, s.NewContacts)
	fmt.Fprintf(&b, "Pagos confirmados: %d", s.PaymentsConfirmed)
	for _, m := range s.ConfirmedAmounts {
		fmt.Fprintf(&b, " (%s %s)", m.Amount, m.Currency)
	}
	b.WriteString(".\n")
	fmt.Fprintf(&b, "Pendientes: pagos por revisar %d (prioritarios %d), conversaciones con un asesor %d, aprobaciones %d.",
		s.PaymentsPending, s.PaymentsPriority, s.HandoffsOpen, s.ApprovalsPending)
	if len(p.Payments) > 0 {
		ids := make([]string, 0, len(p.Payments))
		for _, r := range p.Payments {
			ids = append(ids, r.ID)
		}
		b.WriteString("\nPagos por revisar: " + strings.Join(ids, ", "))
	}
	if len(p.Handoffs) > 0 {
		ids := make([]string, 0, len(p.Handoffs))
		for _, h := range p.Handoffs {
			ids = append(ids, h.Conversation)
		}
		b.WriteString("\nConversaciones con un asesor: " + strings.Join(ids, ", "))
	}
	if len(p.Approvals) > 0 {
		ids := make([]string, 0, len(p.Approvals))
		for _, a := range p.Approvals {
			ids = append(ids, a.ID)
		}
		b.WriteString("\nAprobaciones: " + strings.Join(ids, ", "))
	}
	// One line from the latest sales report when the analyst produced a recent one.
	if r, found, err := analyst.Latest(ctx, db); err == nil && found && now.Sub(r.CreatedAt) >= 0 && now.Sub(r.CreatedAt) < analyst.StaleAfter {
		b.WriteString("\n" + analyst.Line(r))
	}
	return b.String(), nil
}
