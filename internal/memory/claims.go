package memory

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// WriteTools are the tools whose success backs a claim of having remembered.
var WriteTools = []string{"memory_save", "memory_correct", "memory_delete", "memory_propose", "memory_decide", "memory_undo"}

var claim = regexp.MustCompile(`(?i)(\blo (voy a )?recordar(é|e\b)|\bme acordar(é|e\b)|\blo tendr[ée] (presente|en cuenta)\b|` +
	`\b(lo )?(he )?(guard[ée]|guardado|anot[ée]|anotado|registr[ée]|registrado) (en|para) (la |mi )?(memoria|futuro)\b|` +
	`\bqueda (anotado|guardado|registrado)\b|\b(ya )?lo (guard|anot|memoric)(é|e\b)|` +
	`\bi(['’]ll| will) remember\b|\b(saved|stored|added) (it |this |that )?(to|in) (my )?memory\b|\bi['’]ve (saved|noted) (it|that|this)\b)`)

// UnsavedNote is appended to a reply that claims a memory that was not written.
const UnsavedNote = "(Nota: en este turno no quedó nada guardado en la memoria.)"

// GuardReply checks a claim of remembering against a successful memory write of
// the same turn, read from the tool call journal. It returns the text to send
// and whether the note was added. The engine calls it before PreOutbound.
func GuardReply(ctx context.Context, db *sql.DB, id core.Identity, reply string) (string, bool, error) {
	if !claim.MatchString(reply) {
		return reply, false, nil
	}
	args := []any{string(id.Turn)}
	marks := ""
	for i, t := range WriteTools {
		if i > 0 {
			marks += ","
		}
		marks += "?"
		args = append(args, t)
	}
	var n int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tool_calls WHERE turn_id = ? AND state = 'done' AND tool IN ("+marks+")", args...).Scan(&n)
	if err != nil {
		return reply, false, fmt.Errorf("memory: check claim: %w", err)
	}
	if n > 0 {
		return reply, false, nil
	}
	return reply + "\n\n" + UnsavedNote, true, nil
}
