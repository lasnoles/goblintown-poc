// Package decision is the latency-budgeted inward decision workflow.
//
// Written directly by Claude — the local model failed all repair attempts on
// this component (it tangled itself in unused scaffolding variables for the
// stubbed screening/postability logic and could not satisfy Go's unused-var
// rule). This is the "Claude-direct" tier: hardest multi-branch money workflow.
//
// Design (arch §5): decide fast and respond pacs.002 inside the HKICL window;
// the ledger credit happens later in the settlement workflow, NOT here. The
// ACCP decision and the settlement enqueue commit in ONE transaction
// (tx.EnqueueWorkflow) so there is never an accept without a scheduled credit.
package decision

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

// screeningDeadline bounds AML/sanction screening so the decision stays inside
// the HKICL response window. CONTRACT-ASSUMPTION(C1): the exact window is
// HKICL-defined; this is sized to sit well within it.
const screeningDeadline = 600 * time.Millisecond

// AccountResolver proves a beneficiary can actually receive a credit. Lane-owned
// (not a kernel contract) because postability rules are HK-FPS-specific.
type AccountResolver interface {
	// Postable returns ok=true if the account exists, is open/unblocked, and the
	// currency matches. When ok=false, reasonCode is the ISO reason (AC04/AC06/AC03).
	Postable(ctx context.Context, account, currency string) (ok bool, reasonCode string, err error)
}

// Screener runs AML/sanction screening. Lane-owned port.
type Screener interface {
	Screen(ctx context.Context, fields map[string]string) (ScreenResult, error)
}

// ScreenResult is the screening outcome.
type ScreenResult struct {
	HardHit     bool // confirmed sanctions hit → always RJCT
	NeedsReview bool // ambiguous → accept-into-hold
}

// NewInwardDecisionWorkflow builds the decision workflow. accounts and screen
// are lane-owned ports injected by the lane wiring.
func NewInwardDecisionWorkflow(k kernel.Kernel, accounts AccountResolver, screen Screener) durable.WorkflowFunc {
	return func(wctx durable.WorkflowCtx) ([]byte, error) {
		uetr := wctx.WorkflowID()
		raw := wctx.Input()

		// Parse the inbound pacs.008.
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
		beneficiary := fields["creditor_account"]
		currency := fields["currency"]

		decision, reason := "ACCP", ""

		// Postability — never ACCP a credit that is merely sanction-clean but
		// cannot actually land (arch §5, fixes accept-before-postability).
		if beneficiary == "" || currency == "" {
			decision, reason = "RJCT", "AC01"
		} else {
			postB, perr := wctx.Step("postability", durable.RetryTransient, func(ctx context.Context, _ durable.Tx) ([]byte, error) {
				ok, rc, e := accounts.Postable(ctx, beneficiary, currency)
				if e != nil {
					return nil, e
				}
				return json.Marshal(struct {
					OK     bool   `json:"ok"`
					Reason string `json:"reason"`
				}{ok, rc})
			})
			if perr != nil {
				return nil, perr
			}
			var post struct {
				OK     bool   `json:"ok"`
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(postB, &post)
			if !post.OK {
				decision, reason = "RJCT", post.Reason
			}
		}

		// Screening — only if still on the ACCP path.
		// CONTRACT-ASSUMPTION(C4): accept-into-hold legality is HKMA-dependent.
		if decision == "ACCP" {
			scrB, serr := wctx.Step("screening", durable.RetryTransient, func(ctx context.Context, _ durable.Tx) ([]byte, error) {
				sctx, cancel := context.WithTimeout(ctx, screeningDeadline)
				defer cancel()
				res, e := screen.Screen(sctx, fields)
				if e != nil {
					if errors.Is(e, context.DeadlineExceeded) {
						// Timed out → accept-into-hold (do not block the window).
						return json.Marshal(ScreenResult{NeedsReview: true})
					}
					return nil, e
				}
				return json.Marshal(res)
			})
			if serr != nil {
				return nil, serr
			}
			var scr ScreenResult
			_ = json.Unmarshal(scrB, &scr)
			switch {
			case scr.HardHit:
				decision, reason = "RJCT", "AM05" // confirmed hit → always reject
			case scr.NeedsReview:
				decision, reason = "ACCP", "HOLD" // accept to clearing, settle into hold
			}
		}

		// Build the pacs.002 carrying the decision AND its reason code.
		pacs002, err := wctx.Step("buildPacs002", durable.RetryTransient, func(ctx context.Context, _ durable.Tx) ([]byte, error) {
			msg, berr := k.ISO.Build(ctx, kernel.Pacs002, map[string]string{
				"uetr":   uetr,
				"status": decision,
				"reason": reason,
			})
			if berr != nil {
				return nil, berr
			}
			return msg.Raw, nil
		})
		if err != nil {
			return nil, err
		}

		// Commit the decision and (only on ACCP) enqueue settlement IN THE SAME
		// transaction — atomic accept→credit handoff. No accept without a
		// scheduled credit; the pacs.002 bytes are persisted before the wire send.
		out, err := wctx.Step("commitDecision", durable.RetryUntilSuccess, func(ctx context.Context, tx durable.Tx) ([]byte, error) {
			if decision == "ACCP" {
				if eqErr := tx.EnqueueWorkflow("InwardSettlement", uetr, raw); eqErr != nil {
					return nil, eqErr
				}
			}
			return pacs002, nil
		})
		if err != nil {
			return nil, err
		}
		return out, nil
	}
}
