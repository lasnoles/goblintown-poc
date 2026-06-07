// Package transferwf is the durable outward HK-FPS credit-transfer workflow.
//
// This is the Troll-hardened CMP-2. The Goblin draft passed all gates but had
// three disqualifying flaws, fixed here:
//   - it always returned status "SETTLED" regardless of the clearing outcome;
//   - Finalize/Release dropped Account and Amount;
//   - it called Recv inside a Step and nested Steps inside Steps (a durable-
//     execution / replay violation).
//
// Correct structure: pure validation in the (deterministic) workflow body; each
// side-effect (reserve, submit, parse, finalize, release) is its own sibling
// Step; the clearing await (Recv) is a workflow-level primitive; and the
// workflow returns the ACTUAL terminal status.
package transferwf

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

const clearingTimeout = 60 * time.Second

// TransferInput is the payload the intake handler passed to Runtime.Start.
type TransferInput struct {
	IdempotencyKey string `json:"idempotency_key"`
	Rail           string `json:"rail"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	DebtorAccount  string `json:"debtor_account"`
	Beneficiary    string `json:"beneficiary"`
}

// Result is the workflow's terminal outcome.
type Result struct {
	PaymentID string `json:"payment_id"`
	Status    string `json:"status"` // SETTLED | REJECTED | INDETERMINATE
	Reason    string `json:"reason,omitempty"`
}

func terminal(pmtID, status, reason string) ([]byte, error) {
	return json.Marshal(Result{PaymentID: pmtID, Status: status, Reason: reason})
}

// NewOutwardWorkflow returns the durable workflow body, closing over the kernel.
func NewOutwardWorkflow(k kernel.Kernel) durable.WorkflowFunc {
	return func(wctx durable.WorkflowCtx) ([]byte, error) {
		var in TransferInput
		if err := json.Unmarshal(wctx.Input(), &in); err != nil {
			return nil, err
		}
		pmtID := wctx.WorkflowID()
		amt := kernel.Amount{Minor: in.AmountMinor, Currency: kernel.Currency(in.Currency)}

		// 1. Validate — pure & deterministic, so it lives in the body (no Step).
		//    Business-fatal: no funds have moved, so this is a clean REJECTED.
		if (in.Currency != string(kernel.HKD) && in.Currency != string(kernel.CNY)) || in.AmountMinor <= 0 {
			return terminal(pmtID, "REJECTED", "validation_failed")
		}

		// 2. Reserve funds. R-OUT-5: the ledger posting joins the step's tx, so
		//    the reserve and the step-completion record commit atomically.
		if _, err := wctx.Step("reserveFunds", durable.RetryUntilSuccess, func(ctx context.Context, tx durable.Tx) ([]byte, error) {
			_, err := k.Ledger.Reserve(ctx, tx, kernel.LedgerOp{
				IdempotencyKey: "reserve:" + pmtID,
				Account:        in.DebtorAccount,
				Amount:         amt,
				Reference:      pmtID,
			})
			return nil, err
		}); err != nil {
			return nil, err
		}

		// 3. Submit pacs.008 with a DETERMINISTIC id; resend identical bytes.
		if _, err := wctx.Step("submitPacs008", durable.RetryTransient, func(ctx context.Context, _ durable.Tx) ([]byte, error) {
			// CONTRACT-ASSUMPTION(B1): the retry horizon must sit inside the HKICL
			// pacs.008 dedupe window, else a resend is a double submission.
			msg, err := k.ISO.Build(ctx, kernel.Pacs008, map[string]string{
				"end_to_end_id": pmtID,
				"tx_id":         pmtID,
				"amount":        fmt.Sprintf("%d", in.AmountMinor),
				"currency":      in.Currency,
			})
			if err != nil {
				return nil, err
			}
			return msg.Raw, nil
		}); err != nil {
			return nil, err
		}

		// 4. Await the clearing pacs.002 — a WORKFLOW-LEVEL durable wait.
		payload, received, err := wctx.Recv("clearing", clearingTimeout)
		if err != nil {
			return nil, err
		}
		if !received {
			// CONTRACT-ASSUMPTION(B2): a timeout is NOT a rejection. Do NOT release
			// funds here — they stay reserved (quarantined) and the timeout resolver
			// (CMP-3) determines settled-or-not via pacs.028/camt before any reversal.
			return terminal(pmtID, "INDETERMINATE", "clearing_timeout")
		}

		// 5. Parse the clearing status (side-effecting → its own Step).
		statusBytes, err := wctx.Step("parseClearing", durable.RetryTransient, func(ctx context.Context, _ durable.Tx) ([]byte, error) {
			msg, perr := k.ISO.Parse(ctx, payload)
			if perr != nil {
				return nil, perr
			}
			return []byte(msg.Fields["status"]), nil
		})
		if err != nil {
			return nil, err
		}

		// 6. Branch — finalize / release are SIBLING steps, not nested.
		switch string(statusBytes) {
		case "ACCP", "ACSC":
			if _, err := wctx.Step("finalize", durable.RetryUntilSuccess, func(ctx context.Context, tx durable.Tx) ([]byte, error) {
				_, ferr := k.Ledger.Finalize(ctx, tx, kernel.LedgerOp{
					IdempotencyKey: "finalize:" + pmtID,
					Account:        in.DebtorAccount,
					Amount:         amt,
					Reference:      pmtID,
				})
				return nil, ferr
			}); err != nil {
				return nil, err
			}
			return terminal(pmtID, "SETTLED", "")

		case "RJCT":
			if _, err := wctx.Step("release", durable.RetryUntilSuccess, func(ctx context.Context, tx durable.Tx) ([]byte, error) {
				_, rerr := k.Ledger.Release(ctx, tx, kernel.LedgerOp{
					IdempotencyKey: "release:" + pmtID,
					Account:        in.DebtorAccount,
					Amount:         amt,
					Reference:      pmtID,
				})
				return nil, rerr
			}); err != nil {
				return nil, err
			}
			return terminal(pmtID, "REJECTED", "clearing_rejected")

		default:
			// Unknown status: treat like an unresolved clearing — do NOT move money.
			return terminal(pmtID, "INDETERMINATE", "unknown_clearing_status")
		}
	}
}
