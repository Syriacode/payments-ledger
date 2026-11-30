# payments-ledger

A double-entry payments ledger API in Go with idempotency keys and Postgres.

Part of my [learning roadmap](https://github.com/Syriacode/Mini-Blockchain/blob/main/ROADMAP.md).

| | |
|---|---|
| Language | go |
| Claude Code technique practiced | **MCP server** (connect Claude Code to Postgres) |

## Run it

You need Go, Docker Desktop and a POSIX shell (Git Bash on Windows).

```bash
docker compose up -d              # Postgres 17 on 127.0.0.1:5434
go run .                          # http://localhost:8080
go test -count=1 ./...            # -count=1: don't reuse cached results
go vet ./...
gofmt -l .
```

`DATABASE_URL` and `ADDR` override the defaults. The tests write test accounts into the same
database. Without Postgres the database tests are skipped on your PC and fail in CI.

### Try it

With the server running, in a second shell:

```bash
curl -s -X POST localhost:8080/accounts -d '{"name": "alice"}'
curl -s -X POST localhost:8080/accounts -d '{"name": "bob"}'

A=2   # use the ids the two commands printed
B=3

# Deposit 100.00 into alice from "external" (id 1 on a fresh database): 201
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: deposit-1" -d "{\"from\": 1, \"to\": $A, \"amount\": 10000}"
# Alice pays bob 25.00: 201
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: pay-bob-1" -d "{\"from\": $A, \"to\": $B, \"amount\": 2500}"
# The same again: 200, Idempotent-Replayed: true, no money moves
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: pay-bob-1" -d "{\"from\": $A, \"to\": $B, \"amount\": 2500}"
# Same key, different amount: 422
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: pay-bob-1" -d "{\"from\": $A, \"to\": $B, \"amount\": 9000}"
# No key: 400
curl -s -i -X POST localhost:8080/transfers -d "{\"from\": $A, \"to\": $B, \"amount\": 2500}"
# More than bob has: 409
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: too-much" -d "{\"from\": $B, \"to\": $A, \"amount\": 999999}"
# 7500 and 2500
curl -s localhost:8080/accounts/$A/balance; curl -s localhost:8080/accounts/$B/balance
```

Account names and idempotency keys are remembered. To run the example again, use new names and new
keys, or reset the database with `docker compose down -v && docker compose up -d` (deletes all data).

## API

| Route | Success |
|---|---|
| `POST /accounts` `{"name"}` | 201 `{"id", "name"}` |
| `GET /accounts/{id}/balance` | 200 `{"account", "balance"}` |
| `POST /transfers` `{"from", "to", "amount"}` + `Idempotency-Key` header | 201, or 200 with `Idempotent-Replayed: true` |

| Error status | When |
|---|---|
| 400 | missing key, amount not above zero, same account, invalid JSON, invalid account id, empty name |
| 404 | account not found |
| 409 | insufficient funds, name already taken |
| 422 | key already used for a different request |
| 500 | anything else. The client gets only `internal error`; details go to the server log |

## Design decisions

- **Integer cents.** Amounts are `int64` cents, because floats can't hold most decimal fractions.
- **Double-entry.** A transfer writes two entries that add up to zero. A balance is the sum of an
  account's entries, so there's no stored balance to drift out of step. Only `external`, the source
  of outside money, may go negative.
- **One database transaction per transfer.** Lock, claim the key, check the balance, write the
  entries, commit. All of it happens or none of it does.
- **Locks in id order.** `SELECT ... ORDER BY id FOR UPDATE` on both accounts. Spenders of the same
  account take turns, and opposite transfers (A→B and B→A) can't deadlock on these locks.
- **Idempotency keys with a request hash.** The key is `UNIQUE` on the transfer row, in the same
  transaction as the money. The SHA-256 of `from|to|amount` tells a retry (replay it) from a reused
  key (refuse it). The key is checked before the balance, so a retry succeeds even after the money
  is spent.
- **Status codes** tell the client what to do: fix the request (400, 404, 422), accept that it
  can't happen now (409), or retry with the same key (500).
- **A small interface for the HTTP layer.** Handlers depend on `Ledger`, so their tests need no
  database.

## Read-only MCP access for Claude Code

[Postgres MCP Pro](https://github.com/crystaldba/postgres-mcp) lets Claude Code query the ledger.
With the database running:

```bash
docker compose exec -T db psql -U ledger -d ledger < db/reader.sql   # again after "down -v"
docker pull crystaldba/postgres-mcp
claude mcp add --env DATABASE_URI=postgresql://ledger_reader:reader@localhost:5434/ledger --transport stdio ledgerdb -- docker run -i --rm -e DATABASE_URI crystaldba/postgres-mcp --access-mode=restricted
claude mcp list
```

The password is for local development only. Two walls keep it read-only:

1. **The server:** `--access-mode=restricted` validates SQL and refuses writes.
2. **Postgres:** `ledger_reader` has `SELECT` on the ledger tables and no write rights on them, so
   the database refuses a write even if the server lets it through.

`.claude/settings.json` lets Claude Code run `list_objects`, `get_object_details` and
`execute_sql` without asking.

## Known limitations

- No migrations: after a schema change the dev database is reset.
- Idempotency keys never expire.
- Failed transfers don't store their key, so a retry runs again (and can succeed later).
- No authentication or authorization: anyone who can reach the server can move money.
- One currency.
- The only information about an account holder is the account's name.
- Zero-sum and append-only are guaranteed by the application code, not by database constraints or
  permissions: the `ledger` user could update or delete rows.
- `ledger_reader` can still create temporary tables, which Postgres allows by default.

## How I used Claude Code

### What I delegated

### What I reviewed

### A bug I caught

### Something I changed by hand

### What I'd do differently
