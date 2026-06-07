package transferwf

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

// ---- fakes ----

type fakeTx struct{}

func (fakeTx) EnqueueWorkflow(string, string, []byte) error { return nil }
func (fakeTx) Binding() any                                 { return nil }

// fakeWCtx executes each Step inline (single execution) — enough to test logic.
type fakeWCtx struct {
	context.Context
	id           string
	input        []byte
	recvPayload  []byte
	recvReceived bool
	steps        []string
}

func (w *fakeWCtx) Step(name string, _ durable.RetryPolicy, fn durable.StepFunc) ([]byte, error) {
	w.steps = append(w.steps, name)
	return fn(w.Context, fakeTx{})
}
func (w *fakeWCtx) Sleep(string, time.Duration) error { return nil }
func (w *fakeWCtx) Recv(string, time.Duration) ([]byte, bool, error) {
	return w.recvPayload, w.recvReceived, nil
}
func (w *fakeWCtx) WorkflowID() string { return w.id }
func (w *fakeWCtx) Input() []byte      { return w.input }

// fakeLedger records the last op for each verb so tests can assert fields.
type fakeLedger struct {
	reserve, finalize, release, credit *kernel.LedgerOp
}

func (l *fakeLedger) Reserve(_ context.Context, _ kernel.Tx, op kernel.LedgerOp) (kernel.Receipt, error) {
	o := op
	l.reserve = &o
	return kernel.Receipt{}, nil
}
func (l *fakeLedger) Finalize(_ context.Context, _ kernel.Tx, op kernel.LedgerOp) (kernel.Receipt, error) {
	o := op
	l.finalize = &o
	return kernel.Receipt{}, nil
}
func (l *fakeLedger) Release(_ context.Context, _ kernel.Tx, op kernel.LedgerOp) (kernel.Receipt, error) {
	o := op
	l.release = &o
	return kernel.Receipt{}, nil
}
func (l *fakeLedger) Credit(_ context.Context, _ kernel.Tx, op kernel.LedgerOp) (kernel.Receipt, error) {
	o := op
	l.credit = &o
	return kernel.Receipt{}, nil
}

// fakeISO returns a fixed clearing status from Parse.
type fakeISO struct{ status string }

func (f fakeISO) Build(_ context.Context, kind kernel.MsgKind, _ map[string]string) (kernel.ISOMessage, error) {
	return kernel.ISOMessage{Kind: kind, Raw: []byte("pacs008-bytes")}, nil
}
func (f fakeISO) Parse(_ context.Context, _ []byte) (kernel.ISOMessage, error) {
	return kernel.ISOMessage{Kind: kernel.Pacs002, Fields: map[string]string{"status": f.status}}, nil
}
func (f fakeISO) Profile() map[kernel.MsgKind]string { return map[kernel.MsgKind]string{} }

// ---- helpers ----

func run(t *testing.T, status string, received bool) (Result, *fakeLedger) {
	t.Helper()
	led := &fakeLedger{}
	k := kernel.Kernel{Ledger: led, ISO: fakeISO{status: status}}
	in := TransferInput{IdempotencyKey: "k1", Rail: "fps", AmountMinor: 4200, Currency: "HKD", DebtorAccount: "acct-1", Beneficiary: "b"}
	raw, _ := json.Marshal(in)
	wctx := &fakeWCtx{Context: context.Background(), id: "pay-1", input: raw, recvReceived: received, recvPayload: []byte("pacs002")}
	out, err := NewOutwardWorkflow(k)(wctx)
	if err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var res Result
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("bad result json: %v", err)
	}
	return res, led
}

// ---- tests ----

// The headline bug: a rejected payment MUST report REJECTED (not SETTLED) and
// MUST release the reserved funds — with Account+Amount populated.
func TestRejectReportsRejectedAndReleases(t *testing.T) {
	res, led := run(t, "RJCT", true)
	if res.Status != "REJECTED" {
		t.Fatalf("status=%q want REJECTED (the always-SETTLED bug)", res.Status)
	}
	if led.release == nil {
		t.Fatal("funds not released on RJCT")
	}
	if led.release.Account == "" || led.release.Amount.Minor == 0 {
		t.Fatalf("release dropped Account/Amount: %+v", led.release)
	}
	if led.finalize != nil {
		t.Fatal("must not finalize a rejected payment")
	}
}

func TestAcceptReportsSettledAndFinalizes(t *testing.T) {
	res, led := run(t, "ACCP", true)
	if res.Status != "SETTLED" {
		t.Fatalf("status=%q want SETTLED", res.Status)
	}
	if led.finalize == nil || led.finalize.Account == "" || led.finalize.Amount.Minor != 4200 {
		t.Fatalf("finalize dropped Account/Amount: %+v", led.finalize)
	}
	if led.release != nil {
		t.Fatal("must not release a settled payment")
	}
}

// Timeout = INDETERMINATE, and funds must NOT be refunded/released.
func TestTimeoutIsIndeterminateAndDoesNotRefund(t *testing.T) {
	res, led := run(t, "", false)
	if res.Status != "INDETERMINATE" {
		t.Fatalf("status=%q want INDETERMINATE", res.Status)
	}
	if led.release != nil || led.finalize != nil {
		t.Fatal("timeout must not move money (no auto-refund, no finalize)")
	}
	if led.reserve == nil {
		t.Fatal("funds should remain reserved (quarantined)")
	}
}

func TestUnknownStatusDoesNotMoveMoney(t *testing.T) {
	_, led := run(t, "WAT", true)
	if led.finalize != nil || led.release != nil {
		t.Fatal("unknown clearing status must not move money")
	}
}

func TestValidationRejectMovesNoFunds(t *testing.T) {
	led := &fakeLedger{}
	k := kernel.Kernel{Ledger: led, ISO: fakeISO{}}
	in := TransferInput{IdempotencyKey: "k", AmountMinor: -5, Currency: "USD", DebtorAccount: "a"}
	raw, _ := json.Marshal(in)
	wctx := &fakeWCtx{Context: context.Background(), id: "pay-x", input: raw}
	out, err := NewOutwardWorkflow(k)(wctx)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	var res Result
	_ = json.Unmarshal(out, &res)
	if res.Status != "REJECTED" {
		t.Fatalf("status=%q want REJECTED", res.Status)
	}
	if led.reserve != nil {
		t.Fatal("invalid request must not reserve funds")
	}
}

func TestReserveCarriesAccountAndAmountAndKey(t *testing.T) {
	_, led := run(t, "ACCP", true)
	if led.reserve == nil {
		t.Fatal("no reserve")
	}
	if led.reserve.Account != "acct-1" || led.reserve.Amount.Minor != 4200 || led.reserve.IdempotencyKey != "reserve:pay-1" {
		t.Fatalf("reserve op malformed: %+v", led.reserve)
	}
}
