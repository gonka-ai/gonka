package transport

import (
	"errors"
	"net/http"
	"strings"

	"devshard/host"
)

// IsReconcileGap reports a local or structured host response requiring an earlier journal prefix.
func IsReconcileGap(err error) bool {
	if errors.Is(err, host.ErrReconcileGap) {
		return true
	}
	if status, code, _, ok := ConnectApplicationStatus(err); ok {
		return status == http.StatusPreconditionFailed && strings.EqualFold(strings.TrimSpace(code), DevshardErrorReconcileGap)
	}
	var status *UpstreamStatusError
	return errors.As(err, &status) && status.StatusCode == http.StatusPreconditionFailed &&
		strings.EqualFold(strings.TrimSpace(status.DevshardError), DevshardErrorReconcileGap)
}
