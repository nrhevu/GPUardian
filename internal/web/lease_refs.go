package web

import (
	"context"
	"strings"
)

// withLeaseRefs adds the ref_url of each lease whose reservation shows in the
// snapshot, so the dashboard can link a lease's reservation to the run that
// holds it. It copies the server list, which may be the shared cache.
func (s *Server) withLeaseRefs(ctx context.Context, in fleetSnapshot) fleetSnapshot {
	if s.History == nil {
		return in
	}
	perServer := make([][]string, len(in.Servers))
	var all []string
	for i, item := range in.Servers {
		if item.Snapshot == nil {
			continue
		}
		seen := make(map[string]bool)
		add := func(id string) {
			if id != "" && !seen[id] {
				seen[id] = true
				perServer[i] = append(perServer[i], id)
				all = append(all, id)
			}
		}
		for _, reservation := range item.Snapshot.Reservations {
			add(reservation.LeaseID)
		}
		for _, gpu := range item.Snapshot.GPUs {
			if gpu.Reservation != nil {
				add(gpu.Reservation.LeaseID)
			}
		}
	}
	if len(all) == 0 {
		return in
	}
	refs, err := s.History.LeaseRefURLs(ctx, all)
	if err != nil || len(refs) == 0 {
		return in
	}
	out := fleetSnapshot{Servers: append([]serverSnapshot(nil), in.Servers...)}
	for i, ids := range perServer {
		for _, id := range ids {
			if ref, ok := refs[id]; ok && strings.HasPrefix(ref, "https://") {
				if out.Servers[i].LeaseRefs == nil {
					out.Servers[i].LeaseRefs = make(map[string]string)
				}
				out.Servers[i].LeaseRefs[id] = ref
			}
		}
	}
	return out
}
