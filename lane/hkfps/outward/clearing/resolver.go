package clearing

import (
	"context"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

const (
	OutcomeSettled  = "SETTLED"
	OutcomeTimedOut = "TIMED_OUT"
	OutcomePending  = "STILL_PENDING"
)

// CONTRACT-ASSUMPTION(B2): This resolver depends on HKICL supporting pacs.028
func ResolveIndeterminate(wctx durable.WorkflowCtx, k kernel.Kernel, pmtID, debtorAccount string, amountMinor int64, currency string, deadline time.Time) (string, error) {
	for time.Now().Before(deadline) {
		// STEP "queryStatus" with durable.RetryTransient
		status, err := func() (string, error) {
			msg, err := k.ISO.Build(context.Background(), kernel.Pacs028, map[string]string{"orig_tx_id": pmtID})
			if err != nil {
				return "", err
			}

			// In a real system, we would send the msg and parse the response here
			// For now, we simulate by deriving status from parsed fields
			status := "PENDING"
			if msg.Fields["status"] == "SETTLED" {
				status = "SETTLED"
			} else if msg.Fields["status"] == "REJECTED" {
				status = "REJECTED"
			} else if msg.Fields["status"] == "NOT_FOUND" {
				status = "NOT_FOUND"
			}

			return status, nil
		}()

		if err != nil {
			return "", err
		}

		switch status {
		case "SETTLED":
			// STEP "finalize" durable.RetryUntilSuccess
			_, err := wctx.Step("finalize", durable.RetryUntilSuccess, func(ctx context.Context, tx durable.Tx) ([]byte, error) {
				_, err := k.Ledger.Finalize(ctx, tx, kernel.LedgerOp{
					IdempotencyKey: "finalize:" + pmtID,
					Account:        debtorAccount,
					Amount: kernel.Amount{
						Minor:    amountMinor,
						Currency: kernel.Currency(currency),
					},
					Reference: pmtID,
				})
				return nil, err
			})
			if err != nil {
				return "", err
			}
			return OutcomeSettled, nil

		case "REJECTED", "NOT_FOUND":
			// STEP "release" durable.RetryUntilSuccess
			_, err := wctx.Step("release", durable.RetryUntilSuccess, func(ctx context.Context, tx durable.Tx) ([]byte, error) {
				_, err := k.Ledger.Release(ctx, tx, kernel.LedgerOp{
					IdempotencyKey: "release:" + pmtID,
					Account:        debtorAccount,
					Amount: kernel.Amount{
						Minor:    amountMinor,
						Currency: kernel.Currency(currency),
					},
					Reference: pmtID,
				})
				return nil, err
			})
			if err != nil {
				return "", err
			}
			return OutcomeTimedOut, nil

		case "PENDING":
			// Sleep and loop
			err := wctx.Sleep("requery-backoff", 5*time.Second)
			if err != nil {
				return "", err
			}
		}
	}

	// If we reach here, the deadline has passed
	detail := map[string]string{
		"pmt_id":     pmtID,
		"deadline":   deadline.String(),
		"status":     "timeout",
		"resolution": "reconciliation_required",
	}

	err := k.ReconErrors.Raise(context.Background(), pmtID, kernel.ExAcceptedNotSettled, detail)
	if err != nil {
		return "", err
	}

	return OutcomePending, nil
}
