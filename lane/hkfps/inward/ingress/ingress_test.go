package inwardingress

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

type fakeIdem struct {
	mu      sync.Mutex
	claimed map[string][]byte
	outcome map[string][]byte
	failNow bool
}

func newFakeIdem() *fakeIdem {
	return &fakeIdem{claimed: map[string][]byte{}, outcome: map[string][]byte{}}
}
func (f *fakeIdem) Claim(_ context.Context, k string, hash []byte, _ time.Duration) (bool, []byte, []byte, error) {
	if f.failNow {
		return false, nil, nil, errors.New("store down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ph, ok := f.claimed[k]; ok {
		return false, f.outcome[k], ph, nil
	}
	f.claimed[k] = hash
	return true, nil, nil, nil
}
func (f *fakeIdem) Complete(_ context.Context, k string, o []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outcome[k] = o
	return nil
}
func (f *fakeIdem) Release(_ context.Context, k string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.claimed, k)
	return nil
}

type fakeRT struct {
	failAll bool
	starts  int
}

func (r *fakeRT) Engine() durable.Engine                       { return durable.EngineFSM }
func (r *fakeRT) Register(string, durable.WorkflowFunc)        {}
func (r *fakeRT) Send(context.Context, string, string, []byte) error { return nil }
func (r *fakeRT) Start(_ context.Context, _, _ string, _ []byte) error {
	if r.failAll {
		return errors.New("runtime down")
	}
	r.starts++
	return nil
}

type fakeISO struct{ uetr string }

func (f fakeISO) Build(context.Context, kernel.MsgKind, map[string]string) (kernel.ISOMessage, error) {
	return kernel.ISOMessage{}, nil
}
func (f fakeISO) Parse(context.Context, []byte) (kernel.ISOMessage, error) {
	return kernel.ISOMessage{Kind: kernel.Pacs008, UETR: f.uetr}, nil
}
func (f fakeISO) Profile() map[kernel.MsgKind]string { return nil }

func post(b string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/internal/hkicl/pacs008", strings.NewReader(b))
}

func TestNewMessageStartsWorkflow(t *testing.T) {
	idem, rt := newFakeIdem(), &fakeRT{}
	h := NewInwardIngress(fakeISO{uetr: "u1"}, idem, rt)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(`<pacs008/>`))
	if rec.Code != http.StatusAccepted || rt.starts != 1 {
		t.Fatalf("code=%d starts=%d", rec.Code, rt.starts)
	}
}

// The bug: on Start failure the claim MUST be released so a retransmit works.
func TestStartFailureReleasesClaim(t *testing.T) {
	idem := newFakeIdem()
	rt := &fakeRT{failAll: true}
	h := NewInwardIngress(fakeISO{uetr: "u1"}, idem, rt)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(`<pacs008/>`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d want 503", rec.Code)
	}
	if _, stuck := idem.claimed["inward:u1"]; stuck {
		t.Fatal("claim left poisoned after Start failure — UETR wedged")
	}

	// Retransmit after recovery must now succeed.
	rt.failAll = false
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, post(`<pacs008/>`))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("retry code=%d want 202", rec2.Code)
	}
}

func TestRetransmitMismatchRejected(t *testing.T) {
	idem, rt := newFakeIdem(), &fakeRT{}
	h := NewInwardIngress(fakeISO{uetr: "u1"}, idem, rt)
	h.ServeHTTP(httptest.NewRecorder(), post(`<pacs008>A</pacs008>`))
	// same UETR (fakeISO fixes it) but different bytes
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(`<pacs008>DIFFERENT</pacs008>`))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("code=%d want 422", rec.Code)
	}
}

func TestRetransmitInFlightConflict(t *testing.T) {
	idem, rt := newFakeIdem(), &fakeRT{}
	h := NewInwardIngress(fakeISO{uetr: "u1"}, idem, rt)
	h.ServeHTTP(httptest.NewRecorder(), post(`<pacs008/>`)) // claimed, no outcome recorded
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(`<pacs008/>`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("code=%d want 409", rec.Code)
	}
}

func TestFailClosedOnStoreError(t *testing.T) {
	idem, rt := newFakeIdem(), &fakeRT{}
	idem.failNow = true
	h := NewInwardIngress(fakeISO{uetr: "u1"}, idem, rt)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, post(`<pacs008/>`))
	if rec.Code != http.StatusServiceUnavailable || rt.starts != 0 {
		t.Fatalf("code=%d starts=%d (fail-open?)", rec.Code, rt.starts)
	}
}
