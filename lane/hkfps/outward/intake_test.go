package outward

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

	"github.com/goblinetown/payment-engine/lane/durable"
)

// fakeIdem is a concurrency-safe in-memory IdempotencyStore.
type fakeIdem struct {
	mu       sync.Mutex
	claimed  map[string][]byte // key -> payloadHash
	outcome  map[string][]byte // key -> outcome bytes
	failNext bool
}

func newFakeIdem() *fakeIdem {
	return &fakeIdem{claimed: map[string][]byte{}, outcome: map[string][]byte{}}
}

func (f *fakeIdem) Claim(_ context.Context, key string, hash []byte, _ time.Duration) (bool, []byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		return false, nil, nil, errors.New("store down")
	}
	if ph, ok := f.claimed[key]; ok {
		return false, f.outcome[key], ph, nil
	}
	f.claimed[key] = hash
	return true, nil, nil, nil
}
func (f *fakeIdem) Complete(_ context.Context, key string, outcome []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outcome[key] = outcome
	return nil
}
func (f *fakeIdem) Release(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.claimed, key)
	delete(f.outcome, key)
	return nil
}

// fakeRuntime counts durable starts; Start is idempotent on workflowID.
type fakeRuntime struct {
	mu      sync.Mutex
	started map[string]int
	failAll bool
}

func newFakeRuntime() *fakeRuntime { return &fakeRuntime{started: map[string]int{}} }

func (r *fakeRuntime) Engine() durable.Engine                          { return durable.EngineFSM }
func (r *fakeRuntime) Register(string, durable.WorkflowFunc)           {}
func (r *fakeRuntime) Send(context.Context, string, string, []byte) error { return nil }
func (r *fakeRuntime) Start(_ context.Context, _ string, workflowID string, _ []byte) error {
	if r.failAll {
		return errors.New("runtime unavailable")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started[workflowID]++ // counts distinct attempts; same id should appear once in practice
	return nil
}
func (r *fakeRuntime) distinctStarts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.started)
}

const body = `{"idempotency_key":"k-1","rail":"fps","amount_minor":4200,"currency":"HKD","debtor_account":"a","beneficiary":"b"}`

func post(b string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/fps/credit-transfers", strings.NewReader(b))
}

func TestHappyPath202AndStartsWorkflow(t *testing.T) {
	idem, rt := newFakeIdem(), newFakeRuntime()
	h := NewIntakeHandler(idem, rt)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(body))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("got %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	var resp acceptedResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if resp.Status != "RECEIVED" {
		t.Fatalf("status=%q", resp.Status)
	}
	if rt.distinctStarts() != 1 {
		t.Fatalf("want 1 workflow start, got %d", rt.distinctStarts())
	}
}

// The bug the blunt gate induced: on Start failure the claim MUST be released,
// or the key is poisoned and the payment is lost on retry.
func TestStartFailureReleasesClaimSoRetrySucceeds(t *testing.T) {
	idem, rt := newFakeIdem(), newFakeRuntime()
	rt.failAll = true
	h := NewIntakeHandler(idem, rt)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(body))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", rec.Code)
	}
	if _, claimed := idem.claimed["k-1"]; claimed {
		t.Fatal("claim left poisoned after Start failure — payment would be lost")
	}

	// Runtime recovers; retry must now succeed (not replay an empty body).
	rt.failAll = false
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, post(body))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("retry got %d, want 202", rec2.Code)
	}
}

// Same key, different payload must be rejected, never silently replayed.
func TestReplayRejectsMismatchedPayload(t *testing.T) {
	idem, rt := newFakeIdem(), newFakeRuntime()
	h := NewIntakeHandler(idem, rt)

	h.ServeHTTP(httptest.NewRecorder(), post(body))
	different := `{"idempotency_key":"k-1","rail":"fps","amount_minor":999999,"currency":"HKD","debtor_account":"a","beneficiary":"b"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(different))
	if rec.Code != http.StatusConflict {
		t.Fatalf("got %d, want 409 on payload mismatch", rec.Code)
	}
}

// Identical retry replays the stored outcome verbatim, exactly one workflow.
func TestIdenticalRetryReplaysAndStartsOnce(t *testing.T) {
	idem, rt := newFakeIdem(), newFakeRuntime()
	h := NewIntakeHandler(idem, rt)
	r1 := httptest.NewRecorder()
	h.ServeHTTP(r1, post(body))
	r2 := httptest.NewRecorder()
	h.ServeHTTP(r2, post(body))
	if r2.Code != http.StatusAccepted || r1.Body.String() != r2.Body.String() {
		t.Fatalf("replay not identical: %q vs %q (code %d)", r1.Body.String(), r2.Body.String(), r2.Code)
	}
	if rt.distinctStarts() != 1 {
		t.Fatalf("want exactly 1 workflow, got %d", rt.distinctStarts())
	}
}

// Concurrent identical requests → exactly one workflow start.
func TestConcurrentSameKeyStartsOnce(t *testing.T) {
	idem, rt := newFakeIdem(), newFakeRuntime()
	h := NewIntakeHandler(idem, rt)
	const n = 50
	var wg sync.WaitGroup
	var accepted int64
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, post(body))
			if rec.Code == http.StatusAccepted {
				atomic.AddInt64(&accepted, 1)
			}
		}()
	}
	wg.Wait()
	if rt.distinctStarts() != 1 {
		t.Fatalf("DOUBLE PAYMENT RISK: %d distinct workflow starts for one key", rt.distinctStarts())
	}
}

func TestRejectsBadMethodAndBody(t *testing.T) {
	h := NewIntakeHandler(newFakeIdem(), newFakeRuntime())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("method: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, post(`{bad`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("badjson: %d", rec.Code)
	}
}

func TestFailClosedOnStoreError(t *testing.T) {
	idem, rt := newFakeIdem(), newFakeRuntime()
	idem.failNext = true
	h := NewIntakeHandler(idem, rt)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(body))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", rec.Code)
	}
	if rt.distinctStarts() != 0 {
		t.Fatal("started workflow despite idempotency store error (fail-open)")
	}
}
