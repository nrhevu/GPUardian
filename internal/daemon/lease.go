package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"gpuardian/internal/enforce"
	"gpuardian/internal/model"
	"gpuardian/internal/protocol"
	"gpuardian/internal/runtime"
	"gpuardian/internal/store"
	"gpuardian/internal/telemetry"
)

const (
	minLeaseTTLSeconds = 60
	maxLeaseTTLSeconds = 3600
	maxLeaseWorkloads  = 4
	// leaseLookupRetryAfter is the Retry-After, in seconds, of a lookup_busy
	// answer. The lookup it waits for is bounded by the Podman inspect timeout.
	leaseLookupRetryAfter = 1
	// leaseCodeInternal marks a lease request that failed inside the daemon,
	// for example because the GPU process list is unavailable. The wire
	// contract names no code for it.
	leaseCodeInternal = "internal_error"
)

var (
	leaseIDPattern = regexp.MustCompile(`^lse_[A-Za-z0-9_-]{1,96}$`)
	// leaseContainerName admits one Docker or Podman container name or ID. It
	// admits no wildcard, and no leading "-" that Podman would read as a flag.
	leaseContainerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$`)
)

// leaseFailure is a lease request refused for a reason the wire contract
// names. status is the HTTP status that protocol.LeaseError documents.
type leaseFailure struct {
	status     int
	retryAfter int
	body       protocol.LeaseError
}

func (f *leaseFailure) Error() string {
	return f.body.Error
}

func leaseInvalid(format string, args ...any) *leaseFailure {
	return &leaseFailure{status: http.StatusBadRequest, body: protocol.LeaseError{Error: fmt.Sprintf(format, args...), Code: protocol.LeaseCodeInvalidRequest}}
}

func leaseNotFound(id string) *leaseFailure {
	return &leaseFailure{status: http.StatusNotFound, body: protocol.LeaseError{Error: "lease " + id + " not found", Code: protocol.LeaseCodeLeaseNotFound}}
}

func leaseEnded(state store.LeaseState) *leaseFailure {
	return &leaseFailure{status: http.StatusGone, body: protocol.LeaseError{
		Error: fmt.Sprintf("lease %s has ended: %s", state.Record.ID, state.Record.End.Reason),
		Code:  protocol.LeaseCodeLeaseEnded, State: model.NodeLeaseEnded, EndReason: state.Record.End.Reason,
	}}
}

func validateLeaseID(id string) error {
	if !leaseIDPattern.MatchString(id) {
		return leaseInvalid("lease_id must be lse_ followed by 1 to 96 letters, digits, underscores, or hyphens")
	}
	return nil
}

func validateLeaseTTL(seconds int) error {
	if seconds < minLeaseTTLSeconds || seconds > maxLeaseTTLSeconds {
		return leaseInvalid("ttl_seconds must be between %d and %d", minLeaseTTLSeconds, maxLeaseTTLSeconds)
	}
	return nil
}

// validateLeaseWorkload checks one workload spec and returns it trimmed.
// ownerAllowed is false in a create request, which takes container names only.
func validateLeaseWorkload(spec protocol.LeaseWorkloadSpec, ownerAllowed bool) (protocol.LeaseWorkloadSpec, error) {
	spec.Runtime = strings.TrimSpace(spec.Runtime)
	spec.Container = strings.TrimSpace(spec.Container)
	spec.Owner = strings.TrimSpace(spec.Owner)
	if spec.Runtime != model.ModeDocker && spec.Runtime != model.ModePodman {
		return spec, leaseInvalid("workload runtime must be docker or podman")
	}
	if !leaseContainerName.MatchString(spec.Container) {
		return spec, leaseInvalid("workload container must be one container name or id, without wildcards")
	}
	if spec.Owner != "" {
		if !ownerAllowed {
			return spec, leaseInvalid("workload owner is not allowed when a lease is created; add a rootless podman container to the lease afterwards")
		}
		if spec.Runtime != model.ModePodman {
			return spec, leaseInvalid("workload owner is only for rootless podman")
		}
	}
	return spec, nil
}

// leaseWorkloadScope is where a lease workload runs, resolved from its spec.
// containerID is set only for rootless Podman, which is matched by the
// container's ID; the others are matched by the container's exact name.
type leaseWorkloadScope struct {
	spec        protocol.LeaseWorkloadSpec
	owner       podmanOwner
	containerID string
}

func (w leaseWorkloadScope) rootless() bool {
	return w.owner.uid != 0
}

func (w leaseWorkloadScope) sameAs(authorization model.Authorization) bool {
	if authorization.Mode != w.spec.Runtime || authorization.UID != w.owner.uid {
		return false
	}
	if w.rootless() {
		return authorization.ContainerID == w.containerID
	}
	return authorization.ContainerPattern == w.spec.Container
}

// authorization builds the lease-scoped authorization of the workload. RunName
// keeps the container as the caller named it.
func (w leaseWorkloadScope) authorization(lease store.LeaseRecord, now time.Time) model.Authorization {
	authorization := model.Authorization{
		ID:        store.NewAuthorizationID(),
		Mode:      w.spec.Runtime,
		TokenHash: store.LeaseTokenHash(lease.ID),
		TokenMode: model.TokenModeReserved,
		Holder:    lease.Holder,
		RunName:   w.spec.Container,
		UID:       w.owner.uid,
		GID:       w.owner.gid,
		LeaseID:   lease.ID,
		CreatedAt: now.UTC(),
		Active:    true,
	}
	if w.rootless() {
		authorization.Username = w.owner.name
		authorization.ContainerID = w.containerID
	} else {
		authorization.ContainerPattern = w.spec.Container
	}
	return authorization
}

// createLease takes GPUCount free GPUs for a new lease, or returns the lease
// that already has args.LeaseID. The bool reports whether a lease was created.
func (s *Server) createLease(ctx context.Context, args protocol.LeaseCreateArgs) (model.NodeLease, bool, error) {
	requested := time.Now()
	args.LeaseID = strings.TrimSpace(args.LeaseID)
	args.Holder = strings.TrimSpace(args.Holder)
	args.Purpose = strings.TrimSpace(args.Purpose)
	if err := validateLeaseID(args.LeaseID); err != nil {
		return model.NodeLease{}, false, err
	}
	if args.Holder == "" {
		return model.NodeLease{}, false, leaseInvalid("holder is required")
	}
	if err := validateRequestValue("holder", args.Holder); err != nil {
		return model.NodeLease{}, false, leaseInvalid("%s", err)
	}
	if err := validateRequestValue("purpose", args.Purpose); err != nil {
		return model.NodeLease{}, false, leaseInvalid("%s", err)
	}
	if err := validateRequestValue("gpu_model", args.GPUModel); err != nil {
		return model.NodeLease{}, false, leaseInvalid("%s", err)
	}
	if err := validateLeaseTTL(args.TTLSeconds); err != nil {
		return model.NodeLease{}, false, err
	}
	if args.GPUCount < 1 || args.GPUCount > maxGPUsPerRequest {
		return model.NodeLease{}, false, leaseInvalid("gpu_count must be between 1 and %d", maxGPUsPerRequest)
	}
	if len(args.Workloads) > maxLeaseWorkloads {
		return model.NodeLease{}, false, leaseInvalid("a lease takes at most %d workloads", maxLeaseWorkloads)
	}
	var workloads []leaseWorkloadScope
	for _, spec := range args.Workloads {
		spec, err := validateLeaseWorkload(spec, false)
		if err != nil {
			return model.NodeLease{}, false, err
		}
		duplicate := false
		for _, existing := range workloads {
			duplicate = duplicate || existing.spec == spec
		}
		if !duplicate {
			workloads = append(workloads, leaseWorkloadScope{spec: spec, owner: podmanOwner{name: "root"}})
		}
	}

	devices, _ := s.gpuDevices(ctx)
	gpus := s.leaseGPUIndexes(devices)
	if len(gpus) > 0 && args.GPUCount > len(gpus) {
		return model.NodeLease{}, false, leaseInvalid("gpu_count must be at most the %d GPUs of this node", len(gpus))
	}
	metrics, _ := s.metricsForRead(ctx)
	// Like a reservation, the busy check needs a GPU sample taken after this
	// request arrived, and it is taken before enforceMu so a slow SMI exec
	// never blocks enforcement.
	sample := s.sampleProcessesSince(ctx, requested)

	s.enforceMu.Lock()
	defer s.enforceMu.Unlock()
	now := time.Now()
	s.settleLeasesLocked(now)
	if existing, found, err := s.Store.LeaseState(args.LeaseID); err != nil {
		return model.NodeLease{}, false, err
	} else if found {
		return nodeLeaseView(existing, devices), false, nil
	}
	if sample.err != nil {
		return model.NodeLease{}, false, fmt.Errorf("GPU process list: %w", sample.err)
	}
	state, err := s.Store.EnforcementSnapshot()
	if err != nil {
		return model.NodeLease{}, false, err
	}
	expiresAt := now.Add(time.Duration(args.TTLSeconds) * time.Second)
	candidates, err := s.leaseCandidates(ctx, state, gpus, devices, metrics, sample.rows, args.GPUModel, now, expiresAt)
	if err != nil {
		return model.NodeLease{}, false, err
	}
	picked := pickLeaseGPUs(candidates, args.GPUCount)
	if picked == nil {
		return model.NodeLease{}, false, insufficientLeaseGPUs(state, candidates, args.GPUCount, now, expiresAt)
	}

	record := store.LeaseRecord{ID: args.LeaseID, GroupID: store.NewGroupID(), Holder: args.Holder, CreatedAt: now.UTC()}
	reservations := make([]model.Reservation, 0, len(picked))
	for _, gpu := range picked {
		reservations = append(reservations, model.Reservation{
			ID: store.NewReservationID(), GroupID: record.GroupID, LeaseID: record.ID, GPU: gpu,
			TokenHash: store.LeaseTokenHash(record.ID), Holder: record.Holder, Purpose: args.Purpose,
			CreatedAt: now.UTC(), StartsAt: now.UTC(), ExpiresAt: expiresAt.UTC(), Active: true,
		})
	}
	authorizations := make([]model.Authorization, 0, len(workloads))
	for _, workload := range workloads {
		authorizations = append(authorizations, workload.authorization(record, now))
	}
	if err := s.Store.CreateLease(record, reservations, authorizations); err != nil {
		return model.NodeLease{}, false, err
	}
	s.emitReservation(model.Token{}, reservations)
	for _, authorization := range authorizations {
		s.emitAuthorization("", authorization)
	}
	_ = s.Store.AppendAudit(model.AuditEvent{
		Time: now.UTC(), Kind: "lease_created", LeaseID: record.ID, User: record.Holder,
		Message: fmt.Sprintf("gpu lease created on gpus %v until %s", picked, expiresAt.UTC().Format(time.RFC3339)),
	})
	created, _, err := s.Store.LeaseState(record.ID)
	if err != nil {
		return model.NodeLease{}, false, err
	}
	return nodeLeaseView(created, devices), true, nil
}

// leaseGPUIndexes lists the GPUs a lease may pick from: the configured
// inventory, or every GPU the vendor tool lists when none is configured.
func (s *Server) leaseGPUIndexes(devices map[int]gpuDevice) []int {
	var gpus []int
	if s.Cfg.GPUCount > 0 {
		for gpu := 0; gpu < s.Cfg.GPUCount; gpu++ {
			gpus = append(gpus, gpu)
		}
		return gpus
	}
	for gpu := range devices {
		gpus = append(gpus, gpu)
	}
	sort.Ints(gpus)
	return gpus
}

// leaseCandidates applies the free rule of the lease contract to the GPUs of
// the requested model. A GPU is free when no reservation or legacy lease
// overlaps the window, no soft claim covers it, no process holds memory on it
// other than a bypassed one, and its latest metric sample has a live memory or
// utilization reading.
func (s *Server) leaseCandidates(ctx context.Context, state model.State, gpus []int, devices map[int]gpuDevice, metrics []model.GPUMetric, processes []model.GPUProcess, gpuModel string, startsAt, expiresAt time.Time) ([]leaseCandidate, error) {
	held := make(map[int]bool)
	for _, reservation := range state.Reservations {
		if model.ReservationOverlaps(reservation, startsAt, expiresAt) {
			held[reservation.GPU] = true
		}
	}
	for _, lease := range state.Leases {
		if lease.Active && startsAt.Before(lease.ExpiresAt) {
			held[lease.GPU] = true
		}
	}
	for _, claim := range state.SoftClaims {
		held[claim.GPU] = true
	}
	live := make(map[int]bool, len(metrics))
	for _, metric := range metrics {
		live[metric.GPU] = metric.MemoryUsedBytes != nil || metric.UtilizationPct != nil
	}
	authorizer := s.authorizer()
	candidates := make([]leaseCandidate, 0, len(gpus))
	for _, gpu := range gpus {
		device := devices[gpu]
		if gpuModel != "" && device.Model != gpuModel {
			continue
		}
		candidate := leaseCandidate{gpu: gpu, numa: device.NUMANode}
		if !held[gpu] && live[gpu] {
			busy, err := authorizer.BusyProcessesForGPU(ctx, state, processes, gpu)
			if err != nil {
				return nil, err
			}
			candidate.free = len(busy) == 0
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// insufficientLeaseGPUs builds the insufficient_gpus answer. next_free_at is
// the earliest end among the reservations that hold a candidate GPU during the
// window, or nil when no such GPU is held by a reservation.
func insufficientLeaseGPUs(state model.State, candidates []leaseCandidate, requested int, startsAt, expiresAt time.Time) *leaseFailure {
	free := 0
	held := make(map[int]bool)
	for _, candidate := range candidates {
		if candidate.free {
			free++
		} else {
			held[candidate.gpu] = true
		}
	}
	var nextFreeAt *time.Time
	for _, reservation := range state.Reservations {
		if !held[reservation.GPU] || !model.ReservationOverlaps(reservation, startsAt, expiresAt) {
			continue
		}
		if nextFreeAt == nil || reservation.ExpiresAt.Before(*nextFreeAt) {
			at := reservation.ExpiresAt.UTC()
			nextFreeAt = &at
		}
	}
	return &leaseFailure{status: http.StatusConflict, body: protocol.LeaseError{
		Error: fmt.Sprintf("only %d of %d requested GPUs are free", free, requested),
		Code:  protocol.LeaseCodeInsufficientGPUs, Requested: requested, Free: free, NextFreeAt: nextFreeAt,
	}}
}

// renewLease moves the lease's expiry to now + ttl, capped at the next
// reservation on any of its GPUs. It never shortens the lease.
func (s *Server) renewLease(ctx context.Context, args protocol.LeaseRenewArgs) (model.NodeLease, error) {
	args.LeaseID = strings.TrimSpace(args.LeaseID)
	if err := validateLeaseID(args.LeaseID); err != nil {
		return model.NodeLease{}, err
	}
	if err := validateLeaseTTL(args.TTLSeconds); err != nil {
		return model.NodeLease{}, err
	}
	devices, _ := s.gpuDevices(ctx)
	s.enforceMu.Lock()
	defer s.enforceMu.Unlock()
	now := time.Now()
	state, err := s.activeLeaseLocked(args.LeaseID, now)
	if err != nil {
		return model.NodeLease{}, err
	}
	expiresAt := now.Add(time.Duration(args.TTLSeconds) * time.Second)
	if state.NextReservationAt != nil && state.NextReservationAt.Before(expiresAt) {
		expiresAt = *state.NextReservationAt
	}
	if expiresAt.After(state.ExpiresAt()) {
		if err := s.Store.RenewLease(args.LeaseID, expiresAt); err != nil {
			return model.NodeLease{}, err
		}
		if state, _, err = s.Store.LeaseState(args.LeaseID); err != nil {
			return model.NodeLease{}, err
		}
		s.emitReservation(model.Token{}, state.Reservations)
	}
	return nodeLeaseView(state, devices), nil
}

// endLease ends a lease as released or revoked. A lease that already ended is
// returned as it is.
func (s *Server) endLease(ctx context.Context, args protocol.LeaseEndArgs) (model.NodeLease, error) {
	args.LeaseID = strings.TrimSpace(args.LeaseID)
	if err := validateLeaseID(args.LeaseID); err != nil {
		return model.NodeLease{}, err
	}
	if args.Reason != model.LeaseEndReleased && args.Reason != model.LeaseEndRevoked {
		return model.NodeLease{}, leaseInvalid("reason must be %s or %s", model.LeaseEndReleased, model.LeaseEndRevoked)
	}
	devices, _ := s.gpuDevices(ctx)
	s.enforceMu.Lock()
	defer s.enforceMu.Unlock()
	now := time.Now()
	s.settleLeasesLocked(now)
	if err := s.endLeaseLocked(args.LeaseID, args.Reason, now); errors.Is(err, store.ErrLeaseNotFound) {
		return model.NodeLease{}, leaseNotFound(args.LeaseID)
	} else if err != nil {
		return model.NodeLease{}, err
	}
	state, _, err := s.Store.LeaseState(args.LeaseID)
	if err != nil {
		return model.NodeLease{}, err
	}
	return nodeLeaseView(state, devices), nil
}

// addLeaseWorkload authorizes one more container on an active lease, or
// returns the workload the lease already has for it. The bool reports whether
// a workload was added.
func (s *Server) addLeaseWorkload(ctx context.Context, args protocol.LeaseAddWorkloadArgs) (model.LeaseWorkload, bool, error) {
	args.LeaseID = strings.TrimSpace(args.LeaseID)
	if err := validateLeaseID(args.LeaseID); err != nil {
		return model.LeaseWorkload{}, false, err
	}
	spec, err := validateLeaseWorkload(args.LeaseWorkloadSpec, true)
	if err != nil {
		return model.LeaseWorkload{}, false, err
	}
	workload := leaseWorkloadScope{spec: spec, owner: podmanOwner{name: "root"}}
	if spec.Owner != "" {
		// The node API is root-key authenticated, so it may name any owner,
		// as root may with `gpuardian allow podman --owner`.
		if workload.owner, err = resolvePodmanOwner(spec.Owner, peer{}); err != nil {
			return model.LeaseWorkload{}, false, leaseInvalid("workload owner: %s", err)
		}
	}
	if workload.rootless() {
		// Check the lease first, so a request for an unknown lease never runs
		// the owner's Podman.
		s.enforceMu.Lock()
		_, err := s.activeLeaseLocked(args.LeaseID, time.Now())
		s.enforceMu.Unlock()
		if err != nil {
			return model.LeaseWorkload{}, false, err
		}
		if workload.containerID, err = s.resolveRootlessLeaseContainer(ctx, workload); err != nil {
			return model.LeaseWorkload{}, false, err
		}
	}

	s.enforceMu.Lock()
	defer s.enforceMu.Unlock()
	now := time.Now()
	state, err := s.activeLeaseLocked(args.LeaseID, now)
	if err != nil {
		return model.LeaseWorkload{}, false, err
	}
	for _, existing := range state.Workloads {
		if workload.sameAs(existing) {
			return store.LeaseWorkloadView(existing), false, nil
		}
	}
	if len(state.Workloads) >= maxLeaseWorkloads {
		return model.LeaseWorkload{}, false, &leaseFailure{status: http.StatusConflict, body: protocol.LeaseError{
			Error: fmt.Sprintf("lease %s already has %d workloads", args.LeaseID, maxLeaseWorkloads), Code: protocol.LeaseCodeWorkloadLimit,
		}}
	}
	authorization := workload.authorization(state.Record, now)
	if err := s.Store.AddLeaseWorkload(authorization); err != nil {
		return model.LeaseWorkload{}, false, err
	}
	s.emitAuthorization("", authorization)
	return store.LeaseWorkloadView(authorization), true, nil
}

// resolveRootlessLeaseContainer asks the owner's Podman for the full ID of the
// container. It runs outside enforceMu, one lookup per owner at a time,
// because the owner decides how long its Podman takes to answer.
func (s *Server) resolveRootlessLeaseContainer(ctx context.Context, workload leaseWorkloadScope) (string, error) {
	inspector, ok := s.Runtime.(runtime.PodmanInspector)
	if !ok {
		return "", errors.New("podman resolver is unavailable")
	}
	release, err := s.acquirePodmanLookup(workload.owner.uid)
	if err != nil {
		return "", &leaseFailure{status: http.StatusServiceUnavailable, retryAfter: leaseLookupRetryAfter, body: protocol.LeaseError{
			Error: err.Error(), Code: protocol.LeaseCodeLookupBusy,
		}}
	}
	defer release()
	container, err := inspector.InspectPodmanContainer(ctx, workload.owner.uid, workload.spec.Container)
	var noSession *runtime.NoUserSessionError
	if errors.As(err, &noSession) {
		return "", &leaseFailure{status: http.StatusUnprocessableEntity, body: protocol.LeaseError{
			Error: err.Error(), Code: protocol.LeaseCodeContainerNotFound,
		}}
	}
	if errors.Is(err, runtime.ErrNotFound) {
		return "", &leaseFailure{status: http.StatusUnprocessableEntity, body: protocol.LeaseError{
			Error: fmt.Sprintf("podman container %q not found for %s; create it before adding it to the lease", workload.spec.Container, workload.owner.name),
			Code:  protocol.LeaseCodeContainerNotFound,
		}}
	}
	if err != nil {
		return "", fmt.Errorf("resolve podman container: %w", err)
	}
	return container.ID, nil
}

// listLeases returns every active lease and every lease that ended within
// store.LeaseRetention, newest first.
func (s *Server) listLeases(ctx context.Context) (model.NodeLeaseList, error) {
	devices, _ := s.gpuDevices(ctx)
	s.enforceMu.Lock()
	defer s.enforceMu.Unlock()
	s.settleLeasesLocked(time.Now())
	states, err := s.Store.LeaseStates()
	if err != nil {
		return model.NodeLeaseList{}, err
	}
	list := model.NodeLeaseList{Leases: make([]model.NodeLease, 0, len(states))}
	for _, state := range states {
		list.Leases = append(list.Leases, nodeLeaseView(state, devices))
	}
	sort.SliceStable(list.Leases, func(i, j int) bool { return list.Leases[i].CreatedAt.After(list.Leases[j].CreatedAt) })
	return list, nil
}

// activeLeaseLocked returns the lease if it is active at now. It answers
// lease_not_found or lease_ended otherwise. Callers hold enforceMu.
func (s *Server) activeLeaseLocked(id string, now time.Time) (store.LeaseState, error) {
	s.settleLeasesLocked(now)
	state, found, err := s.Store.LeaseState(id)
	if err != nil {
		return store.LeaseState{}, err
	}
	if !found {
		return store.LeaseState{}, leaseNotFound(id)
	}
	if !state.Active() {
		return store.LeaseState{}, leaseEnded(state)
	}
	return state, nil
}

// settleLeasesLocked ends every active lease whose time has passed. Every
// lease operation and every enforcement pass calls it first, so a lease is
// never renewed or extended after it expired. Callers hold enforceMu.
func (s *Server) settleLeasesLocked(now time.Time) {
	states, err := s.Store.LeaseStates()
	if err != nil {
		return
	}
	for _, state := range states {
		if !state.Active() {
			continue
		}
		reason := ""
		if len(state.Reservations) == 0 || !now.Before(state.ExpiresAt()) {
			reason = model.LeaseEndExpired
		}
		for _, reservation := range state.Reservations {
			if reservation.Revoked {
				reason = model.LeaseEndRevoked
			}
		}
		if reason != "" {
			_ = s.endLeaseLocked(state.Record.ID, reason, now)
		}
	}
}

// endLeaseLocked is the one place a lease ends: by release, by revocation, or
// by expiry. Ending an ended lease changes nothing. Callers hold enforceMu.
func (s *Server) endLeaseLocked(id, reason string, now time.Time) error {
	before, changed, err := s.Store.EndLease(id, reason, now)
	if err != nil || !changed {
		return err
	}
	events := []telemetry.BatchEvent{{
		Type:       telemetry.EventReservationEnded,
		Payload:    telemetry.ReservationEnded{GroupID: before.Record.GroupID, EndedAt: now.UTC(), Reason: reason},
		OccurredAt: now,
	}}
	for _, workload := range before.Workloads {
		events = append(events, authorizationEndedEvent(workload.ID, reason, now))
	}
	s.emitTelemetryBatch(events)
	_ = s.Store.AppendAudit(model.AuditEvent{
		Time: now.UTC(), Kind: "lease_ended", LeaseID: id, User: before.Record.Holder,
		Message: fmt.Sprintf("gpu lease on gpus %v ended: %s", before.GPUs(), reason),
	})
	return nil
}

// pruneLeasesLocked drops the workload authorizations of ended leases once no
// GPU process has run in them for evictionCleanSamples passes in a row, and
// forgets leases that ended more than store.LeaseRetention ago. state and
// decisions are those of the enforcement pass that just ran. Callers hold
// enforceMu.
func (s *Server) pruneLeasesLocked(state model.State, decisions []enforce.Decision, now time.Time) {
	idle := make(map[string]bool)
	for _, decision := range decisions {
		if decision.Action == enforce.ActionLeaseWorkloadIdle {
			idle[decision.AuthID] = true
		}
	}
	if s.leaseWorkloadIdle == nil {
		s.leaseWorkloadIdle = make(map[string]int)
	}
	ended := make(map[string]bool)
	var drop []string
	for _, authorization := range state.Authorizations {
		if !store.LeaseWorkloadEnded(authorization) {
			continue
		}
		ended[authorization.ID] = true
		if !idle[authorization.ID] {
			s.leaseWorkloadIdle[authorization.ID] = 0
			continue
		}
		s.leaseWorkloadIdle[authorization.ID]++
		if s.leaseWorkloadIdle[authorization.ID] >= evictionCleanSamples {
			drop = append(drop, authorization.ID)
		}
	}
	for id := range s.leaseWorkloadIdle {
		if !ended[id] {
			delete(s.leaseWorkloadIdle, id)
		}
	}
	_ = s.Store.PruneLeases(now, drop)
}

// nodeLeaseView describes a lease on the wire. An ended lease reports the GPUs,
// expiry, and workloads it had when it ended.
func nodeLeaseView(state store.LeaseState, devices map[int]gpuDevice) model.NodeLease {
	lease := model.NodeLease{
		LeaseID:           state.Record.ID,
		GroupID:           state.Record.GroupID,
		Holder:            state.Record.Holder,
		State:             model.NodeLeaseActive,
		GPUs:              []model.LeaseGPU{},
		Workloads:         []model.LeaseWorkload{},
		CreatedAt:         state.Record.CreatedAt,
		ExpiresAt:         state.ExpiresAt(),
		NextReservationAt: state.NextReservationAt,
	}
	gpus := state.GPUs()
	sort.Ints(gpus)
	for _, gpu := range gpus {
		lease.GPUs = append(lease.GPUs, leaseGPUView(gpu, devices[gpu]))
	}
	if end := state.Record.End; end != nil {
		endedAt := end.At
		lease.State = model.NodeLeaseEnded
		lease.EndReason = end.Reason
		lease.EndedAt = &endedAt
		lease.Workloads = append(lease.Workloads, end.Workloads...)
		return lease
	}
	for _, workload := range state.Workloads {
		lease.Workloads = append(lease.Workloads, store.LeaseWorkloadView(workload))
	}
	return lease
}

func leaseGPUView(gpu int, device gpuDevice) model.LeaseGPU {
	optional := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	return model.LeaseGPU{
		Index:      gpu,
		UUID:       optional(device.UUID),
		PCIBusID:   optional(device.PCIBusID),
		RenderNode: optional(device.RenderNode),
		NUMANode:   device.NUMANode,
		Vendor:     strings.ToUpper(device.Vendor),
		Model:      device.Model,
	}
}
