package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/proxy"
)

type ZAIPeakHoldCmd struct {
	Status  struct{} `cmd:"" help:"Show the Z.ai peak hold setting and any current pause"`
	Enable  struct{} `cmd:"" help:"Hold paid requests at peak and end any current pause"`
	Disable struct {
		Current bool `help:"Pause the hold only until the current peak ends"`
	} `cmd:"" help:"Allow paid requests at peak, permanently or just for this window"`
}

type zaiPeakHoldDependencies struct {
	loadConfig func(create bool) (*proxy.Config, error)
	saveConfig func(*proxy.Config) error
	now        func() time.Time
	output     io.Writer
}

func defaultZAIPeakHoldDependencies() zaiPeakHoldDependencies {
	return zaiPeakHoldDependencies{
		loadConfig: func(create bool) (*proxy.Config, error) {
			if create {
				return proxy.LoadConfig()
			}
			return proxy.LoadExistingConfig()
		},
		saveConfig: proxy.SaveConfig,
		now:        time.Now,
		output:     os.Stdout,
	}
}

func runZAIPeakHoldCommand(command string, options ZAIPeakHoldCmd, jsonOutput bool, deps zaiPeakHoldDependencies) error {
	cfg, err := deps.loadConfig(command == "enable")
	if errors.Is(err, os.ErrNotExist) && command != "enable" {
		cfg = &proxy.Config{}
	} else if err != nil {
		return err
	}
	now := deps.now()
	peak, end := zaiprov.CodingPeakAt(now)
	enabled, skipUntil := cfg.ZAIHoldDuringPeak, cfg.ZAIPeakHoldSkipUntil
	switch command {
	case "enable":
		enabled, skipUntil = true, 0
	case "disable":
		if options.Disable.Current {
			if peak && enabled {
				skipUntil = end.Unix()
			}
		} else {
			enabled, skipUntil = false, 0
		}
	case "status":
	default:
		return errors.New("unknown Z.ai peak hold command")
	}
	if cfg.ZAIHoldDuringPeak != enabled || cfg.ZAIPeakHoldSkipUntil != skipUntil {
		cfg.ZAIHoldDuringPeak, cfg.ZAIPeakHoldSkipUntil = enabled, skipUntil
		if err := deps.saveConfig(cfg); err != nil {
			return err
		}
	}
	var disabledUntil string
	if enabled && !cfg.ZAIPeakHoldEnabledAt(now) {
		disabledUntil = end.Format(time.RFC3339)
	}
	if jsonOutput {
		return json.NewEncoder(deps.output).Encode(struct {
			Enabled       bool   `json:"enabled"`
			DisabledUntil string `json:"disabled_until,omitempty"`
		}{enabled, disabledUntil})
	}
	switch {
	case disabledUntil != "":
		_, err = fmt.Fprintf(deps.output, "Z.ai peak hold paused until %s. Later peak windows remain enabled.\n", end.Format("15:04 UTC"))
	case !enabled:
		_, err = fmt.Fprintln(deps.output, "Z.ai peak hold disabled.")
	case options.Disable.Current:
		_, err = fmt.Fprintln(deps.output, "No peak window is active. Z.ai peak hold remains enabled.")
	default:
		_, err = fmt.Fprintln(deps.output, "Z.ai peak hold enabled.")
	}
	return err
}
