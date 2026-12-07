package output

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/jacobcxdev/cq/internal/app"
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

func appendAPICredit(header string, balance app.CodexAPICreditBalance, width int) string {
	const maxTitleWidth = codexRunoutColumn - 2
	if visibleWidth(header) > maxTitleWidth {
		header = lipgloss.NewStyle().MaxWidth(maxTitleWidth-1).Render(header) + "…"
	}
	// Compare directly against the 50% and 20% quota boundaries without rounding the ratio.
	style := redStyle
	switch {
	case balance.AvailableMicros == 0:
		style = boldRedStyle
	case balance.GrantedMicros == 0:
		style = dimStyle
	case balance.AvailableMicros > balance.GrantedMicros/2:
		style = greenStyle
	case balance.AvailableMicros > balance.GrantedMicros/5:
		style = yellowStyle
	}
	field := fmt.Sprintf("%s %*s", codexAPICreditIcon, width, formatAPICredit(balance.AvailableMicros))
	return header + strings.Repeat(" ", codexRunoutColumn-visibleWidth(header)) + style.Render(field)
}
