package web

import (
	"context"
	"time"

	"gpuardian/internal/history"
	"gpuardian/internal/model"
)

const endAccountLeasesTimeout = 15 * time.Second

// endAccountLeases ends, as revoked, every open lease of a deleted account.
// A node that cannot be reached keeps the lease until it expires on the
// node's clock, which the reconciler then records.
func (s *Server) endAccountLeases(ctx context.Context, account string) {
	if s.History == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endAccountLeasesTimeout)
	defer cancel()
	rows, err := s.History.ListLeases(ctx, history.LeaseFilter{
		Account: account, States: []history.LeaseState{history.LeasePending, history.LeaseActive}, Limit: maxLeasePageSize,
	})
	if err != nil {
		return
	}
	for _, row := range rows {
		if record, found, err := s.Registry.Get(row.Node); err == nil && found && !record.Archived {
			_ = s.releaseOnNode(ctx, record, row, model.LeaseEndRevoked)
		}
	}
}
