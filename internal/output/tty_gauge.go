package output

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

const gaugeWidth = 7

// renderSustainGauge returns a 7-character sustainability gauge string.
// The gauge shows a marker at the given position; dim suppresses colour.
// pos -1 means unknown (no marker placed).
func renderSustainGauge(pos int, dim bool) string {
	return renderSustainGaugeWithStyle(pos, dim, lipgloss.Style{}, false)
}

func renderSustainGaugeWithStyle(pos int, dim bool, markerStyle lipgloss.Style, useMarkerStyle bool) string {
	style := gaugeStyle(pos)
	if dim {
		style = dimStyle
	} else if useMarkerStyle {
		style = markerStyle
	}
	return renderSustainTrack(gaugeWidth, pos, style)
}

func renderSustainTrack(width, pos int, markerStyle lipgloss.Style) string {
	var b strings.Builder
	b.Grow(width * 12)
	for i := 0; i < width; i++ {
		if i == pos {
			b.WriteString(markerStyle.Render("\u2502"))
		} else {
			b.WriteString(dimStyle.Render("\u2500"))
		}
	}
	return b.String()
}
