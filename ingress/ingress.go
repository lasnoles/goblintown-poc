// Package ingress implements the hardened, low-latency entry path for a
// multi-rail payment gateway (cards / RTP / stablecoin).
//
// Architectural guarantees enforced here:
//   - Idempotency First:   atomic SetNX claim before any state mutation.
//   - Distributed Consistency: Outbox pattern — the intent and its event are
//     persisted in ONE atomic store call. No direct broker write lives on the
//     request path, so a broker outage can never drop an accepted payment.
//   - Asynchronous Separation: the handler never blocks on a banking rail. It
//     persists state, enqueues the outbox event, and returns 202 Accepted.
//   - Fail-closed: any cache/store uncertainty returns 503 (never a silent
//     duplicate).
package ingress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// maxBodyBytes bounds the request body to neutralise unbounded-read DoS.
const maxBodyBytes = 1 << 16 // 64 KiB

// ingressTimeout caps the time the request path may spend on downstream I/O,
// protecting the <50ms ingress budget. Derived from the request context so a
// client disconnect cancels work immediately.
const ingressTimeout = 40 * time.Millisecond

// idempotencyTTL is how long a completed response is replayable.
const idempotencyTTL = 24 * time.Hour

// ---------------------------------------------------------------------------
// Domain types
// ---------------------------------------------------------------------------

// Rail enumerates the supported settlement lanes.
type Rail string

const (
	RailCard       Rail = "card"
	RailRTP        Rail = "rtp"
	RailStablecoin Rail = "stablecoin"
)

// PaymentRequest is the client-supplied intent.
type PaymentRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	Rail           Rail   `json:"rail"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	DestRef        string `json:"dest_ref"`
}

// AcceptedResponse is the canonical 202 body. It is marshalled once and cached
// verbatim so replays are byte-identical.
type AcceptedResponse struct {
	PaymentID string `json:"payment_id"`
	Status    string `json:"status"`
	Rail      Rail   `json:"rail"`
}

// OutboxEvent is the durable record a separate relay publishes to the broker.
// It lives in the same store (and ideally the same transaction) as the intent.
type OutboxEvent struct {
	Topic     string          `json:"topic"`
	Key       string          `json:"key"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// ---------------------------------------------------------------------------
// Collaborator interfaces (no concrete infra dependency)
// ---------------------------------------------------------------------------

// IdempotencyStore is an atomic key/value cache (Redis / Aerospike).
type IdempotencyStore interface {
	// SetNX atomically sets key=value with ttl only if key is absent.
	// Returns true if THIS caller won the claim, false if the key already
	// existed. A non-nil error means the result is unknown — callers MUST
	// fail closed.
	SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	// Get returns (value, found, error). A non-nil error is fail-closed.
	Get(ctx context.Context, key string) (string, bool, error)
	// Del releases a claim (used to roll back a half-applied request).
	Del(ctx context.Context, key string) error
}

// IntentStore persists the payment intent and its outbox event atomically.
// A real implementation wraps both writes in a single ACID transaction
// (Spanner / CockroachDB) so they commit or fail together.
type IntentStore interface {
	SaveIntentWithOutbox(ctx context.Context, intent AcceptedResponse, req PaymentRequest, event OutboxEvent) error
}

// ---------------------------------------------------------------------------
// Rail routing — Strategy Pattern
// ---------------------------------------------------------------------------

// RailStrategy validates a request for one lane and names its outbox topic.
type RailStrategy interface {
	Validate(req PaymentRequest) error
	Topic() string
}

type cardStrategy struct{}

func (cardStrategy) Topic() string { return "payment.intents.card" }
func (cardStrategy) Validate(req PaymentRequest) error {
	if req.AmountMinor <= 0 {
		return errors.New("card: amount_minor must be positive")
	}
	if req.Currency == "" {
		return errors.New("card: currency required")
	}
	return nil
}

type rtpStrategy struct{}

func (rtpStrategy) Topic() string { return "payment.intents.rtp" }
func (rtpStrategy) Validate(req PaymentRequest) error {
	if req.AmountMinor <= 0 {
		return errors.New("rtp: amount_minor must be positive")
	}
	if req.DestRef == "" {
		return errors.New("rtp: dest_ref (account) required")
	}
	return nil
}

type stablecoinStrategy struct{}

func (stablecoinStrategy) Topic() string { return "payment.intents.stablecoin" }
func (stablecoinStrategy) Validate(req PaymentRequest) error {
	if req.AmountMinor <= 0 {
		return errors.New("stablecoin: amount_minor must be positive")
	}
	if req.DestRef == "" {
		return errors.New("stablecoin: dest_ref (wallet) required")
	}
	return nil
}

func defaultRailRouter() map[Rail]RailStrategy {
	return map[Rail]RailStrategy{
		RailCard:       cardStrategy{},
		RailRTP:        rtpStrategy{},
		RailStablecoin: stablecoinStrategy{},
	}
}

// ---------------------------------------------------------------------------
// Handler
// ---------------------------------------------------------------------------

// IngressHandler is safe for concurrent use: it holds no per-request mutable
// state, and all shared collaborators are accessed through their own
// concurrency-safe contracts.
type IngressHandler struct {
	idem    IdempotencyStore
	intents IntentStore
	router  map[Rail]RailStrategy
	now     func() time.Time         // injectable clock for tests
	newID   func() (string, error)   // injectable ID source for tests
}

func NewIngressHandler(idem IdempotencyStore, intents IntentStore) *IngressHandler {
	return &IngressHandler{
		idem:    idem,
		intents: intents,
		router:  defaultRailRouter(),
		now:     time.Now,
		newID:   newPaymentID,
	}
}

// ServeHTTP implements http.Handler so it composes with any mux/middleware.
func (h *IngressHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Bound the body BEFORE decoding (DoS guard).
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	var req PaymentRequest
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.IdempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "idempotency_key required")
		return
	}

	strategy, ok := h.router[req.Rail]
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported rail %q", req.Rail))
		return
	}
	if err := strategy.Validate(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Derive a bounded, cancellable context from the request.
	ctx, cancel := context.WithTimeout(r.Context(), ingressTimeout)
	defer cancel()

	// Pre-build the canonical response so the claim value and the replay value
	// are byte-identical, and so we marshal exactly once.
	paymentID, err := h.newID()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "id generation failed")
		return
	}
	resp := AcceptedResponse{PaymentID: paymentID, Status: "accepted", Rail: req.Rail}
	respBytes, err := json.Marshal(resp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encoding error")
		return
	}

	// (1) Atomic idempotency claim. SetNX collapses check-then-act into one op,
	// neutralising the concurrent-duplicate race.
	won, err := h.idem.SetNX(ctx, idemCacheKey(req.IdempotencyKey), string(respBytes), idempotencyTTL)
	if err != nil {
		// Fail closed: never proceed without a definitive idempotency result.
		writeUnavailable(w, "idempotency store unavailable")
		return
	}
	if !won {
		// Key already claimed → replay the stored response.
		stored, found, gerr := h.idem.Get(ctx, idemCacheKey(req.IdempotencyKey))
		if gerr != nil {
			writeUnavailable(w, "idempotency store unavailable")
			return
		}
		if !found {
			// Race: claim expired between SetNX and Get. Safe to treat as conflict.
			writeError(w, http.StatusConflict, "idempotency key in progress")
			return
		}
		writeAccepted(w, []byte(stored))
		return
	}

	// (2) Persist intent + outbox event ATOMICALLY. No broker write here — a
	// relay drains the outbox. This is what makes the accept durable.
	event := OutboxEvent{
		Topic:     strategy.Topic(),
		Key:       paymentID,
		Payload:   json.RawMessage(respBytes),
		CreatedAt: h.now(),
	}
	if err := h.intents.SaveIntentWithOutbox(ctx, resp, req, event); err != nil {
		// Roll back the idempotency claim so the client can safely retry.
		// Best-effort: use a detached context so a cancelled request still cleans up.
		delCtx, delCancel := context.WithTimeout(context.Background(), ingressTimeout)
		_ = h.idem.Del(delCtx, idemCacheKey(req.IdempotencyKey))
		delCancel()
		writeUnavailable(w, "intent store unavailable")
		return
	}

	// (3) Instantly return 202. Settlement happens asynchronously off the outbox.
	writeAccepted(w, respBytes)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func idemCacheKey(k string) string { return "idem:payment:" + k }

func newPaymentID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	dst := make([]byte, 36)
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return "pay_" + string(dst), nil
}

func writeAccepted(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write(body)
}

func writeUnavailable(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusServiceUnavailable, msg)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: msg})
}
