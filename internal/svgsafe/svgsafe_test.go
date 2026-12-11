package svgsafe

import (
	"strings"
	"testing"
)

const studioMark = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 -25 520 520" width="32" height="32" aria-hidden="true"><path fill="none" stroke="#1f3fff" stroke-width="4" stroke-linecap="round" d="M155 185C235 100 390 40 470 50 520 56 520 105 462 132 440 148 412 168 390 190"/><circle cx="462" cy="132" r="13" fill="#1f3fff"/><path fill="#0f27b8" d="M157 95 205 62V318L157 338Z"/><path fill="#1f3fff" d="M205 62 270 15V290L205 318Z"/><path fill="#0f27b8" d="M150 415 470 308 250 452Q228 462 205 445Z"/><path fill="#1f3fff" d="M155 185C80 230 15 320 15 370 20 420 90 440 160 422L465 312C490 295 490 255 462 232L305 140V222L375 262 205 340C150 360 100 362 75 345 40 320 70 250 155 185Z"/><path fill="#0f27b8" d="M375 262 462 232C490 255 490 295 465 312Z"/></svg>`

func TestSanitize_KeepsDefaultAndStudioMarksUnchanged(t *testing.T) {
	for name, in := range map[string]string{
		"default":   FallbackMark,
		"studio":    studioMark,
		"padded":    "  \n" + FallbackMark + "\n ",
		"data attr": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10" data-custom-logo="yes"><rect width="10" height="10"/></svg>`,
		"gradient":  `<svg xmlns="http://www.w3.org/2000/svg"><defs><linearGradient id="g"><stop offset="0" stop-color="#fff"/></linearGradient></defs><rect fill="url(#g)" width="1" height="1"/></svg>`,
		"title":     `<svg xmlns="http://www.w3.org/2000/svg"><title>A &amp; B</title><g/></svg>`,
	} {
		got, err := Sanitize(in)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if want := strings.TrimSpace(in); got != want {
			t.Errorf("%s: output changed:\n got %s\nwant %s", name, got, want)
		}
	}
}

func TestSanitize_AddsMissingNamespaceToRoot(t *testing.T) {
	got, err := Sanitize(`<svg viewBox="0 0 1 1"><rect width="1" height="1"/></svg>`)
	if err != nil || !strings.HasPrefix(got, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1">`) {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestSanitize_RejectsHostileInput(t *testing.T) {
	const ns = `xmlns="http://www.w3.org/2000/svg"`
	for name, in := range map[string]string{
		"empty":              "",
		"not svg":            "<div>x</div>",
		"not xml":            "<svg",
		"doctype":            `<!DOCTYPE svg [<!ENTITY x "y">]><svg ` + ns + `/>`,
		"entity":             `<svg ` + ns + `><title>&xxe;</title></svg>`,
		"xml decl":           `<?xml version="1.0"?><svg ` + ns + `/>`,
		"processing instr":   `<svg ` + ns + `><?php x ?></svg>`,
		"script":             `<svg ` + ns + `><script>alert(1)</script></svg>`,
		"foreignObject":      `<svg ` + ns + `><foreignObject><div/></foreignObject></svg>`,
		"style element":      `<svg ` + ns + `><style>*{}</style></svg>`,
		"style attr":         `<svg ` + ns + ` style="x:y"/>`,
		"onload":             `<svg ` + ns + ` onload="x()"/>`,
		"onclick uppercase":  `<svg ` + ns + `><rect ONCLICK="x()"/></svg>`,
		"use element":        `<svg ` + ns + `><defs><g id="a"><rect/></g></defs><use href="#a"/></svg>`,
		"use xlink local":    `<svg ` + ns + ` xmlns:xlink="http://www.w3.org/1999/xlink"><use xlink:href="#a"/></svg>`,
		"external href":      `<svg ` + ns + `><use href="https://evil.example/x.svg#a"/></svg>`,
		"xlink js href":      `<svg ` + ns + ` xmlns:xlink="http://www.w3.org/1999/xlink"><use xlink:href="javascript:x()"/></svg>`,
		"a element":          `<svg ` + ns + `><a href="#x"><rect/></a></svg>`,
		"image":              `<svg ` + ns + `><image href="#x"/></svg>`,
		"external url paint": `<svg ` + ns + `><rect fill="url(https://evil.example/x)"/></svg>`,
		"url data":           `<svg ` + ns + `><rect fill="url(data:image/png;base64,AA)"/></svg>`,
		"url mixed":          `<svg ` + ns + `><rect fill="url(#a) url(//x)"/></svg>`,
		"js scheme value":    `<svg ` + ns + `><rect fill="javascript:x()"/></svg>`,
		"foreign namespace":  `<svg ` + ns + `><x:rect xmlns:x="urn:evil"/></svg>`,
		"wrong root ns":      `<svg xmlns="urn:evil"/>`,
		"two roots":          `<svg ` + ns + `/><svg ` + ns + `/>`,
		"trailing junk":      `<svg ` + ns + `/>junk`,
		"text in group":      `<svg ` + ns + `><g>hello</g></svg>`,
		"duplicate attr":     `<svg ` + ns + ` width="1" width="2"/>`,
		"unknown attr":       `<svg ` + ns + ` foo="1"/>`,
		"set element":        `<svg ` + ns + `><set attributeName="href" to="javascript:x()"/></svg>`,
		"animate":            `<svg ` + ns + `><animate attributeName="href"/></svg>`,
		"bad id":             `<svg ` + ns + `><g id="a b"/></svg>`,
		"over 64 KiB":        "<svg " + ns + ">" + strings.Repeat(" ", MaxBytes) + "</svg>",
		"deep":               "<svg " + ns + ">" + strings.Repeat("<g>", 100) + strings.Repeat("</g>", 100) + "</svg>",
	} {
		if got, err := Sanitize(in); err == nil || got != "" {
			t.Errorf("%s: accepted (got %q, err %v)", name, got, err)
		}
	}
}

func TestOrFallback_NeverReturnsPartialOutput(t *testing.T) {
	if got := Or(`<svg xmlns="http://www.w3.org/2000/svg"><rect/><script>x</script></svg>`); got != FallbackMark {
		t.Fatalf("hostile logo not replaced by the fallback mark: %q", got)
	}
	if got := Or(""); got != FallbackMark {
		t.Fatalf("empty logo must give the fallback mark, got %q", got)
	}
	if got := Or(FallbackMark); got != FallbackMark {
		t.Fatal("fallback mark must survive its own sanitizer")
	}
}

func TestSafeColor_And_SafeHTTPSURL(t *testing.T) {
	for in, want := range map[string]string{"#fff": "#fff", "#1F3fFF": "#1F3fFF", "#12345": "", "red": "", "#ggg": "", "": "", "#fff;x": "", "url(x)": ""} {
		if got := Color(in); got != want {
			t.Errorf("Color(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"https://help.example/x": "https://help.example/x", "http://a.example": "", "javascript:x": "", "//a.example": "", "https://": "", "": "", "https://a.example/\x00": ""} {
		if got := HTTPSURL(in); got != want {
			t.Errorf("HTTPSURL(%q) = %q, want %q", in, got, want)
		}
	}
}
