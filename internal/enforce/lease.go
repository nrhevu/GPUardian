package enforce

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gpuardian/internal/model"
)

// leaseScopes holds the authorizations that belong to GPU leases. They follow
// their own rule, apart from key-based authorizations: a live scope allows its
// container only on the GPUs its lease holds now, and a container that matches
// any lease scope may hold GPU memory nowhere else, unless a key authorizes it.
type leaseScopes struct {
	live []model.Authorization
	// ended are the scopes of leases that ended, or workloads that were
	// revoked. They allow nothing and mark processes to stop. The daemon
	// keeps them for as long as it remembers the lease, so a container that
	// restarts after the end is stopped again.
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

// leaseDecision names one GPU row of a process that the lease rules decided.
type leaseDecision struct {
	pid, gpu int
}

// enforceLeaseWorkloads decides the sampled processes that run in a lease
// workload, and returns the GPU rows it decided so the key-based rules leave
// them alone. A lease workload process is allowed while every GPU it holds
// memory on belongs to a live lease that authorizes it. Otherwise it is
// stopped, whatever the state of the GPU: this keeps two leases apart and
// stops the workloads of an ended lease.
//
// A lease names its containers itself, so a name alone must not let it stop
// another tenant's container. A process that an active key authorization
// matches is therefore never stopped here: its rows outside the lease are left
// to the key-based rules, which decide them as if no lease named the process.
// On the GPUs of another active lease those rules still stop it.
func (a Authorizer) enforceLeaseWorkloads(ctx context.Context, state model.State, scopes leaseScopes, processes []model.GPUProcess, decisions *[]Decision, targeted map[int]bool, now time.Time) (map[leaseDecision]bool, error) {
	decided := make(map[leaseDecision]bool)
	if scopes.empty() || a.Proc == nil {
		return decided, nil
	}
	var pids []int
	rowsByPID := make(map[int][]model.GPUProcess)
	for _, row := range processes {
		if row.PID <= 0 || !usesGPUResources(row) {
			continue
		}
		if _, seen := rowsByPID[row.PID]; !seen {
			pids = append(pids, row.PID)
		}
		rowsByPID[row.PID] = append(rowsByPID[row.PID], row)
	}
	leased := make(map[int]bool)
	for _, gpus := range scopes.gpus {
		for gpu := range gpus {
			leased[gpu] = true
		}
	}
	var enforcementErrors []error
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			enforcementErrors = append(enforcementErrors, err)
			break
		}
		info, err := a.Proc.Info(pid)
		if err != nil || BypassMatch(state.Bypasses, info, now, a.BootID) {
			continue
		}
		live, ended, resolveErr := a.matchLeaseScopes(ctx, scopes, info)
		if resolveErr != nil {
			enforcementErrors = append(enforcementErrors, resolveErr)
		}
		holding := rowsByPID[pid]
		var allowed []Decision
		var outside []model.GPUProcess
		for _, row := range holding {
			scope, ok := scopes.covering(live, row.GPU)
			if !ok {
				outside = append(outside, row)
				continue
			}
			allowed = append(allowed, Decision{
				Process: row, Info: info, Action: "allow", Reason: "lease",
				LeaseID: scope.LeaseID, AuthID: scope.ID, Holder: scope.Holder, TokenHash: scope.TokenHash,
			})
		}
		// keyRules means the key-based rules decide the rows outside a
		// covering lease: no lease names the process, or a key authorizes it.
		keyRules := len(live)+len(ended) == 0
		if !keyRules && len(outside) > 0 {
			var keyErr error
			if _, keyRules, keyErr = a.matchAnyAuthorization(ctx, state, outside[0].GPU, info, nil, "", now); keyErr != nil {
				// Some key authorization might match the process, so the
				// key-based rules decide its rows. They read only the
				// authorizations of each GPU's holder, so they still stop it on
				// a reserved or leased GPU; on a free GPU it waits for a pass
				// that resolves.
				keyRules = true
				enforcementErrors = append(enforcementErrors, keyErr)
			}
		}
		skip := func(row model.GPUProcess) {
			decided[leaseDecision{pid, row.GPU}] = true
			*decisions = append(*decisions, Decision{Process: row, Info: info, Action: "skip", Reason: "authorization resolution unavailable"})
		}
		if keyRules || len(outside) == 0 {
			for _, decision := range allowed {
				decided[leaseDecision{pid, decision.Process.GPU}] = true
			}
			*decisions = append(*decisions, allowed...)
			// On a lease GPU the key-based rules stop the process, and an
			// unresolved scope might be the one that allows it there, so
			// those rows wait for a pass that resolves.
			for _, row := range outside {
				if resolveErr != nil && leased[row.GPU] {
					skip(row)
				}
			}
			continue
		}
		for _, row := range holding {
			decided[leaseDecision{pid, row.GPU}] = true
		}
		if resolveErr != nil {
			// An unresolved scope might cover this GPU, or an unresolved key
			// authorization might match the process.
			skip(outside[0])
			continue
		}
		var scope model.Authorization
		var reason string
		if len(live) > 0 {
			scope = live[0]
			reason = fmt.Sprintf("lease workload outside its lease on gpu=%d pid=%d; lease %s of %s does not hold this gpu", outside[0].GPU, pid, scope.LeaseID, scope.Holder)
		} else {
			scope = ended[0]
			reason = fmt.Sprintf("workload of ended lease still holds memory on gpu=%d pid=%d; lease %s of %s has ended", outside[0].GPU, pid, scope.LeaseID, scope.Holder)
		}
		if err := a.killOnce(decisions, targeted, processView{Process: outside[0], Info: info}, reason, scope.LeaseID, scope.ID, scope.Holder, scope.TokenHash, now); err != nil {
			enforcementErrors = append(enforcementErrors, err)
		}
	}
	return decided, errors.Join(enforcementErrors...)
}
