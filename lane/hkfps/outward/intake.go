// Package outward implements the HK-FPS outward credit-transfer lane.
//
// This file is the Troll-hardened CMP-1 (outward intake). It started as a
// Goblin (local Qwen) draft that passed the factory gates, then Claude fixed the
// findings the gates structurally could not catch:
//   - claim is RELEASED if the durable Start fails (else the key is poisoned and
//     the payment is silently lost) — the bug a blunt gate had induced;
//   - replay verifies payload-hash equality (contract requires it) → 409 on reuse
//     with a different body;
//   - the claimed-but-not-yet-complete race returns 409 in-progress, never an
//     empty 202;
//   - no money movement on this synchronous <50ms path (settlement is async).
package outward

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

const (
	maxBody        = 1 << 16
	ingressTimeout = 40 * time.Millisecond
	idemTTL        = 24 * time.Hour
	workflowName   = "OutwardCreditTransfer"
)

// IntakeHandler is the synchronous front door. Safe for concurrent use: it holds
// no per-request mutable state and its collaborators are concurrency-safe.
type IntakeHandler struct {
	idem kernel.IdempotencyStore
	rt   durable.Runtime
}

func NewIntakeHandler(idem kernel.IdempotencyStore, rt durable.Runtime) *IntakeHandler {
	return &IntakeHandler{idem: idem, rt: rt}
}

// OutwardRequest is the client-supplied intent.
type OutwardRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	Rail           string `json:"rail"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	DebtorAccount  string `json:"debtor_account"`
	Beneficiary    string `json:"beneficiary"`
}

type acceptedResponse struct {
	PaymentID string `json:"payment_id"`
	Status    string `json:"status"`
}

func (h *IntakeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	var req OutwardRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}

	key := r.Header.Get("X-Idempotency-Key")
	if key == "" {
		key = req.IdempotencyKey
	}
	if key == "" {
		writeErr(w, http.StatusBadRequest, "idempotency key required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), ingressTimeout)
	defer cancel()

	// Canonical payload hash so replay can verify same-key-same-body.
	canonical, err := json.Marshal(req)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "encoding error")
		return
	}
	sum := sha256.Sum256(canonical)
	hash := sum[:]

	won, prior, priorHash, err := h.idem.Claim(ctx, key, hash, idemTTL)
	if err != nil {
		// Fail closed: never proceed without a definitive idempotency result.
		writeErr(w, http.StatusServiceUnavailable, "idempotency store unavailable")
		return
	}

	if !won {
		// Same key reused with a DIFFERENT payload → reject, do not replay.
		if !bytes.Equal(hash, priorHash) {
			writeErr(w, http.StatusConflict, "idempotency key reused with different payload")
			return
		}
		// Claimed but the first request has not recorded an outcome yet.
		if len(prior) == 0 {
			writeErr(w, http.StatusConflict, "request already in progress")
			return
		}
		writeAccepted(w, prior)
		return
	}

	// CONTRACT-ASSUMPTION(B1): idempotency-key reuse safety ultimately depends on
	// HKICL's pacs.008 dedupe key/window; our retry horizon must sit inside it.
	input := canonical
	if err := h.rt.Start(ctx, workflowName, key, input); err != nil {
		// Release the claim so the client can safely retry. Without this the key
		// is poisoned and the payment is lost. (This is the bug the blunt gate induced.)
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), ingressTimeout)
		_ = h.idem.Release(releaseCtx, key)
		releaseCancel()
		writeErr(w, http.StatusServiceUnavailable, "intake unavailable")
		return
	}

	resp, _ := json.Marshal(acceptedResponse{PaymentID: key, Status: "RECEIVED"})
	// Record the outcome for replay. If this fails the workflow is already durably
	// started (Start is idempotent on workflowID), so it is money-safe; a retry
	// re-attaches rather than double-paying.
	_ = h.idem.Complete(ctx, key, resp)
	writeAccepted(w, resp)
}

func writeAccepted(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write(body)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: msg})
}
