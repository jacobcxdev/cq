package antigravity

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSteerActivePrompt(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		want         error
	}{{"accepted", "steer", nil}, {"rejected", "error", errTurn}, {"foreign", "mismatch", errProtocol}, {"partial", "partial", errTurn}, {"invalid", " ", errTurn}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			input := make(chan Steer, 1)
			req := Request{Dir: t.TempDir(), Model: testModel, Prompt: "steer-start", Steer: input}
			var output strings.Builder
			id, err := Run(ctx, os.Args[0], req, func(s string) error {
				output.WriteString(s)
				if s == "before" {
					s := Steer{Prompt: tc.prompt}
					if tc.prompt == "steer" {
						s.Images = []Image{{testPNG, "image/png"}}
					}
					input <- s
					close(input)
				}
				return nil
			})
			if !errors.Is(err, tc.want) || err == nil && (id != "active" || output.String() != "beforeafter") {
				t.Fatalf("session %q, output %q, err %v", id, output.String(), err)
			}
		})
	}
}
