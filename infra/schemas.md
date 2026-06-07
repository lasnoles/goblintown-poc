# Supporting Infrastructure Schemas — Payment Ingress

These back the hardened `ingress` package. The handler depends only on the
`IdempotencyStore` and `IntentStore` interfaces; these are the production wirings.

## 1. Redis / Aerospike — idempotency layer (Guardrail #1)

Atomic claim is `SET key value NX PX <ttl>` — the single op behind `SetNX`.

| Field        | Value                                   |
|--------------|-----------------------------------------|
| Key pattern  | `idem:payment:<idempotency_key>`        |
| Value        | canonical 202 JSON body (replayed verbatim) |
| Write op     | `SET ... NX PX 86400000` (24h)          |
| Replay read  | `GET idem:payment:<key>`                |
| Rollback     | `DEL idem:payment:<key>` on store failure |

Redis CLI equivalent:
```
SET idem:payment:abc-123 '{"payment_id":"pay_...","status":"accepted","rail":"card"}' NX PX 86400000
```

## 2. Kafka — outbox relay topics (Guardrail #4)

The handler never produces directly. A relay (e.g. Debezium CDC or a polling
publisher) drains the `outbox` table and produces to these topics.

```
payment.intents.card        partitions=12 replication=3 min.insync.replicas=2
payment.intents.rtp         partitions=12 replication=3 min.insync.replicas=2
payment.intents.stablecoin  partitions=12 replication=3 min.insync.replicas=2
```
- Partition key = `payment_id` (ordering per payment).
- Producer: `acks=all`, `enable.idempotence=true`.

## 3. SQL migration — intent + outbox (one atomic transaction, Guardrail #2/#3)

`SaveIntentWithOutbox` must commit both rows in ONE transaction.

```sql
-- 0001_payment_intents.sql
CREATE TABLE payment_intents (
    payment_id      TEXT PRIMARY KEY,
    idempotency_key TEXT NOT NULL UNIQUE,
    rail            TEXT NOT NULL CHECK (rail IN ('card','rtp','stablecoin')),
    amount_minor    BIGINT NOT NULL CHECK (amount_minor > 0),
    currency        TEXT NOT NULL,
    dest_ref        TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'accepted',
    version         BIGINT NOT NULL DEFAULT 0,   -- OCC / CAS counter (Guardrail #3)
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 0002_outbox.sql  (transactional outbox; relay sets published_at)
CREATE TABLE outbox (
    id           BIGSERIAL PRIMARY KEY,
    topic        TEXT NOT NULL,
    msg_key      TEXT NOT NULL,
    payload      JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ
);
CREATE INDEX outbox_unpublished ON outbox (created_at) WHERE published_at IS NULL;
```

Ledger balance updates elsewhere use OCC:
```sql
UPDATE ledger_balances SET balance = balance - $amt, version = version + 1
WHERE account = $acct AND version = $expected_version;   -- 0 rows => retry (CAS miss)
```
