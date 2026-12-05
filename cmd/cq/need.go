package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

var needLocalDependencies = localCodexResetScheduleDependencies

type NeedCmd struct {
	Load     string   `arg:"" help:"Expected demand: current, a positive multiple such as 2x, or clear"`
	Duration []string `arg:"" optional:"" help:"Duration, e.g. 10m, 2:30, or 2 hours and 30 minutes"`
}

var (
	needClockPattern    = regexp.MustCompile(`^([0-9]+):([0-5][0-9])$`)
	needUnitPattern     = regexp.MustCompile(`^([0-9]+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m)`)
	needBareMinutes     = regexp.MustCompile(`^[0-9]+$`)
	needMultiplePattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)x$`)
)

// needDuration accepts integer days, hours and minutes. H:MM is elapsed time.
func needDuration(text string) (time.Duration, error) {
	invalid := errors.New("expected a positive duration, for example 10m, 2:30, or 2 hours and 30 minutes")
	rest := strings.ToLower(strings.TrimSpace(text))
	var total time.Duration
	add := func(digits string, unit time.Duration) bool {
		n, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || n > uint64((time.Duration(math.MaxInt64)-total)/unit) {
			return false
		}
		total += time.Duration(n) * unit
		return true
	}
	if clock := needClockPattern.FindStringSubmatch(rest); clock != nil {
		if !add(clock[1], time.Hour) || !add(clock[2], time.Minute) || total == 0 {
			return 0, invalid
		}
		return total, nil
	}
	var previous time.Duration
	for rest != "" {
		part := needUnitPattern.FindStringSubmatch(rest)
		if part == nil {
			return 0, invalid
		}
		unit := time.Minute
		switch part[2][0] {
		case 'd':
			unit = 24 * time.Hour
		case 'h':
			unit = time.Hour
		}
		if previous != 0 && unit >= previous || !add(part[1], unit) {
			return 0, invalid
		}
		previous = unit
		tail := rest[len(part[0]):]
		if part[2] == "h" && needBareMinutes.MatchString(tail) {
			if !add(tail, time.Minute) {
				return 0, invalid
			}
			break
		}
		rest = strings.TrimSpace(tail)
		if rest != tail && strings.HasPrefix(rest, "and ") {
			rest = strings.TrimSpace(rest[len("and "):])
		}
	}
	if total <= 0 {
		return 0, invalid
	}
	return total, nil
}

type needHintController interface {
	SetDemandHint(context.Context, float64, time.Duration) (*quota.DemandHint, error)
	ClearDemandHint(context.Context) error
}

func runNeed(ctx context.Context, cmd NeedCmd, jsonOutput bool) error {
	if cmd.Load == "clear" {
		if len(cmd.Duration) != 0 {
			return errors.New("need clear takes no duration")
		}
		deps, err := needLocalDependencies()
		if err != nil {
			return err
		}
		if deps.SharedHintError != nil {
			return deps.SharedHintError
		}
		var control needHintController = deps.App
		if deps.SharedHints != nil {
			control = deps.SharedHints
		} else if deps.SharedMode {
			return errors.New("shared workload hint authority unavailable")
		}
		if err := control.ClearDemandHint(ctx); err != nil {
			return err
		}
		if jsonOutput {
			return encodeCodexResetJSON(deps.Out, map[string]any{"demand_hint": nil})
		}
		_, err = fmt.Fprintln(deps.Out, "Automatic Codex demand forecast resumed.")
		return err
	}
	multiple := 1.0
	if cmd.Load != "current" {
		match := needMultiplePattern.FindStringSubmatch(cmd.Load)
		if match == nil {
			return errors.New("expected current, a positive multiple such as 2x, or clear")
		}
		var err error
		multiple, err = strconv.ParseFloat(match[1], 64)
		if err != nil || multiple <= 0 {
			return errors.New("workload multiplier must be positive and finite")
		}
	}
	duration, err := needDuration(strings.Join(cmd.Duration, " "))
	if err != nil {
		return err
	}
	deps, err := needLocalDependencies()
	if err != nil {
		return err
	}
	if deps.SharedHintError != nil {
		return deps.SharedHintError
	}
	if deps.SharedHints != nil {
		return writeNeedHint(ctx, deps, deps.SharedHints, multiple, duration, jsonOutput)
	}
	if deps.SharedMode {
		return errors.New("shared workload hint authority unavailable")
	}
	return withCodexResetsDependencies(ctx, func(deps codexResetsDependencies) error {
		return writeNeedHint(ctx, deps, deps.App, multiple, duration, jsonOutput)
	})
}

func writeNeedHint(ctx context.Context, deps codexResetsDependencies, control needHintController, multiple float64, duration time.Duration, jsonOutput bool) error {
	hint, err := control.SetDemandHint(ctx, multiple, duration)
	if err != nil {
		return err
	}
	if jsonOutput {
		return encodeCodexResetJSON(deps.Out, map[string]any{"demand_hint": hint.Public()})
	}
	_, err = fmt.Fprintf(deps.Out, "Expect %gx recent Codex demand for %s, until %s (reference %.3g weighted weekly points/hour).\n", hint.Multiplier, duration, hint.Until.Local().Format(time.RFC3339), hint.ReferenceRate*time.Hour.Seconds())
	return err
}
