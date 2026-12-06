// Package community embeds the generic community agent templates.
package community

import "embed"

// FS holds the community templates, one directory per template id.
//
//go:embed all:barberia
//go:embed all:cafeteria
//go:embed all:distribuidora-pedidos
//go:embed all:gimnasio
//go:embed all:hotel
//go:embed all:mesa-atencion
//go:embed all:muebleria
//go:embed all:restaurante
//go:embed all:salon-belleza
//go:embed all:shop-general
//go:embed all:veterinaria
//go:embed all:zapateria
var FS embed.FS
