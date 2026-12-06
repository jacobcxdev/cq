package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/jacobcxdev/cq/internal/proxy"
)

type ZAIPeakHoldCmd struct {
	Status  struct{} `cmd:"" help:"Show the saved Z.ai peak hold setting"`
	Enable  struct{} `cmd:"" help:"Hold new Coding Plan requests during peak hours"`
	Disable struct{} `cmd:"" help:"Allow new Coding Plan requests during peak hours"`
}

type zaiPeakHoldDependencies struct {
	loadConfig func(create bool) (*proxy.Config, error)
	saveConfig func(*proxy.Config) error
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
		output:     os.Stdout,
	}
}

func runZAIPeakHoldCommand(command string, jsonOutput bool, deps zaiPeakHoldDependencies) error {
	cfg, err := deps.loadConfig(command == "enable")
	if errors.Is(err, os.ErrNotExist) && command != "enable" {
		cfg = &proxy.Config{}
	} else if err != nil {
		return err
	}
	restart := false
	switch command {
	case "enable", "disable":
		if enabled := command == "enable"; cfg.ZAIHoldDuringPeak != enabled {
			cfg.ZAIHoldDuringPeak = enabled
			if err := deps.saveConfig(cfg); err != nil {
				return err
			}
			restart = true
		}
	case "status":
	default:
		return errors.New("unknown Z.ai peak hold command")
	}
	if jsonOutput {
		return json.NewEncoder(deps.output).Encode(struct {
			Enabled         bool `json:"enabled"`
			RestartRequired bool `json:"restart_required,omitempty"`
		}{cfg.ZAIHoldDuringPeak, restart})
	}
	status := "disabled"
	if cfg.ZAIHoldDuringPeak {
		status = "enabled"
	}
	if restart {
		status += ". Run cq service restart to apply"
	}
	_, err = fmt.Fprintf(deps.output, "Z.ai peak hold %s.\n", status)
	return err
}
