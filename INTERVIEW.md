# Interview questions: payments-ledger

## Q1. Why does a ledger store entries instead of a balance column, and what invariant does double-entry give you?

Answer: A balance column tells you the current number but not how it got there, and one wrong update
destroys the evidence. I store entries: one signed line per account per transfer. A balance is the
sum of an account's entries, so there's only one source of truth and a full history.

The invariant is that every transfer's entries add up to zero, so all entries in the ledger add up
to zero. Money moves between accounts but isn't created or destroyed. Outside money comes from a
special `external` account, which is allowed to go negative.

In my project one function builds the pair of entries, both are written in one transaction, and a
test checks the whole database. The database itself doesn't enforce the sum. The cost of this design
is that summing gets slower as history grows, which I'd solve with a balance snapshot updated in the
same transaction.

## Q2. Two requests try to spend the same $30 at the same moment. What happens in your code, and how do you avoid deadlocks?

Answer: Say Alice has 3000 cents and two payments of 2500 arrive together, with different keys. Each
runs in its own transaction, and each first locks both accounts with `SELECT ... FOR UPDATE`. One
gets the lock. It inserts its transfer row, sees a balance of 3000, writes the two entries and
commits.

The other has been waiting at the lock. When it continues, it reads the balance with a new query.
Postgres's default isolation level, read committed, lets that query see the first payment, so it
finds 500, returns insufficient funds, and rolls back, including its transfer row. The client gets
409. The balance check has to come after the lock; before it, both could see 3000.

For deadlocks, every transfer locks accounts in id order, lowest first. Without that, a payment
A to B and a payment B to A could each hold one account and wait for the other. With a single order,
one simply waits. A test starts 20 payments at once against a balance that covers five, and checks
that exactly five succeed.

## Q3. What is an idempotency key, why store a request hash with it, and what happens when ten retries with the same key arrive at once?

Answer: It's an id the client creates for one payment it intends to make, and sends again on every
retry. If a reply gets lost, retrying with the same key can't charge twice. I store it in a unique
column on the transfer row, in the same transaction as the money, so the two can't disagree.

The request hash is a SHA-256 of sender, receiver and amount. A known key with the same hash is a
retry, so I return the original transfer with 200. A known key with a different hash is a client
bug, so I refuse it with 422.

With ten at once, they queue on the account locks. The first inserts the row and commits. For each
of the others, `INSERT ... ON CONFLICT DO NOTHING` returns no row, so it loads the stored transfer
and replays it. The result is one 201, nine 200s and one movement of money. The unique index would
protect this even without the row lock, because a conflicting insert waits for the first one to
finish.

## Q4. You gave an AI assistant access to your database. How did you make sure it can't change anything?

Answer: I used two independent layers. First, the MCP server runs in restricted mode, which
validates SQL and refuses writes. Second, it logs in as a Postgres user that has `SELECT` on the
three tables and no write rights on them. The first layer is code that parses SQL and could have a
bug; the second is enforced by Postgres whatever SQL arrives.

I tested the first by asking the assistant to insert a row, directly and after a `COMMIT;`. Both
were rejected by the server, and I checked the database to see that no row existed.

This was a local development database. For production I wouldn't connect it to the primary. I'd use
a replica or a masked copy, because read access is a risk too: whatever it reads goes into the
model's context. I'd also revoke default rights such as temporary tables, limit query time, keep the
password in a secret store and log every query.

## Q5. Design a payments ledger for 1 million transfers a day with multiple currencies and an audit requirement.

Answer: A million a day is about 12 per second on average. I'd design for peaks of ten times that or
more, which one well-sized Postgres primary can be tested against before reaching for anything
distributed.

- **Data:** append-only entries, amounts as integers in each currency's minor unit, and a currency
  on every account. Entries must add up to zero per currency.
- **Currency exchange:** no direct cross-currency transfer. An exchange is two balanced pairs of
  entries through FX accounts, one per currency, with the rate recorded.
- **Correctness:** one transaction per transfer, row locks in id order, and idempotency keys with an
  expiry, kept in their own table and written in the same transaction.
- **Speed:** a balances table updated in the same transaction, and entries partitioned by date. Very
  busy accounts, such as the external one, get split into sub-accounts so everything doesn't queue
  on one row.
- **Reads:** replicas for balance display and reports. Spending decisions read the primary, because
  replicas lag.
- **Audit:** the application can't update or delete entries, mistakes are fixed with reversing
  entries, and each transfer records who asked, when, and the request id.
- **Checks:** a nightly reconciliation that entries sum to zero, balances match entries, and totals
  match the bank's statements.
- **Downstream:** events written to an outbox table in the same transaction and published after
  commit.
- **Operations:** managed Postgres with versioned migrations, backups with point-in-time recovery,
  and authentication on the API.
