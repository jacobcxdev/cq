package output

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

const codexAPICreditIcon = "\U000F0114"

func formatAPICredit(micros int64) string {
	// Platform supplies non-negative USD balances in millionths of a dollar.
	// Round to whole cents without a floating-point conversion.
	cents := micros / 10_000
	if micros%10_000 >= 5_000 {
		cents++
	}
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}

func appendAPICredit(header string, micros int64, width int) string {
	const maxTitleWidth = codexRunoutColumn - 2
	if visibleWidth(header) > maxTitleWidth {
		header = lipgloss.NewStyle().MaxWidth(maxTitleWidth-1).Render(header) + "…"
	}
	style := greenStyle
	if micros == 0 {
		style = redStyle
	}
	field := fmt.Sprintf("%s %*s", codexAPICreditIcon, width, formatAPICredit(micros))
	return header + strings.Repeat(" ", codexRunoutColumn-visibleWidth(header)) + style.Render(field)
}
