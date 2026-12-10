package web

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"gpuardian/internal/model"
)

// capacityWindow is the lease length "free" is judged for: a lease of 60
// seconds that starts now, the shortest the API allows.
const capacityWindow = 60 * time.Second

type capacityNode struct {
	Node            string          `json:"node"`
	NodeName        string          `json:"node_name"`
	Online          bool            `json:"online"`
	Enforcing       bool            `json:"enforcing"`
	LeasesSupported bool            `json:"leases_supported"`
	SnapshotAt      *apiTime        `json:"snapshot_at"`
	Models          []capacityModel `json:"models"`
}

type capacityModel struct {
	Vendor            string   `json:"vendor"`
	Model             string   `json:"model"`
	Total             int      `json:"total"`
	Healthy           int      `json:"healthy"`
	Free              int      `json:"free"`
	NextReservationAt *apiTime `json:"next_reservation_at"`
}

func (s *Server) handleCapacity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		newLeaseError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", nil).write(w)
		return
	}
	account, release, apiErr := s.authenticateLeaseCall(r, accessTokenScopeNodesRead)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	defer release()
	wanted := account.AllowedNodes
	if node := r.URL.Query().Get("node"); node != "" {
		if !slices.Contains(account.AllowedNodes, node) {
			errNodeNotAllowed(node).write(w)
			return
		}
		wanted = []string{node}
	}
	fleet, err := s.cachedFleetSnapshot(r.Context())
	if err != nil {
		errInternal(fmt.Errorf("cannot read the fleet snapshot: %w", err)).write(w)
		return
	}
	nodes := make([]capacityNode, 0, len(wanted))
	for _, item := range fleet.Servers {
		if !slices.Contains(wanted, item.Server.ID) {
			continue
		}
		nodes = append(nodes, s.capacityFor(r, item))
	}
	sort.Slice(nodes, func(i, j int) bool { return slices.Index(wanted, nodes[i].Node) < slices.Index(wanted, nodes[j].Node) })
	writeJSON(w, http.StatusOK, map[string]any{"nodes": nodes})
}

// capacityFor reports one node. Counts come only from a snapshot fetched
// successfully this round: a stale snapshot would count GPUs as free that a
// lease taken meanwhile holds, so a node that failed its last fetch is
// offline with no models.
func (s *Server) capacityFor(r *http.Request, item serverSnapshot) capacityNode {
	out := capacityNode{Node: item.Server.ID, NodeName: item.Server.Name, Models: []capacityModel{}}
	if item.Stale {
		out.SnapshotAt = apiTimePtr(&item.SnapshotAt)
	}
	if !item.Online || item.Stale || item.Snapshot == nil {
		return out
	}
	out.Online = true
	out.Enforcing = !item.Snapshot.DryRun
	snapshotAt := item.Snapshot.Now
	if snapshotAt.IsZero() {
		snapshotAt = s.nowTime()
	}
	out.SnapshotAt = apiTimePtr(&snapshotAt)
	if record, found, err := s.Registry.Get(item.Server.ID); err == nil && found {
		out.LeasesSupported, _ = s.nodeSupportsLeases(r.Context(), record)
	}
	out.Models = capacityModels(*item.Snapshot, snapshotAt)
	return out
}

// capacityModels counts a node's GPUs per vendor and model by the rule
// POST /api/leases applies, judged for a lease of capacityWindow from now. A
// GPU is free when it is healthy, no reservation or legacy lease overlaps the
// window, no claim or soft claim covers it, and no process holds memory on it
// other than one a PID bypass covers. Command bypasses are not applied, so a
// GPU held only by such a process counts as busy.
func capacityModels(snapshot model.NodeSnapshot, now time.Time) []capacityModel {
	windowEnd := now.Add(capacityWindow)
	reserved := make(map[int]bool)
	nextStart := make(map[int]time.Time)
	noteReservation := func(reservation model.ReservationView) {
		if !reservation.Active || reservation.Revoked {
			return
		}
		start := reservation.StartsAt
		if start.IsZero() {
			start = reservation.CreatedAt
		}
		switch {
		case start.Before(windowEnd) && now.Before(reservation.ExpiresAt):
			reserved[reservation.GPU] = true
		case !start.Before(windowEnd):
			if current, ok := nextStart[reservation.GPU]; !ok || start.Before(current) {
				nextStart[reservation.GPU] = start
			}
		}
	}
	for _, reservation := range snapshot.Reservations {
		noteReservation(reservation)
	}
	for _, gpu := range snapshot.GPUs {
		if gpu.Reservation != nil {
			view := *gpu.Reservation
			view.GPU = gpu.ID
			noteReservation(view)
		}
	}
	claimed := make(map[int]bool)
	for _, claim := range snapshot.SoftClaims {
		claimed[claim.GPU] = true
	}
	for _, lease := range snapshot.Leases {
		if lease.Active && now.Before(lease.ExpiresAt) {
			claimed[lease.GPU] = true
		}
	}
	bypassedPIDs := make(map[int]bool)
	for _, rule := range snapshot.Bypasses {
		if rule.Type == model.BypassPID && !rule.Revoked && (rule.ExpiresAt.IsZero() || now.Before(rule.ExpiresAt)) {
			bypassedPIDs[rule.PID] = true
		}
	}

	type key struct{ vendor, model string }
	counts := make(map[key]*capacityModel)
	nextByModel := make(map[key]time.Time)
	for _, gpu := range snapshot.GPUs {
		// Leases report the vendor in upper case (AMD, NVIDIA), so capacity does too.
		k := key{strings.ToUpper(gpu.Vendor), gpu.Model}
		entry := counts[k]
		if entry == nil {
			entry = &capacityModel{Vendor: k.vendor, Model: gpu.Model}
			counts[k] = entry
		}
		entry.Total++
		healthy := gpu.MemoryUsedBytes != nil || gpu.UtilizationPct != nil
		if !healthy {
			continue
		}
		entry.Healthy++
		busy := false
		for _, process := range gpu.Processes {
			if (process.MemBytes > 0 || process.MemBytesUnknown) && !bypassedPIDs[process.PID] {
				busy = true
				break
			}
		}
		if busy || reserved[gpu.ID] || claimed[gpu.ID] || gpu.Claim != nil {
			continue
		}
		entry.Free++
		if start, ok := nextStart[gpu.ID]; ok {
			if current, seen := nextByModel[k]; !seen || start.Before(current) {
				nextByModel[k] = start
			}
		}
	}
	out := make([]capacityModel, 0, len(counts))
	for k, entry := range counts {
		if start, ok := nextByModel[k]; ok {
			entry.NextReservationAt = apiTimePtr(&start)
		}
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Vendor != out[j].Vendor {
			return out[i].Vendor < out[j].Vendor
		}
		return out[i].Model < out[j].Model
	})
	return out
}
