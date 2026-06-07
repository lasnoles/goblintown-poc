package settlement

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

type fakeTx struct{}

func (fakeTx) EnqueueWorkflow(string, string, []byte) error { return nil }
func (fakeTx) Binding() any                                 { return nil }

// fakeWCtx runs each step inline; RetryUntilSuccess steps that return an error
// are retried up to a bound here so an "infinite retry" bug surfaces as a test
// failure (retries exhausted) instead of hanging.
type fakeWCtx struct {
	context.Context
	id    string
	input []byte
}

func (w *fakeWCtx) Step(_ string, p durable.RetryPolicy, fn durable.StepFunc) ([]byte, error) {
	max := p.MaxAttempts
	if max == 0 {
		max = 1000 // stand-in for "retry forever"; a terminal-error bug exhausts this
	}
	var out []byte
	var err error
	for i := 0; i < max; i++ {
		out, err = fn(w.Context, fakeTx{})
		if err == nil {
			return out, nil
		}
	}
	return out, err
}
func (w *fakeWCtx) Sleep(string, time.Duration) error           { return nil }
func (w *fakeWCtx) Recv(string, time.Duration) ([]byte, bool, error) { return nil, false, nil }
func (w *fakeWCtx) WorkflowID() string                          { return w.id }
func (w *fakeWCtx) Input() []byte                               { return w.input }

type fakeLedger struct {
	err     error
	credits int
}

func (l *fakeLedger) Reserve(context.Context, kernel.Tx, kernel.LedgerOp) (kernel.Receipt, error) {
	return kernel.Receipt{}, nil
}
func (l *fakeLedger) Finalize(context.Context, kernel.Tx, kernel.LedgerOp) (kernel.Receipt, error) {
	return kernel.Receipt{}, nil
}
func (l *fakeLedger) Release(context.Context, kernel.Tx, kernel.LedgerOp) (kernel.Receipt, error) {
	return kernel.Receipt{}, nil
}
func (l *fakeLedger) Credit(_ context.Context, _ kernel.Tx, _ kernel.LedgerOp) (kernel.Receipt, error) {
	l.credits++
	return kernel.Receipt{}, l.err
}

type fakeISO struct{}

func (fakeISO) Build(_ context.Context, k kernel.MsgKind, _ map[string]string) (kernel.ISOMessage, error) {
	return kernel.ISOMessage{Kind: k, Raw: []byte("msg")}, nil
}
func (fakeISO) Parse(context.Context, []byte) (kernel.ISOMessage, error) {
	return kernel.ISOMessage{Fields: map[string]string{"beneficiary": "acct-9", "amountMinor": "4200", "currency": "HKD"}}, nil
}
func (fakeISO) Profile() map[kernel.MsgKind]string { return nil }

func run(t *testing.T, ledgerErr error) (string, *fakeLedger) {
	t.Helper()
	led := &fakeLedger{err: ledgerErr}
	k := kernel.Kernel{Ledger: led, ISO: fakeISO{}}
	wctx := &fakeWCtx{Context: context.Background(), id: "u1", input: []byte("raw")}
	out, err := NewInwardSettlementWorkflow(k)(wctx)
	if err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var res struct{ Status string }
	_ = json.Unmarshal(out, &res)
	return res.Status, led
}

func TestSettlesOnSuccessfulCredit(t *testing.T) {
	status, led := run(t, nil)
	if status != "SETTLED" {
		t.Fatalf("status=%q want SETTLED", status)
	}
	if led.credits != 1 {
		t.Fatalf("credits=%d want 1 (exactly-once)", led.credits)
	}
}

// The bug: a terminal credit error must NOT retry forever — it must issue a
// pacs.004 return. With the old code this exhausted the retry bound (error
// propagated) instead of returning RETURNED.
func TestTerminalErrorReturnsNotInfiniteRetry(t *testing.T) {
	status, led := run(t, kernel.ErrAccountNotCredit)
	if status != "RETURNED" {
		t.Fatalf("status=%q want RETURNED", status)
	}
	if led.credits != 1 {
		t.Fatalf("terminal error retried %d times — should be 1 (no infinite retry)", led.credits)
	}
}
