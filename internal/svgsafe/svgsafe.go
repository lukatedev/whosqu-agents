// Package svgsafe sanitizes untrusted inline SVG logos with a strict allowlist
// and validates the other branding values (colours, support URLs) that travel
// with them. Sanitize re-serialises the document token by token and rejects it
// whole on any violation, so partial output never exists.
package svgsafe

import (
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"
)

// MaxBytes is the largest logo accepted.
const MaxBytes = 64 << 10

const (
	svgNS   = "http://www.w3.org/2000/svg"
	xlinkNS = "http://www.w3.org/1999/xlink"

	maxDepth    = 24
	maxElements = 1000
	maxAttrLen  = 4096
)

// FallbackMark is the neutral mark used when a logo is missing or rejected.
const FallbackMark = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="16 16 128 128" width="32" height="32" aria-hidden="true"><rect x="16" y="16" width="128" height="128" rx="32" fill="#4338ca"/><circle cx="76" cy="74" r="30" fill="none" stroke="#ffffff" stroke-width="12"/><path d="M106 74 V122" fill="none" stroke="#ffffff" stroke-width="12" stroke-linecap="round"/><circle cx="76" cy="74" r="7" fill="#fbbf24"/></svg>`

var errRejected = errors.New("svgsafe: svg rejected")

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

var allowedElements = set("svg", "g", "defs", "path", "circle", "ellipse", "rect", "line", "polyline", "polygon",
	"linearGradient", "radialGradient", "stop", "clipPath", "mask", "title", "desc", "use")

var allowedAttrs = set("id", "viewBox", "width", "height", "x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry",
	"fx", "fy", "d", "points", "fill", "fill-opacity", "fill-rule", "clip-rule", "stroke", "stroke-width", "stroke-linecap",
	"stroke-linejoin", "stroke-miterlimit", "stroke-dasharray", "stroke-dashoffset", "stroke-opacity", "opacity",
	"transform", "offset", "stop-color", "stop-opacity", "gradientUnits", "gradientTransform", "spreadMethod",
	"clip-path", "mask", "clipPathUnits", "maskUnits", "preserveAspectRatio", "role")

var (
	idRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.:-]*$`)
	localRefRe = regexp.MustCompile(`^#[A-Za-z_][A-Za-z0-9_.:-]*$`)
	urlRefRe   = regexp.MustCompile(`(?i)url\(\s*#[A-Za-z_][A-Za-z0-9_.:-]*\s*\)`)
	dataAttrRe = regexp.MustCompile(`^(data|aria)-[a-z0-9-]+$`)
	colorRe    = regexp.MustCompile(`^#(?:[0-9A-Fa-f]{3}|[0-9A-Fa-f]{6})$`)
)

// Or returns the sanitized svg, or FallbackMark when svg is empty or rejected.
func Or(svg string) string {
	if out, err := Sanitize(svg); err == nil {
		return out
	}
	return FallbackMark
}

// Sanitize returns the allowlist-clean serialisation of svg. On any violation
// it returns "" and an error.
func Sanitize(svg string) (string, error) {
	if len(svg) > MaxBytes { // measured before trimming so padding cannot hide size
		return "", errRejected
	}
	svg = strings.TrimSpace(svg)
	if svg == "" || !strings.HasPrefix(svg, "<svg") {
		return "", errRejected
	}
	dec := xml.NewDecoder(strings.NewReader(svg))
	dec.Strict = true
	dec.Entity = nil // only the five predefined XML entities
	var (
		b        strings.Builder
		stack    []string
		open     bool // a start tag is written but not yet closed
		elements int
		rooted   bool
		done     bool
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || done {
			return "", errRejected
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if elements++; elements > maxElements || len(stack) >= maxDepth {
				return "", errRejected
			}
			if !allowedElements[t.Name.Local] || (t.Name.Space != "" && t.Name.Space != svgNS) {
				return "", errRejected
			}
			if len(stack) == 0 && (rooted || t.Name.Local != "svg") {
				return "", errRejected
			}
			attrs, err := cleanAttrs(t, len(stack) == 0)
			if err != nil {
				return "", err
			}
			if open {
				b.WriteString(">")
			}
			b.WriteString("<" + t.Name.Local + attrs)
			open, rooted = true, true
			stack = append(stack, t.Name.Local)
		case xml.EndElement:
			if len(stack) == 0 {
				return "", errRejected
			}
			if open {
				b.WriteString("/>")
				open = false
			} else {
				b.WriteString("</" + stack[len(stack)-1] + ">")
			}
			stack = stack[:len(stack)-1]
			done = len(stack) == 0
		case xml.CharData:
			text := string(t)
			if strings.TrimSpace(text) == "" {
				if len(stack) > 0 && text != "" {
					if open {
						b.WriteString(">")
						open = false
					}
					b.WriteString(text)
				}
				continue
			}
			if len(stack) == 0 || (stack[len(stack)-1] != "title" && stack[len(stack)-1] != "desc") {
				return "", errRejected
			}
			if open {
				b.WriteString(">")
				open = false
			}
			b.WriteString(escape(text))
		case xml.Comment:
			// dropped
		default: // Directive (DOCTYPE, entities) and ProcInst
			return "", errRejected
		}
	}
	if !done || len(stack) != 0 {
		return "", errRejected
	}
	return b.String(), nil
}

func cleanAttrs(t xml.StartElement, root bool) (string, error) {
	var b strings.Builder
	seen := map[string]bool{}
	hasNS := false
	for _, a := range t.Attr {
		name := a.Name.Local
		out := name
		val := a.Value
		if len(val) > maxAttrLen {
			return "", errRejected
		}
		switch {
		case a.Name.Space == "" && name == "xmlns":
			if val != svgNS {
				return "", errRejected
			}
			hasNS = true
		case a.Name.Space == "xmlns" && name == "xlink":
			if val != xlinkNS {
				return "", errRejected
			}
			out = "xmlns:xlink"
		case (a.Name.Space == xlinkNS || a.Name.Space == "xlink") && name == "href":
			out = "xlink:href"
			if t.Name.Local != "use" || !localRefRe.MatchString(val) {
				return "", errRejected
			}
		case a.Name.Space != "":
			return "", errRejected
		case name == "href":
			if t.Name.Local != "use" || !localRefRe.MatchString(val) {
				return "", errRejected
			}
		case name == "id":
			if !idRe.MatchString(val) {
				return "", errRejected
			}
		case allowedAttrs[name] || dataAttrRe.MatchString(name):
			if !safeValue(val) {
				return "", errRejected
			}
		default: // includes every on* handler and style
			return "", errRejected
		}
		if seen[out] {
			return "", errRejected
		}
		seen[out] = true
		b.WriteString(" " + out + `="` + escape(val) + `"`)
	}
	if root && !hasNS {
		return ` xmlns="` + svgNS + `"` + b.String(), nil
	}
	return b.String(), nil
}

// safeValue rejects script-capable values and any url() that is not a local #id.
func safeValue(v string) bool {
	l := strings.ToLower(v)
	for _, bad := range []string{"javascript:", "data:", "vbscript:", "expression(", "@import", "<", "\x00"} {
		if strings.Contains(l, bad) {
			return false
		}
	}
	return !strings.Contains(urlRefRe.ReplaceAllString(l, ""), "url(")
}

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func escape(s string) string { return escaper.Replace(s) }

// Color returns c when it is a #rgb or #rrggbb colour, else "".
func Color(c string) string {
	if colorRe.MatchString(c) {
		return c
	}
	return ""
}

// HTTPSURL returns u when it is an absolute https URL with a host and no
// control characters, else "".
func HTTPSURL(u string) string {
	if u == "" || len(u) > 2048 {
		return ""
	}
	for _, r := range u {
		if r < 0x21 || r == 0x7f {
			return ""
		}
	}
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" || p.Hostname() == "" || p.User != nil {
		return ""
	}
	return u
}
