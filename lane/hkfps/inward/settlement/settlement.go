// Package settlement is the durable inward settlement workflow, enqueued by the
// decision workflow after ACCP. It credits the beneficiary exactly once (keyed
// by UETR); on a terminal failure it issues a pacs.004 return (we already
// accepted to clearing — we cannot un-accept, only return).
//
// Troll-hardened CMP-6. The Goblin draft returned the error from a
// RetryUntilSuccess step on a TERMINAL failure, which would retry forever and
// make the pacs.004 return path dead code. Here, terminal failures exit the
// retry loop by returning a successful step with a marker, so the workflow can
// branch to the return. Also replaced a buggy hand-rolled int parser with
// strconv.
package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

// creditResult markers distinguish "credited" from "terminally un-creditable"
// WITHOUT using a step error (a step error under RetryUntilSuccess retries
// forever — terminal failures must leave the retry loop cleanly).
const (
	creditOK       = "OK"
	creditTerminal = "TERMINAL"
)

func NewInwardSettlementWorkflow(k kernel.Kernel) durable.WorkflowFunc {
	return func(wctx durable.WorkflowCtx) ([]byte, error) {
		uetr := wctx.WorkflowID()
		raw := wctx.Input()

		// Parse (side-effecting → its own step).
		fieldsB, err := wctx.Step("parse", durable.RetryTransient, func(ctx context.Context, _ durable.Tx) ([]byte, error) {
			m, perr := k.ISO.Parse(ctx, raw)
			if perr != nil {
				return nil, perr
			}
			return json.Marshal(m.Fields)
		})
		if err != nil {
			return nil, err
		}
		var fields map[string]string
		if err := json.Unmarshal(fieldsB, &fields); err != nil {
			return nil, err
		}
		beneficiary := fields["beneficiary"]
		currency := fields["currency"]
		amountMinor, err := strconv.ParseInt(fields["amountMinor"], 10, 64)
		if err != nil || beneficiary == "" || currency == "" || amountMinor <= 0 {
			// Malformed input we cannot credit → return.
			return issueReturn(wctx, k, uetr, "NARR")
		}

		// Credit, exactly-once on UETR. Terminal business errors exit via a
		// marker (not a step error, which would retry forever).
		outcome, err := wctx.Step("credit", durable.RetryUntilSuccess, func(ctx context.Context, tx durable.Tx) ([]byte, error) {
			_, cerr := k.Ledger.Credit(ctx, tx, kernel.LedgerOp{
				IdempotencyKey: uetr,
				Account:        beneficiary,
				Amount:         kernel.Amount{Minor: amountMinor, Currency: kernel.Currency(currency)},
				Reference:      uetr,
			})
			if cerr != nil {
				if errors.Is(cerr, kernel.ErrAccountNotCredit) || errors.Is(cerr, kernel.ErrAccountNotFound) {
					return []byte(creditTerminal), nil // leave retry loop; branch to return
				}
				return nil, cerr // transient → retry until success
			}
			return []byte(creditOK), nil
		})
		if err != nil {
			return nil, err
		}

		if string(outcome) == creditTerminal {
			return issueReturn(wctx, k, uetr, "AC06")
		}
		return result(uetr, "SETTLED")
	}
}

// issueReturn builds and emits a pacs.004 return and reports RETURNED.
func issueReturn(wctx durable.WorkflowCtx, k kernel.Kernel, uetr, reason string) ([]byte, error) {
	if _, err := wctx.Step("return", durable.RetryUntilSuccess, func(ctx context.Context, _ durable.Tx) ([]byte, error) {
		msg, berr := k.ISO.Build(ctx, kernel.Pacs004, map[string]string{"uetr": uetr, "reason": reason})
		if berr != nil {
			return nil, berr
		}
		return msg.Raw, nil
	}); err != nil {
		return nil, err
	}
	return result(uetr, "RETURNED")
}

func result(uetr, status string) ([]byte, error) {
	return json.Marshal(struct {
		UETR   string `json:"uetr"`
		Status string `json:"status"`
	}{UETR: uetr, Status: status})
}
