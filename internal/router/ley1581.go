package router

import (
	"slices"
	"strings"
	"unicode"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// DataRightKind identifies a deterministic Ley 1581 command sent in a direct chat.
type DataRightKind string

const (
	DataRightNone          DataRightKind = ""
	DataRightOptOut        DataRightKind = "opt_out"
	DataRightAccess        DataRightKind = "access"
	DataRightDelete        DataRightKind = "delete"
	DataRightDeleteConfirm DataRightKind = "delete_confirm"
)

// Fixed Colombian Spanish replies for Ley 1581 chat commands (formal and direct,
// never using the literal word "usted").
const (
	ReplyLey1581OptOut          = "Listo. Se registró la solicitud de baja y no recibirá más mensajes."
	ReplyLey1581DeletePrompt    = "Para confirmar la eliminación escriba CONFIRMAR en los próximos 10 minutos."
	ReplyLey1581DeleteDone      = "Listo. Todos los datos registrados para esta cuenta fueron eliminados."
	ReplyLey1581DeleteExpired   = "El plazo de confirmación venció. Para eliminar los datos, envíe nuevamente la solicitud."
	ReplyLey1581DeleteWrongChat = "La confirmación debe enviarse desde el mismo chat donde se solicitó la eliminación."
)

var (
	ley1581AccentFold = strings.NewReplacer(
		"á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n",
	)

	ley1581DeletePhrases = []string{
		"borren mis datos",
		"borrar mis datos",
		"eliminen mis datos",
		"eliminar mis datos",
		"suprimir mis datos",
		"supriman mis datos",
	}
	ley1581OptOutPhrases = []string{
		"no quiero recibir mas mensajes",
		"darme de baja",
	}
	ley1581AccessPhrases = []string{
		"que datos tienen de mi",
		"que informacion tienen de mi",
		"conocer mis datos",
		"ver mis datos",
		"mis datos",
	}

	// Words that may surround a command without changing its meaning. A message
	// is a command only when, after trimming these, it equals a known phrase, so
	// "mis datos de pago" or "te envio mis datos" never match.
	ley1581LeadFillers = []string{
		"hola", "buenas", "buenos", "dias", "tardes", "noches", "por favor",
		"disculpa", "disculpe", "quiero que", "quiero", "solicito", "necesito", "deseo",
		"pido", "me gustaria", "quisiera",
	}
	ley1581TailFillers = []string{"por favor", "gracias", "ya", "personales", "ahora"}
)

// DetectDataRight deterministically classifies a Ley 1581 data-rights command
// from an inbound message without calling any model. Matching is accent- and
// case-insensitive. Group messages and poll votes are always ignored.
func DetectDataRight(msg core.InboundMessage) DataRightKind {
	if msg.GroupID != "" || msg.Vote != nil {
		return DataRightNone
	}
	norm := normalizeDataRightText(msg.Text)
	if norm == "" {
		return DataRightNone
	}

	// Single-word commands require an exact normalized message so normal
	// conversation (e.g. "confirmar mi pedido", "baja el precio") is never hijacked.
	switch norm {
	case "confirmar":
		return DataRightDeleteConfirm
	case "stop", "baja":
		return DataRightOptOut
	}

	core := trimFillers(norm)
	if slices.Contains(ley1581DeletePhrases, core) {
		return DataRightDelete
	}
	if slices.Contains(ley1581OptOutPhrases, core) {
		return DataRightOptOut
	}
	if slices.Contains(ley1581AccessPhrases, core) {
		return DataRightAccess
	}
	return DataRightNone
}

// trimFillers removes leading and trailing filler phrases from a normalized
// message and returns what remains.
func trimFillers(norm string) string {
	s := norm
	for changed := true; changed; {
		changed = false
		for _, f := range ley1581LeadFillers {
			if rest, ok := strings.CutPrefix(s, f+" "); ok {
				s, changed = rest, true
			}
		}
		for _, f := range ley1581TailFillers {
			if rest, ok := strings.CutSuffix(s, " "+f); ok {
				s, changed = rest, true
			}
		}
	}
	return s
}

func normalizeDataRightText(s string) string {
	s = ley1581AccentFold.Replace(strings.ToLower(s))
	words := strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return strings.Join(words, " ")
}
