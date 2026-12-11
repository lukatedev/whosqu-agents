// Package assemble wires the default open-core engine components, extension
// registries, branding, plan catalog, brain supervisor, and Ley 1581 subject
// erasure handlers.
package assemble

import (
	"github.com/lukatedev/whosqu-agents/internal/svgsafe"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// DefaultBranding is the neutral open-core ext.BrandingProvider.
type DefaultBranding struct{}

var (
	_ ext.BrandingProvider     = DefaultBranding{}
	_ ext.RichBrandingProvider = DefaultBranding{}
)

const defaultLogoSVG = svgsafe.FallbackMark

func (DefaultBranding) BrandName() string { return "whosqu-agents" }

func (DefaultBranding) DefaultNotice(lang string) string {
	switch lang {
	case "en", "en-US", "en-GB":
		return "DRAFT: By continuing this chat you agree that your messages are processed to answer your request. Reply 'accept' to continue."
	default:
		return "BORRADOR: Al continuar aceptas el tratamiento de tus datos personales para atender tu consulta (Ley 1581 de 2012). Responde 'acepto' para continuar."
	}
}

func (DefaultBranding) PanelTheme() ext.Theme {
	return ext.Theme{
		AccentColor: "#4338ca",
		LogoText:    "whosqu-agents",
	}
}

func (DefaultBranding) RichPanelTheme() ext.RichTheme {
	return ext.RichTheme{
		AccentColor:          "#4338ca",
		SecondaryAccentColor: "#fbbf24",
		LogoSVG:              defaultLogoSVG,
	}
}
