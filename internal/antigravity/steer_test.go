package antigravity

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQueuedSteer(t *testing.T) {
	for _, prompt := range []string{"queued-tool", "queued-thought", "queued-stop"} {
		t.Run(prompt, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			input := make(chan Steer, 1)
			input <- Steer{Prompt: "steer", Images: []Image{{testPNG, "image/png"}}}
			req := Request{Dir: t.TempDir(), SessionID: "active", Model: testModel, Prompt: prompt, Steer: input}
			if prompt == "queued-stop" {
				req.OnUsage = func(Usage) { cancel() }
			}
			var output strings.Builder
			id, err := Run(ctx, os.Args[0], req, func(s string) error { output.WriteString(s); return nil })
			if prompt == "queued-stop" {
				if !errors.Is(err, context.Canceled) || len(input) != 1 || output.Len() != 0 {
					t.Fatalf("Stop failed: queued=%d output=%q error=%v", len(input), output.String(), err)
				}
				if _, err := os.Stat(filepath.Join(req.Dir, "cancelled")); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil || id != "active" || output.String() != "after" || len(input) != 0 {
				t.Fatalf("queued=%d session=%q output=%q error=%v", len(input), id, output.String(), err)
			}
		})
	}
}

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
