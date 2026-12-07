// Package assemble wires the default open-core engine components, extension
// registries, branding, plan catalog, brain supervisor, and Ley 1581 subject
// erasure handlers.
package assemble

import "github.com/lukatedev/whosqu-agents/pkg/ext"

// DefaultBranding is the neutral open-core ext.BrandingProvider.
type DefaultBranding struct{}

var (
	_ ext.BrandingProvider     = DefaultBranding{}
	_ ext.RichBrandingProvider = DefaultBranding{}
)

const defaultLogoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="16 16 128 128" width="32" height="32" aria-hidden="true"><rect x="16" y="16" width="128" height="128" rx="32" fill="#4338ca"/><circle cx="76" cy="74" r="30" fill="none" stroke="#ffffff" stroke-width="12"/><path d="M106 74 V122" fill="none" stroke="#ffffff" stroke-width="12" stroke-linecap="round"/><circle cx="76" cy="74" r="7" fill="#fbbf24"/></svg>`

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
