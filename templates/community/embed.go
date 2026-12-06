// Package community embeds the generic community agent templates.
package community

import "embed"

// FS holds the community templates, one directory per template id.
//
//go:embed all:shop-general
var FS embed.FS
