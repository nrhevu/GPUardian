package enforce

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gpuardian/internal/model"
	"gpuardian/internal/proc"
)

// ActionLeaseWorkloadIdle is the Decision action that reports an ended lease
// workload authorization, named by AuthID, that no sampled GPU process
// matches. The daemon drops the authorization after repeated idle passes.
const ActionLeaseWorkloadIdle = "lease_workload_idle"

// leaseScopes holds the authorizations that belong to GPU leases. They follow
// their own rule, apart from key-based authorizations: a live scope allows its
// container only on the GPUs its lease holds now, and a container that matches
// any lease scope may hold GPU memory nowhere else.
type leaseScopes struct {
	live []model.Authorization
	// ended are the scopes of leases that ended, or workloads that were
	// revoked. They allow nothing and mark processes to stop.
	ended []model.Authorization
	// gpus maps a lease ID to the GPUs its reservations hold now.
	gpus map[string]map[int]bool
}

// splitLeaseScopes separates lease-scoped authorizations from the rest. The
// rest is returned for the key-based rules, which must never see lease scopes:
// those have no token and take no part in claims.
func splitLeaseScopes(state model.State, now time.Time) (leaseScopes, []model.Authorization) {
	var scopes leaseScopes
	var rest []model.Authorization
	for _, authorization := range state.Authorizations {
		switch {
		case authorization.LeaseID == "":
			rest = append(rest, authorization)
		case authorization.Active && !authorization.Revoked:
			scopes.live = append(scopes.live, authorization)
		default:
			scopes.ended = append(scopes.ended, authorization)
		}
	}
	if len(scopes.live) == 0 {
		return scopes, rest
	}
	scopes.gpus = make(map[string]map[int]bool)
	for _, reservation := range state.Reservations {
		if reservation.LeaseID == "" || !model.ReservationActiveAt(reservation, now) {
			continue
		}
		if scopes.gpus[reservation.LeaseID] == nil {
			scopes.gpus[reservation.LeaseID] = make(map[int]bool)
		}
		scopes.gpus[reservation.LeaseID][reservation.GPU] = true
	}
	return scopes, rest
}

func (s leaseScopes) empty() bool {
	return len(s.live) == 0 && len(s.ended) == 0
}

// covering returns the live scope among matched whose lease holds gpu.
func (s leaseScopes) covering(matched []model.Authorization, gpu int) (model.Authorization, bool) {
	for _, scope := range matched {
		if s.gpus[scope.LeaseID][gpu] {
			return scope, true
		}
	}
	return model.Authorization{}, false
}

// match returns the live and ended lease scopes that info runs in. A non-nil
// error means some scope could not be resolved, so the result may be
// incomplete.
func (a Authorizer) matchLeaseScopes(ctx context.Context, scopes leaseScopes, info model.ProcInfo) (live, ended []model.Authorization, err error) {
	var resolutionErrors []error
	collect := func(candidates []model.Authorization, matched *[]model.Authorization) {
		for _, scope := range candidates {
			if ctxErr := ctx.Err(); ctxErr != nil {
				resolutionErrors = append(resolutionErrors, ctxErr)
				return
			}
			matches, matchErr := a.authorizationScopeMatchesForEviction(ctx, scope, info)
			if matchErr != nil {
				resolutionErrors = append(resolutionErrors, matchErr)
				continue
			}
			if matches {
				*matched = append(*matched, scope)
			}
		}
	}
	collect(scopes.live, &live)
	collect(scopes.ended, &ended)
	return live, ended, errors.Join(resolutionErrors...)
}

// leaseCovers reports whether a live lease scope allows info on gpu.
func (a Authorizer) leaseCovers(ctx context.Context, scopes leaseScopes, info model.ProcInfo, gpu int) (bool, error) {
	if len(scopes.live) == 0 {
		return false, nil
	}
	live, _, err := a.matchLeaseScopes(ctx, leaseScopes{live: scopes.live}, info)
	if _, ok := scopes.covering(live, gpu); ok {
		return true, nil
	}
	return false, err
}

// enforceLeaseWorkloads decides every sampled process that runs in a lease
// workload, and returns the PIDs it decided so the key-based rules leave them
// alone. A lease workload process is allowed while every GPU it holds memory
// on belongs to a live lease that authorizes it. Otherwise it is stopped,
// whatever the state of the GPU: this keeps two leases apart and stops the
// workloads of an ended lease. A process is decided as a whole, never per GPU,
// so a pass cannot both allow and stop it.
func (a Authorizer) enforceLeaseWorkloads(ctx context.Context, state model.State, scopes leaseScopes, processes []model.GPUProcess, decisions *[]Decision, targeted map[int]bool, now time.Time) (map[int]bool, error) {
	decided := make(map[int]bool)
	if scopes.empty() || a.Proc == nil {
		return decided, nil
	}
	var pids []int
	rowsByPID := make(map[int][]model.GPUProcess)
	for _, row := range processes {
		if row.PID <= 0 {
			continue
		}
		if _, seen := rowsByPID[row.PID]; !seen {
			pids = append(pids, row.PID)
		}
		rowsByPID[row.PID] = append(rowsByPID[row.PID], row)
	}
	// present lists the ended scopes that a sampled process runs in, with or
	// without GPU memory. uncertain means a process could not be inspected, so
	// no ended scope can be called idle from this sample.
	present := make(map[string]bool)
	uncertain := false
	var enforcementErrors []error
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			uncertain = true
			enforcementErrors = append(enforcementErrors, err)
			break
		}
		info, err := a.Proc.Info(pid)
		if err != nil {
			if !proc.IsNotExist(err) {
				uncertain = true
			}
			continue
		}
		live, ended, resolveErr := a.matchLeaseScopes(ctx, scopes, info)
		if resolveErr != nil {
			uncertain = true
			enforcementErrors = append(enforcementErrors, resolveErr)
		}
		for _, scope := range ended {
			present[scope.ID] = true
		}
		var holding []model.GPUProcess
		for _, row := range rowsByPID[pid] {
			if usesGPUResources(row) {
				holding = append(holding, row)
			}
		}
		if len(holding) == 0 || BypassMatch(state.Bypasses, info, now, a.BootID) {
			continue
		}
		if len(live)+len(ended) == 0 && resolveErr == nil {
			continue
		}
		decided[pid] = true
		var allowed []Decision
		var outside *model.GPUProcess
		for i, row := range holding {
			scope, ok := scopes.covering(live, row.GPU)
			if !ok {
				if outside == nil {
					outside = &holding[i]
				}
				continue
			}
			allowed = append(allowed, Decision{
				Process: row, Info: info, Action: "allow", Reason: "lease",
				LeaseID: scope.LeaseID, AuthID: scope.ID, Holder: scope.Holder, TokenHash: scope.TokenHash,
			})
		}
		if outside == nil {
			*decisions = append(*decisions, allowed...)
			continue
		}
		if resolveErr != nil {
			// An unresolved scope might be the one that covers this GPU.
			*decisions = append(*decisions, Decision{Process: *outside, Info: info, Action: "skip", Reason: "authorization resolution unavailable"})
			continue
		}
		var scope model.Authorization
		var reason string
		if len(live) > 0 {
			scope = live[0]
			reason = fmt.Sprintf("lease workload outside its lease on gpu=%d pid=%d; lease %s of %s does not hold this gpu", outside.GPU, pid, scope.LeaseID, scope.Holder)
		} else {
			scope = ended[0]
			reason = fmt.Sprintf("workload of ended lease still holds memory on gpu=%d pid=%d; lease %s of %s has ended", outside.GPU, pid, scope.LeaseID, scope.Holder)
		}
		if err := a.killOnce(decisions, targeted, processView{Process: *outside, Info: info}, reason, scope.LeaseID, scope.ID, scope.Holder, scope.TokenHash, now); err != nil {
			enforcementErrors = append(enforcementErrors, err)
		}
	}
	if !uncertain {
		for _, scope := range scopes.ended {
			if !present[scope.ID] {
				*decisions = append(*decisions, Decision{Action: ActionLeaseWorkloadIdle, Reason: "no gpu process runs in the ended lease workload", LeaseID: scope.LeaseID, AuthID: scope.ID, Holder: scope.Holder})
			}
		}
	}
	return decided, errors.Join(enforcementErrors...)
}
