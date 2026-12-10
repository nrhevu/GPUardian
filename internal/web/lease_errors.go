package web

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"
)

// leaseAPIError is the one error type of the lease API. It renders the
// contract's body, {"error": "...", "code": "...", ...extra fields}.
type leaseAPIError struct {
	Status     int
	Code       string
	Message    string
	Extra      map[string]any
	RetryAfter time.Duration
}

func (e *leaseAPIError) Error() string { return e.Code + ": " + e.Message }

func (e *leaseAPIError) body() map[string]any {
	body := map[string]any{"error": e.Message, "code": e.Code}
	for key, value := range e.Extra {
		body[key] = value
	}
	return body
}

func (e *leaseAPIError) write(w http.ResponseWriter) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int((e.RetryAfter+time.Second-1)/time.Second))))
	}
	writeJSON(w, e.Status, e.body())
}

func newLeaseError(status int, code, message string, extra map[string]any) *leaseAPIError {
	return &leaseAPIError{Status: status, Code: code, Message: message, Extra: extra}
}

func errInvalidRequest(field, format string, args ...any) *leaseAPIError {
	var extra map[string]any
	if field != "" {
		extra = map[string]any{"field": field}
	}
	return newLeaseError(http.StatusBadRequest, "invalid_request", fmt.Sprintf(format, args...), extra)
}

func errUnauthenticated() *leaseAPIError {
	return newLeaseError(http.StatusUnauthorized, "unauthenticated", "the access token is missing, unknown, expired, or revoked", nil)
}

func errForbidden(message string) *leaseAPIError {
	return newLeaseError(http.StatusForbidden, "forbidden", message, nil)
}

func errNodeNotAllowed(node string) *leaseAPIError {
	return newLeaseError(http.StatusForbidden, "node_not_allowed", "node "+node+" is not in the account's allowed nodes", nil)
}

func errLeaseNotFound() *leaseAPIError {
	return newLeaseError(http.StatusNotFound, "lease_not_found", "no lease with this ID", nil)
}

func errInsufficientGPUs(message string, requested, free int, nextFreeAt *time.Time) *leaseAPIError {
	var next any
	if nextFreeAt != nil {
		next = apiTime(*nextFreeAt)
	}
	return newLeaseError(http.StatusConflict, "insufficient_gpus", message,
		map[string]any{"requested": requested, "free": free, "next_free_at": next})
}

func errQuotaExceeded(quota, inUse, requested int) *leaseAPIError {
	return newLeaseError(http.StatusConflict, "quota_exceeded",
		fmt.Sprintf("%d GPUs requested with %d of %d already held", requested, inUse, quota),
		map[string]any{"quota": quota, "in_use": inUse})
}

func errLeasePending() *leaseAPIError {
	return newLeaseError(http.StatusConflict, "lease_pending", "the node has not confirmed the lease yet", nil)
}

func errWorkloadLimit(message string) *leaseAPIError {
	return newLeaseError(http.StatusConflict, "workload_limit", message, nil)
}

func errLeaseEnded(state, endReason string) *leaseAPIError {
	return newLeaseError(http.StatusGone, "lease_ended", "the lease is "+state,
		map[string]any{"state": state, "end_reason": endReason})
}

func errKeyReused(leaseID string) *leaseAPIError {
	return newLeaseError(http.StatusUnprocessableEntity, "idempotency_key_reused",
		"the idempotency key belongs to a lease created with a different request body", map[string]any{"lease_id": leaseID})
}

func errNodeUnsupported(name string) *leaseAPIError {
	return newLeaseError(http.StatusUnprocessableEntity, "node_unsupported", "the daemon on "+name+" does not support leases", nil)
}

func errContainerNotFound(message string) *leaseAPIError {
	return newLeaseError(http.StatusUnprocessableEntity, "container_not_found", message, nil)
}

func errRateLimited(retryAfter time.Duration) *leaseAPIError {
	e := newLeaseError(http.StatusTooManyRequests, "rate_limited", "too many requests; wait for the Retry-After seconds", nil)
	e.RetryAfter = max(retryAfter, time.Second)
	return e
}

func errNodeUnavailable(message string) *leaseAPIError {
	return newLeaseError(http.StatusServiceUnavailable, "node_unavailable", message, nil)
}

func errLookupBusy(message string, retryAfter time.Duration) *leaseAPIError {
	e := newLeaseError(http.StatusServiceUnavailable, "lookup_busy", message, nil)
	e.RetryAfter = max(retryAfter, time.Second)
	return e
}

// errInternal answers a failure inside the gateway, such as a store or
// registry error. The cause goes to the gateway's log: its text can name
// files and queries that are no business of the caller.
func errInternal(cause error) *leaseAPIError {
	log.Printf("lease API: %v", cause)
	return newLeaseError(http.StatusInternalServerError, "internal_error", "internal error", nil)
}
