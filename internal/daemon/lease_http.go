package daemon

import (
	"errors"
	"net/http"
	"strconv"

	"gpuardian/internal/protocol"
)

// handleNodeLeases serves POST /api/v1/leases (create) and GET /api/v1/leases
// (list). A create answers 201 for a new lease and 200 for a lease the daemon
// already knows by its lease_id.
func (s *Server) handleNodeLeases(w http.ResponseWriter, r *http.Request, _ string) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.listLeases(r.Context())
		if err != nil {
			writeLeaseError(w, err)
			return
		}
		writeHTTPJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var args protocol.LeaseCreateArgs
		if !decodeLeaseRequest(w, r, &args) {
			return
		}
		lease, created, err := s.createLease(r.Context(), args)
		if err != nil {
			writeLeaseError(w, err)
			return
		}
		writeHTTPJSON(w, createdStatus(created), lease)
	default:
		writeHTTPError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleNodeLeaseRenew(w http.ResponseWriter, r *http.Request, _ string) {
	var args protocol.LeaseRenewArgs
	if !decodeLeasePost(w, r, &args) {
		return
	}
	lease, err := s.renewLease(r.Context(), args)
	if err != nil {
		writeLeaseError(w, err)
		return
	}
	writeHTTPJSON(w, http.StatusOK, lease)
}

func (s *Server) handleNodeLeaseEnd(w http.ResponseWriter, r *http.Request, _ string) {
	var args protocol.LeaseEndArgs
	if !decodeLeasePost(w, r, &args) {
		return
	}
	lease, err := s.endLease(r.Context(), args)
	if err != nil {
		writeLeaseError(w, err)
		return
	}
	writeHTTPJSON(w, http.StatusOK, lease)
}

// handleNodeLeaseWorkloads answers 201 for a new workload and 200 for one the
// lease already has.
func (s *Server) handleNodeLeaseWorkloads(w http.ResponseWriter, r *http.Request, _ string) {
	var args protocol.LeaseAddWorkloadArgs
	if !decodeLeasePost(w, r, &args) {
		return
	}
	workload, created, err := s.addLeaseWorkload(r.Context(), args)
	if err != nil {
		writeLeaseError(w, err)
		return
	}
	writeHTTPJSON(w, createdStatus(created), workload)
}

func createdStatus(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

func decodeLeasePost(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Method != http.MethodPost {
		writeHTTPError(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	return decodeLeaseRequest(w, r, dst)
}

func decodeLeaseRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := decodeNodeJSON(r, dst); err != nil {
		writeLeaseError(w, leaseInvalid("%s", err))
		return false
	}
	return true
}

// writeLeaseError answers a failed lease request with a protocol.LeaseError
// body. A failure the contract does not name is a 500 with leaseCodeInternal.
func writeLeaseError(w http.ResponseWriter, err error) {
	var failure *leaseFailure
	if !errors.As(err, &failure) {
		writeHTTPJSON(w, http.StatusInternalServerError, protocol.LeaseError{Error: err.Error(), Code: leaseCodeInternal})
		return
	}
	if failure.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(failure.retryAfter))
	}
	writeHTTPJSON(w, failure.status, failure.body)
}
