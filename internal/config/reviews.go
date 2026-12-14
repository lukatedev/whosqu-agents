package config

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Review request bounds and defaults.
const (
	DefaultReviewDelayHours   = 48
	MinReviewDelayHours       = 1
	MaxReviewDelayHours       = 720
	DefaultReviewText         = "Gracias por confiar en nosotros. ¿Cómo calificaría su experiencia, de 1 (mala) a 5 (excelente)? Puede responder con el número y un comentario."
	DefaultReviewTemplateLang = "es_CO"
	maxReviewTextBytes        = 500
)

var (
	reviewTemplateName = regexp.MustCompile(`^[a-z0-9_]{1,512}$`)
	reviewTemplateLang = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?$`)
)

type reviewsFile struct {
	Enabled          bool   `yaml:"enabled"`
	DelayHours       *int   `yaml:"delay_hours"`
	Text             string `yaml:"text"`
	Template         string `yaml:"template"`
	TemplateLanguage string `yaml:"template_language"`
}

// Reviews is the validated opt-in post-sale review request policy of one
// agent. The zero value is disabled (fail closed).
type Reviews struct {
	Enabled          bool
	DelayHours       int
	Text             string
	Template         string
	TemplateLanguage string
}

// Delay returns how long after delivery the request is sent.
func (r Reviews) Delay() time.Duration { return time.Duration(r.DelayHours) * time.Hour }

// EffectiveText returns the configured request text or DefaultReviewText.
func (r Reviews) EffectiveText() string {
	if strings.TrimSpace(r.Text) != "" {
		return r.Text
	}
	return DefaultReviewText
}

// EffectiveTemplateLanguage returns the configured template language or the default.
func (r Reviews) EffectiveTemplateLanguage() string {
	if r.TemplateLanguage != "" {
		return r.TemplateLanguage
	}
	return DefaultReviewTemplateLang
}

// Validate checks that an enabled policy has valid bounds. A disabled
// zero-value policy is always valid.
func (r Reviews) Validate() error {
	if !r.Enabled {
		return nil
	}
	if r.DelayHours < MinReviewDelayHours || r.DelayHours > MaxReviewDelayHours {
		return fmt.Errorf("delay_hours must be between %d and %d, got %d", MinReviewDelayHours, MaxReviewDelayHours, r.DelayHours)
	}
	if r.Text != "" && (strings.TrimSpace(r.Text) == "" || len(r.Text) > maxReviewTextBytes || CheckText(r.Text) != nil) {
		return fmt.Errorf("text must be non-empty valid text of at most %d bytes", maxReviewTextBytes)
	}
	if r.Template != "" && !reviewTemplateName.MatchString(r.Template) {
		return fmt.Errorf("template %q must contain only lowercase letters, digits and underscores", r.Template)
	}
	if r.TemplateLanguage != "" && !reviewTemplateLang.MatchString(r.TemplateLanguage) {
		return fmt.Errorf("template_language %q must be a locale code such as es_CO", r.TemplateLanguage)
	}
	return nil
}

func buildReviews(f *reviewsFile) (Reviews, error) {
	if f == nil {
		return Reviews{}, nil
	}
	r := Reviews{Enabled: f.Enabled, DelayHours: DefaultReviewDelayHours, Text: f.Text, Template: f.Template, TemplateLanguage: f.TemplateLanguage}
	if f.DelayHours != nil {
		r.DelayHours = *f.DelayHours
	}
	if r.DelayHours < MinReviewDelayHours || r.DelayHours > MaxReviewDelayHours {
		return Reviews{}, fmt.Errorf("delay_hours: must be between %d and %d", MinReviewDelayHours, MaxReviewDelayHours)
	}
	if f.Text != "" && (strings.TrimSpace(f.Text) == "" || len(f.Text) > maxReviewTextBytes || CheckText(f.Text) != nil) {
		return Reviews{}, fmt.Errorf("text: must be non-empty valid text of at most %d bytes", maxReviewTextBytes)
	}
	if f.Template != "" && !reviewTemplateName.MatchString(f.Template) {
		return Reviews{}, fmt.Errorf("template: %q must contain only lowercase letters, digits and underscores", f.Template)
	}
	if f.TemplateLanguage != "" && !reviewTemplateLang.MatchString(f.TemplateLanguage) {
		return Reviews{}, fmt.Errorf("template_language: %q must be a locale code such as es_CO", f.TemplateLanguage)
	}
	if f.Template != "" && r.TemplateLanguage == "" {
		r.TemplateLanguage = DefaultReviewTemplateLang
	}
	return r, nil
}
