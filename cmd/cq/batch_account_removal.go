package main

import (
	"errors"
	"fmt"
)

func removeAccountBatch(references []string, remove func(string) error) (int, error) {
	if len(references) == 1 {
		if err := remove(references[0]); err != nil {
			return 0, err
		}
		return 1, nil
	}
	removed := 0
	var failures []error
	for i, reference := range references {
		if err := remove(reference); err != nil {
			failures = append(failures, fmt.Errorf("account argument %d: %w", i+1, err))
			continue
		}
		removed++
	}
	if len(failures) > 0 {
		return removed, fmt.Errorf("removed %d of %d accounts: %w", removed, len(references), errors.Join(failures...))
	}
	return removed, nil
}
