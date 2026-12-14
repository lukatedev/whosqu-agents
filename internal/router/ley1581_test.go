package router_test

import (
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestLey1581WA_DetectCommandsAccentAndCaseInsensitive(t *testing.T) {
	cases := []struct {
		name string
		msg  core.InboundMessage
		want router.DataRightKind
	}{
		// Opt-out phrases & keywords
		{
			name: "opt_out phrase plain",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "no quiero recibir mas mensajes"},
			want: router.DataRightOptOut,
		},
		{
			name: "opt_out phrase accented uppercase",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "¡No quiero recibir MÁS mensajes, gracias!"},
			want: router.DataRightOptOut,
		},
		{
			name: "opt_out darme de baja",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "Quiero darme de baja por favor"},
			want: router.DataRightOptOut,
		},
		{
			name: "opt_out STOP",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "STOP"},
			want: router.DataRightOptOut,
		},
		{
			name: "opt_out stop lowercase punctuation",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "  stop! "},
			want: router.DataRightOptOut,
		},
		{
			name: "opt_out BAJA",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "BAJA"},
			want: router.DataRightOptOut,
		},
		{
			name: "opt_out baja lowercase",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "baja."},
			want: router.DataRightOptOut,
		},

		// Data access phrases
		{
			name: "access que datos tienen de mi plain",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "que datos tienen de mi"},
			want: router.DataRightAccess,
		},
		{
			name: "access accented question",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "¿Qué datos tienen de mí?"},
			want: router.DataRightAccess,
		},
		{
			name: "access mis datos",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "mis datos"},
			want: router.DataRightAccess,
		},
		{
			name: "access quiero ver mis datos",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "Hola, quiero conocer MIS DATOS"},
			want: router.DataRightAccess,
		},

		// Deletion phrases (must take precedence over "mis datos")
		{
			name: "delete borren mis datos",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "borren mis datos"},
			want: router.DataRightDelete,
		},
		{
			name: "delete eliminar mis datos uppercase",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "Por favor ELIMINAR MIS DATOS ya"},
			want: router.DataRightDelete,
		},
		{
			name: "delete suprimir mis datos",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "Solicito suprimir mis datos."},
			want: router.DataRightDelete,
		},

		// Deletion confirmation
		{
			name: "delete confirm exact",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "CONFIRMAR"},
			want: router.DataRightDeleteConfirm,
		},
		{
			name: "delete confirm lowercase punctuation",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "  confirmar! "},
			want: router.DataRightDeleteConfirm,
		},

		// Non-matches (normal conversation must not be hijacked)
		{
			name: "normal confirmar pedido",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "quiero confirmar mi pedido"},
			want: router.DataRightNone,
		},
		{
			name: "normal baja precio",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "baja el precio por favor"},
			want: router.DataRightNone,
		},
		{
			name: "normal stop in sentence",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "necesito un stop para la moto"},
			want: router.DataRightNone,
		},
		{
			name: "normal greeting",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "Hola, cuanto vale el envio"},
			want: router.DataRightNone,
		},
		{
			name: "empty text",
			msg:  core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: "   "},
			want: router.DataRightNone,
		},

		// Groups MUST always be ignored
		{
			name: "group opt_out ignored",
			msg:  core.InboundMessage{Channel: "whatsmeow", ChatID: "120363001@g.us", GroupID: "120363001@g.us", Text: "STOP"},
			want: router.DataRightNone,
		},
		{
			name: "group access ignored",
			msg:  core.InboundMessage{Channel: "whatsmeow", ChatID: "120363001@g.us", GroupID: "120363001@g.us", Text: "que datos tienen de mi"},
			want: router.DataRightNone,
		},
		{
			name: "group delete ignored",
			msg:  core.InboundMessage{Channel: "whatsmeow", ChatID: "120363001@g.us", GroupID: "120363001@g.us", Text: "borren mis datos"},
			want: router.DataRightNone,
		},
		{
			name: "group confirm ignored",
			msg:  core.InboundMessage{Channel: "whatsmeow", ChatID: "120363001@g.us", GroupID: "120363001@g.us", Text: "CONFIRMAR"},
			want: router.DataRightNone,
		},

		// Poll votes ignored
		{
			name: "poll vote ignored",
			msg:  core.InboundMessage{Channel: "whatsmeow", ChatID: "573001112233", Text: "STOP", Vote: &core.PollVote{Selected: []string{"STOP"}}},
			want: router.DataRightNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := router.DetectDataRight(tc.msg)
			if got != tc.want {
				t.Fatalf("DetectDataRight(%q, group=%q) = %q, want %q", tc.msg.Text, tc.msg.GroupID, got, tc.want)
			}
		})
	}
}

func TestLey1581WA_CopyNeverUsesUsted(t *testing.T) {
	replies := []string{
		router.ReplyLey1581OptOut,
		router.ReplyLey1581DeletePrompt,
		router.ReplyLey1581DeleteDone,
		router.ReplyLey1581DeleteExpired,
		router.ReplyLey1581DeleteWrongChat,
	}
	for _, r := range replies {
		if strings.Contains(strings.ToLower(r), "usted") {
			t.Fatalf("reply contains forbidden word 'usted': %q", r)
		}
	}
	wantPrompt := "Para confirmar la eliminación escriba CONFIRMAR en los próximos 10 minutos."
	if router.ReplyLey1581DeletePrompt != wantPrompt {
		t.Fatalf("ReplyLey1581DeletePrompt = %q, want %q", router.ReplyLey1581DeletePrompt, wantPrompt)
	}
}

func TestLey1581WA_DetectNoFalsePositives(t *testing.T) {
	for _, text := range []string{
		"mis datos de pago",
		"te envio mis datos",
		"actualiza mis datos de envio",
		"puedo eliminar mis datos de pago",
		"quiero ver mis datos de envio",
		"baja el precio",
		"puedo darme de baja de la lista de precios",
		"stop para la moto",
		"quiero bajar el precio",
	} {
		if got := router.DetectDataRight(core.InboundMessage{Channel: "cloudapi", ChatID: "573001112233", Text: text}); got != router.DataRightNone {
			t.Errorf("DetectDataRight(%q) = %q, want none", text, got)
		}
	}
	for text, want := range map[string]router.DataRightKind{
		"Solicito mis datos personales": router.DataRightAccess,
		"quiero conocer mis datos":      router.DataRightAccess,
		"Qué información tienen de mí?": router.DataRightAccess,
		"mis datos":                     router.DataRightAccess,
		"borren mis datos por favor":    router.DataRightDelete,
		"quiero que borren mis datos":   router.DataRightDelete,
	} {
		if got := router.DetectDataRight(core.InboundMessage{Text: text}); got != want {
			t.Errorf("DetectDataRight(%q) = %q, want %q", text, got, want)
		}
	}
}
