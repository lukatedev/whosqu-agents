package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Follow-up policy bounds and defaults.
const (
	DefaultFollowUpAfter              = 20 * time.Hour
	MinFollowUpAfter                  = 1 * time.Hour
	MaxFollowUpAfter                  = 23 * time.Hour
	DefaultFollowUpMaxPerConversation = 1
	MaxFollowUpPerConversation        = 3
	DefaultFollowUpText               = "¿Le podemos ayudar con algo más? Quedamos atentos."
	DefaultFollowUpTemplateLanguage   = "es_CO"
	maxFollowUpTextBytes              = 500
)

var (
	followUpTemplateName = regexp.MustCompile(`^[a-z0-9_]{1,512}$`)
	followUpTemplateLang = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?$`)
)

type followUpFile struct {
	Enabled            bool   `yaml:"enabled"`
	After              string `yaml:"after"`
	MaxPerConversation *int   `yaml:"max_per_conversation"`
	Text               string `yaml:"text"`
	Template           string `yaml:"template"`
	TemplateLanguage   string `yaml:"template_language"`
}

// FollowUp is the validated opt-in follow-up policy of one agent. The zero
// value is disabled (fail closed).
type FollowUp struct {
	Enabled            bool
	After              time.Duration
	MaxPerConversation int
	Text               string
	Template           string
	TemplateLanguage   string
}

// EffectiveText returns the configured follow-up text or DefaultFollowUpText.
func (f FollowUp) EffectiveText() string {
	if strings.TrimSpace(f.Text) != "" {
		return f.Text
	}
	return DefaultFollowUpText
}

// EffectiveTemplateLanguage returns the configured template language or DefaultFollowUpTemplateLanguage.
func (f FollowUp) EffectiveTemplateLanguage() string {
	if f.TemplateLanguage != "" {
		return f.TemplateLanguage
	}
	return DefaultFollowUpTemplateLanguage
}

// Validate checks that an enabled FollowUp policy has valid bounds. A disabled
// zero-value policy is always valid.
func (f FollowUp) Validate() error {
	if !f.Enabled {
		return nil
	}
	if f.After < MinFollowUpAfter || f.After > MaxFollowUpAfter {
		return fmt.Errorf("after must be between %s and %s, got %s", MinFollowUpAfter, MaxFollowUpAfter, f.After)
	}
	if f.MaxPerConversation < 1 || f.MaxPerConversation > MaxFollowUpPerConversation {
		return fmt.Errorf("max_per_conversation must be between 1 and %d, got %d", MaxFollowUpPerConversation, f.MaxPerConversation)
	}
	if f.Text != "" {
		if strings.TrimSpace(f.Text) == "" || len(f.Text) > maxFollowUpTextBytes || CheckText(f.Text) != nil {
			return fmt.Errorf("text must be non-empty valid text of at most %d bytes", maxFollowUpTextBytes)
		}
	}
	if f.Template != "" && !followUpTemplateName.MatchString(f.Template) {
		return fmt.Errorf("template %q must contain only lowercase letters, digits and underscores", f.Template)
	}
	if f.TemplateLanguage != "" && !followUpTemplateLang.MatchString(f.TemplateLanguage) {
		return fmt.Errorf("template_language %q must be a locale code such as es_CO", f.TemplateLanguage)
	}
	return nil
}

func buildFollowUp(f *followUpFile) (FollowUp, error) {
	if f == nil {
		return FollowUp{}, nil
	}
	after := DefaultFollowUpAfter
	if f.After != "" {
		d, err := time.ParseDuration(f.After)
		if err != nil {
			return FollowUp{}, fmt.Errorf("after: %w", err)
		}
		if d < MinFollowUpAfter || d > MaxFollowUpAfter {
			return FollowUp{}, fmt.Errorf("after: must be between %s and %s", MinFollowUpAfter, MaxFollowUpAfter)
		}
		after = d
	}
	maxConv := DefaultFollowUpMaxPerConversation
	if f.MaxPerConversation != nil {
		if *f.MaxPerConversation < 1 || *f.MaxPerConversation > MaxFollowUpPerConversation {
			return FollowUp{}, fmt.Errorf("max_per_conversation: must be between 1 and %d", MaxFollowUpPerConversation)
		}
		maxConv = *f.MaxPerConversation
	}
	text := DefaultFollowUpText
	if f.Text != "" {
		if strings.TrimSpace(f.Text) == "" {
			return FollowUp{}, errors.New("text: must not be whitespace only")
		}
		if len(f.Text) > maxFollowUpTextBytes || CheckText(f.Text) != nil {
			return FollowUp{}, fmt.Errorf("text: must be valid text of at most %d bytes", maxFollowUpTextBytes)
		}
		text = f.Text
	}
	if f.Template != "" && !followUpTemplateName.MatchString(f.Template) {
		return FollowUp{}, fmt.Errorf("template: %q must contain only lowercase letters, digits and underscores", f.Template)
	}
	lang := f.TemplateLanguage
	if lang != "" && !followUpTemplateLang.MatchString(lang) {
		return FollowUp{}, fmt.Errorf("template_language: %q must be a locale code such as es_CO", lang)
	}
	if f.Template != "" && lang == "" {
		lang = DefaultFollowUpTemplateLanguage
	}
	return FollowUp{
		Enabled:            f.Enabled,
		After:              after,
		MaxPerConversation: maxConv,
		Text:               text,
		Template:           f.Template,
		TemplateLanguage:   lang,
	}, nil
}
