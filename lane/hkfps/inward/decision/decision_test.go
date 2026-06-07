package decision

import (
	"context"
	"testing"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

type fakeTx struct{ enq []string }

func (t *fakeTx) EnqueueWorkflow(name, _ string, _ []byte) error { t.enq = append(t.enq, name); return nil }
func (t *fakeTx) Binding() any                                   { return nil }

type fakeWCtx struct {
	context.Context
	id    string
	input []byte
	tx    *fakeTx
}

func (w *fakeWCtx) Step(_ string, _ durable.RetryPolicy, fn durable.StepFunc) ([]byte, error) {
	return fn(w.Context, w.tx)
}
func (w *fakeWCtx) Sleep(string, time.Duration) error               { return nil }
func (w *fakeWCtx) Recv(string, time.Duration) ([]byte, bool, error) { return nil, false, nil }
func (w *fakeWCtx) WorkflowID() string                              { return w.id }
func (w *fakeWCtx) Input() []byte                                   { return w.input }

type fakeISO struct{ built map[string]string }

func (f *fakeISO) Build(_ context.Context, _ kernel.MsgKind, fields map[string]string) (kernel.ISOMessage, error) {
	f.built = fields
	return kernel.ISOMessage{Raw: []byte("pacs002")}, nil
}
func (f *fakeISO) Parse(context.Context, []byte) (kernel.ISOMessage, error) {
	return kernel.ISOMessage{Fields: map[string]string{"creditor_account": "acct-9", "currency": "HKD"}}, nil
}
func (f *fakeISO) Profile() map[kernel.MsgKind]string { return nil }

type fakeAccounts struct {
	ok     bool
	reason string
}

func (a fakeAccounts) Postable(context.Context, string, string) (bool, string, error) {
	return a.ok, a.reason, nil
}

type fakeScreen struct {
	res ScreenResult
	err error
}

func (s fakeScreen) Screen(context.Context, map[string]string) (ScreenResult, error) {
	return s.res, s.err
}

func run(t *testing.T, acc fakeAccounts, scr fakeScreen) (*fakeISO, *fakeTx) {
	t.Helper()
	iso := &fakeISO{}
	tx := &fakeTx{}
	k := kernel.Kernel{ISO: iso}
	wctx := &fakeWCtx{Context: context.Background(), id: "u1", input: []byte("raw"), tx: tx}
	if _, err := NewInwardDecisionWorkflow(k, acc, scr)(wctx); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	return iso, tx
}

// Clean ACCP: pacs.002 says ACCP and settlement is enqueued (atomic handoff).
func TestAcceptEnqueuesSettlement(t *testing.T) {
	iso, tx := run(t, fakeAccounts{ok: true}, fakeScreen{res: ScreenResult{}})
	if iso.built["status"] != "ACCP" {
		t.Fatalf("status=%q want ACCP", iso.built["status"])
	}
	if len(tx.enq) != 1 || tx.enq[0] != "InwardSettlement" {
		t.Fatalf("settlement not enqueued: %v", tx.enq)
	}
}

// Not postable: RJCT with the reason code, and settlement MUST NOT be enqueued.
func TestNotPostableRejectsNoEnqueue(t *testing.T) {
	iso, tx := run(t, fakeAccounts{ok: false, reason: "AC04"}, fakeScreen{res: ScreenResult{}})
	if iso.built["status"] != "RJCT" || iso.built["reason"] != "AC04" {
		t.Fatalf("got status=%q reason=%q want RJCT/AC04", iso.built["status"], iso.built["reason"])
	}
	if len(tx.enq) != 0 {
		t.Fatal("rejected payment must not enqueue settlement (no accept-without... inverse: no credit-without-accept)")
	}
}

// Hard sanctions hit: always RJCT (AM05), never enqueued.
func TestHardSanctionsHitRejects(t *testing.T) {
	iso, tx := run(t, fakeAccounts{ok: true}, fakeScreen{res: ScreenResult{HardHit: true}})
	if iso.built["status"] != "RJCT" || iso.built["reason"] != "AM05" {
		t.Fatalf("got %q/%q want RJCT/AM05", iso.built["status"], iso.built["reason"])
	}
	if len(tx.enq) != 0 {
		t.Fatal("sanctions hit must not enqueue settlement")
	}
}

// Screening timeout → accept-into-hold (ACCP), settlement still enqueued.
func TestScreeningTimeoutAcceptsIntoHold(t *testing.T) {
	iso, tx := run(t, fakeAccounts{ok: true}, fakeScreen{err: context.DeadlineExceeded})
	if iso.built["status"] != "ACCP" || iso.built["reason"] != "HOLD" {
		t.Fatalf("got %q/%q want ACCP/HOLD", iso.built["status"], iso.built["reason"])
	}
	if len(tx.enq) != 1 {
		t.Fatal("accept-into-hold must still enqueue settlement")
	}
}
