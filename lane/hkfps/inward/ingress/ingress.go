// Package inwardingress receives inbound pacs.008 messages from HKICL clearing.
//
// Troll-hardened CMP-4. The Goblin draft passed gates but dropped the
// idem.Release on a failed workflow Start (the factory's blunt `.Release(`
// gate had flagged it) — leaving the UETR claim poisoned so a retransmit could
// never be processed. Restored here. No money moves on this path.
package inwardingress

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
	"github.com/goblinetown/payment-engine/lane/durable"
)

const (
	maxBody       = 1 << 18 // 256 KiB
	inwardTimeout = 2 * time.Second
	idemTTL       = 72 * time.Hour
)

// InwardIngress handles inbound pacs.008 messages. Safe for concurrent use.
type InwardIngress struct {
	iso  kernel.ISO20022
	idem kernel.IdempotencyStore
	rt   durable.Runtime
}

func NewInwardIngress(iso kernel.ISO20022, idem kernel.IdempotencyStore, rt durable.Runtime) *InwardIngress {
	return &InwardIngress{iso: iso, idem: idem, rt: rt}
}

func (h *InwardIngress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), inwardTimeout)
	defer cancel()

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	msg, err := h.iso.Parse(ctx, raw)
	if err != nil {
		http.Error(w, "invalid message", http.StatusBadRequest)
		return
	}

	key := "inward:" + msg.UETR
	sum := sha256.Sum256(raw)
	hash := sum[:]

	won, prior, priorHash, err := h.idem.Claim(ctx, key, hash, idemTTL)
	if err != nil {
		// Fail closed.
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	if won {
		if err := h.rt.Start(ctx, "InwardDecision", msg.UETR, raw); err != nil {
			// Release the claim so a retransmit can be processed — without this
			// the UETR is poisoned and the inward payment is wedged forever.
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), inwardTimeout)
			_ = h.idem.Release(releaseCtx, key)
			releaseCancel()
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"uetr":"` + msg.UETR + `","status":"RECEIVED"}`))
		return
	}

	// Retransmit: replay the stored pacs.002 ONLY if the payload is byte-identical.
	if !bytes.Equal(hash, priorHash) {
		http.Error(w, "retransmit payload mismatch", http.StatusUnprocessableEntity)
		return
	}
	if len(prior) == 0 {
		// Claimed but decision still in flight.
		http.Error(w, "in progress", http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(prior)
}
