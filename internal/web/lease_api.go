package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gpuardian/internal/history"
	"gpuardian/internal/model"
)

const (
	leaseMinTTLSeconds   = 60
	leaseMaxTTLSeconds   = 3600
	maxLeaseWorkloads    = 4
	maxLeasePurposeBytes = 4096
	maxLeaseRefURLBytes  = 2048
	maxLeaseKeyChars     = 128
	maxLeaseModelBytes   = 256
	maxContainerBytes    = 253
	defaultLeasePageSize = 100
	maxLeasePageSize     = 500
	leaseRequestsPerMin  = 600
	leaseRatePeriod      = time.Minute
)

var (
	leaseKeyPattern      = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
	containerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	podmanOwnerPattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)
)

// leaseAccount is the service account behind a lease API call.
type leaseAccount struct {
	Name         string
	AllowedNodes []string
	Quota        int
}

type leaseRoute int

const (
	routeNone leaseRoute = iota
	routeCreate
	routeList
	routeGet
	routeEnd
	routeRenew
	routeAddWorkload
)

// routeLease maps a method and path to a route and the scope it needs. The
// second result is false for a path no lease route has, and the third is true
// when the path exists under another method.
func routeLease(method, path string) (route leaseRoute, id, scope string, pathKnown bool) {
	rest := strings.Trim(strings.TrimPrefix(path, "/api/leases"), "/")
	parts := strings.Split(rest, "/")
	pick := func(byMethod map[string]leaseRoute, scopes map[string]string) {
		pathKnown = true
		if r, ok := byMethod[method]; ok {
			route, scope = r, scopes[method]
		}
	}
	switch {
	case rest == "":
		pick(map[string]leaseRoute{http.MethodPost: routeCreate, http.MethodGet: routeList},
			map[string]string{http.MethodPost: accessTokenScopeLeasesWrite, http.MethodGet: accessTokenScopeLeasesRead})
	case len(parts) == 1:
		id = parts[0]
		pick(map[string]leaseRoute{http.MethodGet: routeGet, http.MethodDelete: routeEnd},
			map[string]string{http.MethodGet: accessTokenScopeLeasesRead, http.MethodDelete: accessTokenScopeLeasesWrite})
	case len(parts) == 2 && parts[1] == "renew":
		id = parts[0]
		pick(map[string]leaseRoute{http.MethodPost: routeRenew}, map[string]string{http.MethodPost: accessTokenScopeLeasesWrite})
	case len(parts) == 2 && parts[1] == "workloads":
		id = parts[0]
		pick(map[string]leaseRoute{http.MethodPost: routeAddWorkload}, map[string]string{http.MethodPost: accessTokenScopeLeasesWrite})
	}
	return route, id, scope, pathKnown
}

func (s *Server) handleLeases(w http.ResponseWriter, r *http.Request) {
	route, id, scope, known := routeLease(r.Method, r.URL.Path)
	if !known {
		newLeaseError(http.StatusNotFound, "not_found", "not found", nil).write(w)
		return
	}
	if route == routeNone {
		newLeaseError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil).write(w)
		return
	}
	account, release, apiErr := s.authenticateLeaseCall(r, scope)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	defer release()
	if s.History == nil {
		errInternal("lease store is unavailable").write(w)
		return
	}
	switch route {
	case routeCreate:
		s.createLease(w, r, account)
	case routeList:
		s.listLeases(w, r, account)
	case routeGet:
		s.getLease(w, r, account, id)
	case routeEnd:
		s.endLease(w, r, account, id)
	case routeRenew:
		s.renewLease(w, r, account, id)
	case routeAddWorkload:
		s.addLeaseWorkload(w, r, account, id)
	}
}

// authenticateLeaseCall accepts only a service account's access token with the
// scope. A browser session never counts, and neither does a user's token.
func (s *Server) authenticateLeaseCall(r *http.Request, scope string) (leaseAccount, func(), *leaseAPIError) {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return leaseAccount{}, nil, errUnauthenticated()
	}
	token, ok := s.Users.AuthenticateAccessToken(fields[1])
	if !ok {
		return leaseAccount{}, nil, errUnauthenticated()
	}
	if token.Role != RoleService {
		return leaseAccount{}, nil, errForbidden("only service accounts can use the lease API")
	}
	if token.Suspended {
		return leaseAccount{}, nil, errForbidden("the service account is disabled")
	}
	if !slices.Contains(token.Scopes, scope) {
		return leaseAccount{}, nil, errForbidden("the access token is missing the " + scope + " scope")
	}
	if allowed, retry := s.leaseLimiter.allow(token.User, s.nowTime()); !allowed {
		return leaseAccount{}, nil, errRateLimited(retry)
	}
	release, ok := s.acquireAuthenticatedRequest(sessionInfo{User: token.User, Role: token.Role})
	if !ok {
		return leaseAccount{}, nil, errRateLimited(time.Second)
	}
	record, found, err := s.Users.Get(token.User)
	if err != nil || !found || record.Role != RoleService {
		release()
		return leaseAccount{}, nil, errUnauthenticated()
	}
	return leaseAccount{Name: record.Username, AllowedNodes: record.AllowedNodes, Quota: record.GPUQuota}, release, nil
}

// leaseRateLimiter allows a fixed number of calls per account per period.
type leaseRateLimiter struct {
	mu      sync.Mutex
	limit   int
	period  time.Duration
	windows map[string]*leaseRateWindow
}

type leaseRateWindow struct {
	count   int
	resetAt time.Time
}

func newLeaseRateLimiter(limit int, period time.Duration) *leaseRateLimiter {
	return &leaseRateLimiter{limit: limit, period: period, windows: make(map[string]*leaseRateWindow)}
}

func (l *leaseRateLimiter) allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.windows) > 1024 {
		for k, window := range l.windows {
			if !now.Before(window.resetAt) {
				delete(l.windows, k)
			}
		}
	}
	window := l.windows[key]
	if window == nil || !now.Before(window.resetAt) {
		window = &leaseRateWindow{resetAt: now.Add(l.period)}
		l.windows[key] = window
	}
	if window.count >= l.limit {
		return false, window.resetAt.Sub(now)
	}
	window.count++
	return true, 0
}

// decodeLeaseBody reads one strict JSON object. Unknown fields and wrong types
// become invalid_request, naming the field when the decoder knows it.
func decodeLeaseBody(r *http.Request, dst any) *leaseAPIError {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(dst)
	if err == nil {
		if extra := decoder.Decode(&struct{}{}); !errors.Is(extra, io.EOF) {
			return errInvalidRequest("", "the request body must hold one JSON object")
		}
		return nil
	}
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, io.EOF):
		return errInvalidRequest("", "the request body is required")
	case errors.As(err, &typeErr):
		return errInvalidRequest(typeErr.Field, "field %s must be a %s", typeErr.Field, typeErr.Type)
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		field := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		return errInvalidRequest(field, "unknown field %s", field)
	default:
		return errInvalidRequest("", "the request body is not valid JSON: %v", err)
	}
}

type createLeaseWorkload struct {
	Runtime   string `json:"runtime"`
	Container string `json:"container"`
}

type createLeaseRequest struct {
	Node           string                `json:"node"`
	GPUCount       int                   `json:"gpu_count"`
	GPUModel       string                `json:"gpu_model,omitempty"`
	TTLSeconds     int                   `json:"ttl_seconds"`
	Purpose        string                `json:"purpose"`
	RefURL         string                `json:"ref_url,omitempty"`
	IdempotencyKey string                `json:"idempotency_key"`
	Workloads      []createLeaseWorkload `json:"workloads,omitempty"`
}

type renewLeaseRequest struct {
	TTLSeconds int `json:"ttl_seconds"`
}

type addWorkloadRequest struct {
	Runtime   string `json:"runtime"`
	Container string `json:"container"`
	Owner     string `json:"owner,omitempty"`
}

func validateTTL(ttl int) *leaseAPIError {
	if ttl < leaseMinTTLSeconds || ttl > leaseMaxTTLSeconds {
		return errInvalidRequest("ttl_seconds", "ttl_seconds must be between %d and %d", leaseMinTTLSeconds, leaseMaxTTLSeconds)
	}
	return nil
}

func validateRuntime(field, runtime string) *leaseAPIError {
	if runtime != "docker" && runtime != "podman" {
		return errInvalidRequest(field, "%s must be docker or podman", field)
	}
	return nil
}

func validateContainer(field, container string) *leaseAPIError {
	if container == "" || len(container) > maxContainerBytes || !containerNamePattern.MatchString(container) {
		return errInvalidRequest(field, "%s must be a container name or ID of letters, digits, '_', '.' and '-'", field)
	}
	return nil
}

func validateCreateLease(req createLeaseRequest) *leaseAPIError {
	if strings.TrimSpace(req.Node) == "" {
		return errInvalidRequest("node", "node is required")
	}
	if req.GPUCount < 1 {
		return errInvalidRequest("gpu_count", "gpu_count must be at least 1")
	}
	if len(req.GPUModel) > maxLeaseModelBytes {
		return errInvalidRequest("gpu_model", "gpu_model must be at most %d bytes", maxLeaseModelBytes)
	}
	if err := validateTTL(req.TTLSeconds); err != nil {
		return err
	}
	if req.Purpose == "" || len(req.Purpose) > maxLeasePurposeBytes || !utf8.ValidString(req.Purpose) {
		return errInvalidRequest("purpose", "purpose must be 1 to %d bytes of UTF-8", maxLeasePurposeBytes)
	}
	if req.RefURL != "" {
		if err := validateRefURL(req.RefURL); err != nil {
			return err
		}
	}
	if req.IdempotencyKey == "" || len(req.IdempotencyKey) > maxLeaseKeyChars || !leaseKeyPattern.MatchString(req.IdempotencyKey) {
		return errInvalidRequest("idempotency_key", "idempotency_key must be 1 to %d characters from A-Z a-z 0-9 . _ : -", maxLeaseKeyChars)
	}
	if len(req.Workloads) > maxLeaseWorkloads {
		return errInvalidRequest("workloads", "workloads can hold at most %d items", maxLeaseWorkloads)
	}
	for i, workload := range req.Workloads {
		if err := validateRuntime(fmt.Sprintf("workloads[%d].runtime", i), workload.Runtime); err != nil {
			return err
		}
		if err := validateContainer(fmt.Sprintf("workloads[%d].container", i), workload.Container); err != nil {
			return err
		}
	}
	return nil
}

func validateRefURL(ref string) *leaseAPIError {
	parsed, err := url.Parse(ref)
	if len(ref) > maxLeaseRefURLBytes || err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return errInvalidRequest("ref_url", "ref_url must be an absolute https URL of at most %d bytes", maxLeaseRefURLBytes)
	}
	return nil
}

func validateAddWorkload(req addWorkloadRequest) *leaseAPIError {
	if err := validateRuntime("runtime", req.Runtime); err != nil {
		return err
	}
	if err := validateContainer("container", req.Container); err != nil {
		return err
	}
	if req.Owner != "" {
		if req.Runtime != "podman" {
			return errInvalidRequest("owner", "owner applies to rootless podman only")
		}
		if !podmanOwnerPattern.MatchString(req.Owner) {
			return errInvalidRequest("owner", "owner must be a Linux user name")
		}
	}
	return nil
}

// leaseRequestHash is the canonical hash of a create body, workloads included,
// so a replay compares every field except the idempotency key itself.
func leaseRequestHash(req createLeaseRequest) string {
	canonical := req
	canonical.IdempotencyKey = ""
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// apiTime renders as RFC 3339 in UTC at second resolution, rounded down so a
// caller never sees an expiry later than the real one.
type apiTime time.Time

func (t apiTime) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Time(t).UTC().Truncate(time.Second).Format(time.RFC3339))
}

func apiTimePtr(t *time.Time) *apiTime {
	if t == nil || t.IsZero() {
		return nil
	}
	v := apiTime(*t)
	return &v
}

// leaseView is the lease object of the contract. Absent optional values are null.
type leaseView struct {
	LeaseID           string              `json:"lease_id"`
	Node              string              `json:"node"`
	NodeName          string              `json:"node_name"`
	State             string              `json:"state"`
	IdempotencyKey    string              `json:"idempotency_key"`
	GPUCount          int                 `json:"gpu_count"`
	GPUModel          *string             `json:"gpu_model"`
	GPUs              []model.LeaseGPU    `json:"gpus"`
	Workloads         []leaseWorkloadView `json:"workloads"`
	Purpose           string              `json:"purpose"`
	RefURL            *string             `json:"ref_url"`
	CreatedAt         apiTime             `json:"created_at"`
	ExpiresAt         *apiTime            `json:"expires_at"`
	NextReservationAt *apiTime            `json:"next_reservation_at"`
	EndedAt           *apiTime            `json:"ended_at"`
	EndReason         *string             `json:"end_reason"`
}

type leaseWorkloadView struct {
	WorkloadID  string  `json:"workload_id"`
	Runtime     string  `json:"runtime"`
	Container   string  `json:"container"`
	ContainerID *string `json:"container_id"`
	Owner       *string `json:"owner"`
	CreatedAt   apiTime `json:"created_at"`
}

func nullable(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func (s *Server) leaseView(row history.LeaseRow, nodeName string) leaseView {
	view := leaseView{
		LeaseID: row.ID, Node: row.Node, NodeName: nodeName, State: string(row.State), IdempotencyKey: row.IdempotencyKey,
		GPUCount: row.GPUCount, GPUModel: nullable(row.GPUModel), GPUs: append([]model.LeaseGPU{}, row.GPUs...),
		Workloads: make([]leaseWorkloadView, 0, len(row.Workloads)), Purpose: row.Purpose, RefURL: nullable(row.RefURL),
		CreatedAt: apiTime(row.CreatedAt), ExpiresAt: apiTimePtr(row.ExpiresAt), NextReservationAt: apiTimePtr(row.NextReservationAt),
		EndedAt: apiTimePtr(row.EndedAt), EndReason: nullable(row.EndReason),
	}
	for _, workload := range row.Workloads {
		view.Workloads = append(view.Workloads, workloadView(workload.WorkloadID, workload.Runtime, workload.Container,
			workload.ContainerID, workload.Owner, workload.CreatedAt))
	}
	return view
}

func workloadView(id, runtime, container string, containerID, owner *string, createdAt time.Time) leaseWorkloadView {
	return leaseWorkloadView{WorkloadID: id, Runtime: runtime, Container: container, ContainerID: containerID, Owner: owner, CreatedAt: apiTime(createdAt)}
}

func (s *Server) nodeNameFor(id string) string {
	if record, found, err := s.Registry.Get(id); err == nil && found {
		return record.Name
	}
	return ""
}

func (s *Server) getLease(w http.ResponseWriter, r *http.Request, account leaseAccount, id string) {
	row, found, err := s.History.Lease(r.Context(), account.Name, id)
	if err != nil {
		errInternal(err.Error()).write(w)
		return
	}
	if !found {
		errLeaseNotFound().write(w)
		return
	}
	writeJSON(w, http.StatusOK, s.leaseView(row, s.nodeNameFor(row.Node)))
}

func (s *Server) listLeases(w http.ResponseWriter, r *http.Request, account leaseAccount) {
	query := r.URL.Query()
	filter := history.LeaseFilter{Account: account.Name, Node: query.Get("node"), IdempotencyKey: query.Get("idempotency_key"), Limit: defaultLeasePageSize}
	states := query.Get("state")
	if states == "" {
		states = "pending,active"
	}
	for _, name := range strings.Split(states, ",") {
		state, ok := history.ParseLeaseState(strings.TrimSpace(name))
		if !ok {
			errInvalidRequest("state", "state must list pending, active, released, expired or revoked").write(w)
			return
		}
		if !slices.Contains(filter.States, state) {
			filter.States = append(filter.States, state)
		}
	}
	if raw := query.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > maxLeasePageSize {
			errInvalidRequest("limit", "limit must be between 1 and %d", maxLeasePageSize).write(w)
			return
		}
		filter.Limit = limit
	}
	if raw := query.Get("cursor"); raw != "" {
		cursor, ok := decodeLeaseCursor(raw)
		if !ok {
			errInvalidRequest("cursor", "cursor is not one this API returned").write(w)
			return
		}
		filter.After = &cursor
	}
	rows, err := s.History.ListLeases(r.Context(), filter)
	if err != nil {
		errInternal(err.Error()).write(w)
		return
	}
	var next *string
	if len(rows) > filter.Limit {
		rows = rows[:filter.Limit]
		cursor := encodeLeaseCursor(history.LeaseCursor{CreatedAt: rows[len(rows)-1].CreatedAt, ID: rows[len(rows)-1].ID})
		next = &cursor
	}
	names := make(map[string]string)
	if records, err := s.Registry.List(); err == nil {
		for _, record := range records {
			names[record.ID] = record.Name
		}
	}
	views := make([]leaseView, 0, len(rows))
	for _, row := range rows {
		views = append(views, s.leaseView(row, names[row.Node]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"leases": views, "next_cursor": next})
}

func encodeLeaseCursor(c history.LeaseCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAt.UnixMilli(), 10) + "|" + c.ID))
}

func decodeLeaseCursor(value string) (history.LeaseCursor, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return history.LeaseCursor{}, false
	}
	millis, id, ok := strings.Cut(string(raw), "|")
	ms, parseErr := strconv.ParseInt(millis, 10, 64)
	if !ok || parseErr != nil || id == "" {
		return history.LeaseCursor{}, false
	}
	return history.LeaseCursor{CreatedAt: time.UnixMilli(ms).UTC(), ID: id}, true
}

// accountLease loads a lease the account owns, or writes lease_not_found.
func (s *Server) accountLease(ctx context.Context, account leaseAccount, id string) (history.LeaseRow, *leaseAPIError) {
	row, found, err := s.History.Lease(ctx, account.Name, id)
	if err != nil {
		return history.LeaseRow{}, errInternal(err.Error())
	}
	if !found {
		return history.LeaseRow{}, errLeaseNotFound()
	}
	return row, nil
}
