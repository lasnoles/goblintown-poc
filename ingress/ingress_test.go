package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeIdem is a concurrency-safe in-memory IdempotencyStore.
type fakeIdem struct {
	mu      sync.Mutex
	data    map[string]string
	failSet bool
}

func newFakeIdem() *fakeIdem { return &fakeIdem{data: map[string]string{}} }

func (f *fakeIdem) SetNX(_ context.Context, k, v string, _ time.Duration) (bool, error) {
	if f.failSet {
		return false, errors.New("redis down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.data[k]; ok {
		return false, nil
	}
	f.data[k] = v
	return true, nil
}

func (f *fakeIdem) Get(_ context.Context, k string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.data[k]
	return v, ok, nil
}

func (f *fakeIdem) Del(_ context.Context, k string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, k)
	return nil
}

// fakeIntents counts atomic saves and can be told to fail.
type fakeIntents struct {
	saves  int64
	events []OutboxEvent
	mu     sync.Mutex
	fail   bool
}

func (f *fakeIntents) SaveIntentWithOutbox(_ context.Context, _ AcceptedResponse, _ PaymentRequest, e OutboxEvent) error {
	if f.fail {
		return errors.New("spanner unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	atomic.AddInt64(&f.saves, 1)
	f.events = append(f.events, e)
	return nil
}

func post(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/payments", strings.NewReader(body))
}

const validBody = `{"idempotency_key":"abc-123","rail":"card","amount_minor":4200,"currency":"USD","dest_ref":"acct_9"}`

func TestHappyPathReturns202AndOutbox(t *testing.T) {
	idem, intents := newFakeIdem(), &fakeIntents{}
	h := NewIngressHandler(idem, intents)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(validBody))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("got %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	var resp AcceptedResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if !strings.HasPrefix(resp.PaymentID, "pay_") {
		t.Fatalf("payment id should be server-generated, got %q", resp.PaymentID)
	}
	if intents.saves != 1 || len(intents.events) != 1 {
		t.Fatalf("want exactly 1 outbox event, got %d", intents.saves)
	}
	if intents.events[0].Topic != "payment.intents.card" {
		t.Fatalf("wrong topic routed: %s", intents.events[0].Topic)
	}
}

// TestIdempotentReplay: same key twice → one save, byte-identical body.
func TestIdempotentReplay(t *testing.T) {
	idem, intents := newFakeIdem(), &fakeIntents{}
	h := NewIngressHandler(idem, intents)

	r1 := httptest.NewRecorder()
	h.ServeHTTP(r1, post(validBody))
	r2 := httptest.NewRecorder()
	h.ServeHTTP(r2, post(validBody))

	if r2.Code != http.StatusAccepted {
		t.Fatalf("replay got %d", r2.Code)
	}
	if r1.Body.String() != r2.Body.String() {
		t.Fatalf("replay not byte-identical:\n%s\n%s", r1.Body.String(), r2.Body.String())
	}
	if atomic.LoadInt64(&intents.saves) != 1 {
		t.Fatalf("idempotency breached: %d saves", intents.saves)
	}
}

// TestConcurrentDuplicatesPublishOnce is the race the Goblin draft failed:
// N concurrent requests with the same key must yield exactly ONE outbox event.
func TestConcurrentDuplicatesPublishOnce(t *testing.T) {
	idem, intents := newFakeIdem(), &fakeIntents{}
	h := NewIngressHandler(idem, intents)

	const n = 64
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, post(validBody))
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt64(&intents.saves); got != 1 {
		t.Fatalf("DOUBLE PAYMENT: %d outbox events for one idempotency key", got)
	}
}

// TestOutboxFailureRollsBackClaim: if the atomic store fails, the idempotency
// key must NOT be left poisoned — a retry must be able to succeed.
func TestOutboxFailureRollsBackClaim(t *testing.T) {
	idem := newFakeIdem()
	intents := &fakeIntents{fail: true}
	h := NewIngressHandler(idem, intents)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(validBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", rec.Code)
	}
	// Claim must have been released.
	if _, found, _ := idem.Get(context.Background(), idemCacheKey("abc-123")); found {
		t.Fatal("idempotency key left poisoned after store failure")
	}

	// Now the store recovers and a retry succeeds.
	intents.fail = false
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, post(validBody))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("retry after recovery got %d", rec2.Code)
	}
}

// TestFailClosedOnCacheError: cache uncertainty must never proceed to do work.
func TestFailClosedOnCacheError(t *testing.T) {
	idem := newFakeIdem()
	idem.failSet = true
	intents := &fakeIntents{}
	h := NewIngressHandler(idem, intents)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(validBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", rec.Code)
	}
	if atomic.LoadInt64(&intents.saves) != 0 {
		t.Fatal("did work despite cache failure (fail-open)")
	}
}

func TestUnsupportedRailRejected(t *testing.T) {
	h := NewIngressHandler(newFakeIdem(), &fakeIntents{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(`{"idempotency_key":"k","rail":"carrier-pigeon","amount_minor":1,"currency":"USD"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", rec.Code)
	}
}

func TestRejectsBadMethodAndBody(t *testing.T) {
	h := NewIngressHandler(newFakeIdem(), &fakeIntents{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/payments", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("method: got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, post(`{not json`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("badjson: got %d", rec.Code)
	}
}
