package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/rpc"

	"github.com/jacobcxdev/cq/internal/auth"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
)

// A rejected login needs attention even when the scheduled job and service
// upgrade ran correctly. Keep manual refresh nonzero in this case too.
const (
	refreshAccountExit   = 42
	refreshAccountResult = "account_rejected"
)

var errCodexAccountRejected = fmt.Errorf("%w: account rejected", codexprov.ErrRefreshUnavailable)

func isCodexAccountRejection(err error) bool {
	// net/rpc preserves only the server's error text. Accept exact token
	// endpoint responses, never arbitrary HTTP errors or a joined failure.
	switch err.(type) {
	case *auth.CodexTokenHTTPError, rpc.ServerError:
		for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
			if err.Error() == (&auth.CodexTokenHTTPError{StatusCode: status}).Error() {
				return true
			}
		}
	}
	return false
}

func refreshExitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case err == errCodexAccountRejected:
		return refreshAccountExit
	}
	// A simultaneous service, storage, or other provider failure must
	// still fail the upgrade even when a rejected login is also present.
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		failures := joined.Unwrap()
		if len(failures) == 0 {
			return 1
		}
		for _, failure := range failures {
			if refreshExitCode(failure) != refreshAccountExit {
				return 1
			}
		}
		return refreshAccountExit
	}
	if cause := errors.Unwrap(err); cause != nil {
		return refreshExitCode(cause)
	}
	return 1
}

func (status *componentStatus) recordRefreshExit(exit int) {
	status.Healthy = exit == 0 || exit == refreshAccountExit
	switch exit {
	case 0:
		status.LastResult = "success"
	case refreshAccountExit:
		status.LastResult = refreshAccountResult
	default:
		status.LastResult = "failed"
	}
}
