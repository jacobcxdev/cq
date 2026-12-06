package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestZAIPeakHoldOptIn(t *testing.T) {
	var saved []byte
	var writes int
	var output bytes.Buffer
	deps := zaiPeakHoldDependencies{
		loadConfig: func(create bool) (*proxy.Config, error) {
			cfg := &proxy.Config{}
			if len(saved) == 0 && !create {
				return nil, os.ErrNotExist
			}
			if len(saved) == 0 {
				cfg.ZAIWindowPriming.Enabled = true
				return cfg, nil
			}
			return cfg, json.Unmarshal(saved, cfg)
		},
		saveConfig: func(cfg *proxy.Config) error {
			writes++
			data, err := json.Marshal(cfg)
			saved = data
			return err
		},
		output: &output,
	}
	for _, tc := range []struct {
		command string
		want    string
		writes  int
	}{
		{"status", `{"enabled":false}`, 0},
		{"enable", `{"enabled":true,"restart_required":true}`, 1},
		{"status", `{"enabled":true}`, 1},
		{"disable", `{"enabled":false,"restart_required":true}`, 2},
		{"status", `{"enabled":false}`, 2},
	} {
		output.Reset()
		if err := runZAIPeakHoldCommand(tc.command, true, deps); err != nil {
			t.Fatal(err)
		}
		if got := output.String(); got != tc.want+"\n" || writes != tc.writes {
			t.Fatalf("%s returned %s with %d writes", tc.command, got, writes)
		}
		if len(saved) != 0 {
			var cfg proxy.Config
			if err := json.Unmarshal(saved, &cfg); err != nil || !cfg.ZAIWindowPriming.Enabled {
				t.Fatal("peak hold changed the separate window priming setting")
			}
		}
	}
}
