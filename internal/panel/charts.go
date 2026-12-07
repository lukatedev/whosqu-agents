package panel

import (
	"fmt"
	"strings"
)

type usageDay struct {
	Day          string
	Requests     int
	CostMicroUSD int64
}

type chartPoint struct {
	X, Y         float64
	XPct, YPct   string
	Label, Value string
}

type chartPanel struct {
	Range    string
	HasData  bool
	LinePath string
	AreaPath string
	Points   []chartPoint
	MaxLabel string
	MidLabel string
}

func buildChartPanel(rangeName string, series []usageDay) chartPanel {
	p := chartPanel{Range: rangeName}
	if len(series) == 0 {
		return p
	}
	hasNonZero := false
	maxVal := 0
	for _, s := range series {
		if s.Requests > 0 || s.CostMicroUSD > 0 {
			hasNonZero = true
		}
		if s.Requests > maxVal {
			maxVal = s.Requests
		}
	}
	if !hasNonZero {
		return p
	}
	p.HasData = true
	if maxVal < 1 {
		maxVal = 1
	}
	p.MaxLabel = fmt.Sprintf("%d req", maxVal)
	p.MidLabel = fmt.Sprintf("%d req", maxVal/2)

	const (
		w     = 640.0
		h     = 190.0
		padX  = 16.0
		padY  = 16.0
		baseY = h - padY
	)
	usableW := w - 2*padX
	usableH := h - 2*padY

	var line strings.Builder
	var area strings.Builder
	n := len(series)
	for i, d := range series {
		x := padX
		if n > 1 {
			x = padX + (float64(i)/float64(n-1))*usableW
		} else {
			x = w / 2
		}
		y := baseY - (float64(d.Requests)/float64(maxVal))*usableH
		if i == 0 {
			fmt.Fprintf(&line, "M %.1f %.1f", x, y)
			fmt.Fprintf(&area, "M %.1f %.1f L %.1f %.1f", x, baseY, x, y)
		} else {
			fmt.Fprintf(&line, " L %.1f %.1f", x, y)
			fmt.Fprintf(&area, " L %.1f %.1f", x, y)
		}
		cost := float64(d.CostMicroUSD) / 1_000_000.0
		p.Points = append(p.Points, chartPoint{
			X:     x,
			Y:     y,
			XPct:  fmt.Sprintf("%.1f", (x/w)*100),
			YPct:  fmt.Sprintf("%.1f", (y/h)*100),
			Label: d.Day,
			Value: fmt.Sprintf("%d req ($%.2f)", d.Requests, cost),
		})
	}
	if n == 1 {
		fmt.Fprintf(&area, " L %.1f %.1f Z", w/2, baseY)
	} else {
		fmt.Fprintf(&area, " L %.1f %.1f Z", padX+usableW, baseY)
	}
	p.LinePath = line.String()
	p.AreaPath = area.String()
	return p
}

func buildSparkline(vals []float64) string {
	if len(vals) < 2 {
		return ""
	}
	maxVal := 0.0
	for _, v := range vals {
		if v > maxVal {
			maxVal = v
		}
	}
	if maxVal <= 0 {
		return ""
	}
	const w, h, pad = 72.0, 28.0, 3.0
	var b strings.Builder
	for i, v := range vals {
		x := pad + (float64(i)/float64(len(vals)-1))*(w-2*pad)
		y := (h - pad) - (v/maxVal)*(h-2*pad)
		if i == 0 {
			fmt.Fprintf(&b, "M %.1f %.1f", x, y)
		} else {
			fmt.Fprintf(&b, " L %.1f %.1f", x, y)
		}
	}
	return b.String()
}
