package recon

import (
	"context"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
)

// ReconService provides intraday reconciliation and stuck-transaction sweeping
type ReconService struct {
	recon kernel.Reconciler
	errs  kernel.ReconExceptionSink
}

// NewReconService creates a new reconciliation service
func NewReconService(recon kernel.Reconciler, errs kernel.ReconExceptionSink) *ReconService {
	return &ReconService{
		recon: recon,
		errs:  errs,
	}
}

// StuckTxn represents a transaction that has exceeded its SLA
type StuckTxn struct {
	Key   string
	State string
	Age   time.Duration
}

// IngestAndTieOut processes a camt statement and performs reconciliation
func (s *ReconService) IngestAndTieOut(ctx context.Context, statement []byte, since time.Time) error {
	if err := s.recon.IngestStatement(ctx, statement); err != nil {
		return err
	}
	return s.recon.TieOut(ctx, since)
}

// SweepStuck identifies and escalates stuck transactions that exceed the maximum age
func (s *ReconService) SweepStuck(ctx context.Context, stuck []StuckTxn, maxAge time.Duration) error {
	var firstErr error

	for _, t := range stuck {
		if t.Age > maxAge {
			err := s.errs.Raise(ctx, t.Key, kernel.ExAcceptedNotSettled, map[string]string{"state": t.State})
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}

	return firstErr
}
