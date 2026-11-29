# Phase 3 Sun — Payments ledger API in Go (step-by-step guide)

> Read the **Project overview** first, on its own, before you open a terminal. It teaches today's ideas with small
> examples you can work out on paper, and it has a **Go crash course** (section 3) written for someone who knows
> Python well and Go very little. The steps start at Step 0.
>
> **Two days.** **Part A** (Sun Nov 29, Steps 0–2, about 2.5 hours): a new repo, Postgres in Docker, the
> double-entry function you type by hand, and a Postgres store that moves money safely, with tests and green CI.
> **Part B** (Mon Nov 30, Steps 3–5, about 2.5 hours): idempotency keys (a retry never pays twice), Claude Code
> reading your database through a **read-only MCP server**, and a small HTTP API, README and interview questions.
> On day 2, re-read this overview and answer **Check your understanding** at the end **before** you start Part B.
>
> Size cap: 6 steps, one function you type by hand (`NewEntries()`), one big idea (**payment correctness**). The
> guide is a bit longer than 700 lines because of the Go crash course you asked for.

---

## Project overview

### 1. What this project is and why it matters

A **ledger** is the record of where money is. Every payment company (Stripe, Coinbase, your bank) has one at its
center, and it has two jobs that sound easy and aren't:

1. **Money is never created or lost by accident.** If Alice pays Bob $25, Alice has exactly $25 less and Bob
   exactly $25 more, even if the server crashes halfway.
2. **A payment happens exactly once.** Phones lose signal, clients time out and retry. A retry must not charge
   Alice twice.

Today you build a small ledger service in **Go** with **Postgres**, the kind of backend that fintech job posts
(Coinbase Payments, Robinhood, Mastercard) ask about by name: *double-entry*, *idempotency*, *transactions*. It's
also the base for Dec 1 (load a customer's invoices into it), Dec 9 (the reserve service) and Phase 6 (the
Spring Boot port and Kafka events). No blockchain, no AI model, nothing that costs money.

**What you built before that helps (plain recap):**
- **Chain reader CLI (Week 1 Wed)** was your first Go: a `go.mod`, `go test`, `gofmt`, a function you typed by
  hand (`FormatETH`) and an **interface** so tests could use a fake chain. Today uses all of these again, and section 3
  re-explains each one.
- **Simple chain (Project 01)** kept balances by **replaying every transaction**, used a special sender `NETWORK`
  for new coins, and used floats for amounts (a "known simplification"). Today fixes that: integer cents, and a
  special account `external` for money coming in.
- **CourseMate (Nov 11 onward)** ran Postgres in `docker compose` on port 5433. The ledger gets its own Postgres on
  port **5434**, so both can run at once.
- **CourseMate MCP server (Nov 22)**: you *built* an MCP server. Today you *use* someone else's (for Postgres) and
  learn to make it safe.

### 2. The ideas you need today (work these on paper)

#### 2a. Money in integer cents

In Python, `0.1 + 0.2 == 0.30000000000000004`. Floats can't hold most decimal fractions exactly, so money in floats
slowly drifts. Payment systems store **integers in the smallest unit**: $25.00 is `2500` cents. Go's `int64` holds
up to about 9.2 × 10¹⁸ cents (92 quadrillion dollars), which is plenty.

#### 2b. Double-entry: every transfer is two entries that add up to zero

Instead of storing "Alice's balance = 75.00", the ledger stores **entries**: one line per account per transfer.
`+` is money in, `−` is money out. A balance is **the sum of that account's entries** (like replaying the chain
in Project 01).

Work this out on paper. Accounts: `1 external`, `2 alice`, `3 bob`.

```text
 transfer   what happened                   entry: account   amount     sum of this transfer
 #1         deposit $100 into alice          1 external    -10000
                                             2 alice       +10000            0
 #2         alice pays bob $25               2 alice        -2500
                                             3 bob          +2500            0

 balances:  external = -10000    alice = 10000 - 2500 = 7500    bob = 2500
 all entries together: -10000 + 10000 - 2500 + 2500 = 0
```

Two rules fall out of this, and your tests will check both:
- **Every transfer's entries add up to 0.** If they don't, money was created or destroyed.
- **All entries in the whole ledger add up to 0.** `external` is negative by exactly the money that came in from
  outside (a real bank would call it "cash at bank"). Only `external` may go below zero; everyone else gets
  **insufficient funds**.

`NewEntries()`, the function you type, turns "alice pays bob 2500" into the two entries `{2, -2500}` and
`{3, +2500}`.

#### 2c. A database transaction: both entries, or neither

If the server crashes after writing alice's `-2500` but before bob's `+2500`, $25 vanishes. A Postgres
**transaction** makes several statements one unit:

```text
BEGIN
  INSERT transfer #2
  INSERT entry  alice -2500
  INSERT entry  bob   +2500
COMMIT      ← only now do other connections see any of it. Crash before this line = nothing happened.
```

`ROLLBACK` throws the whole unit away. In Go you'll write `defer tx.Rollback(ctx)` right after `Begin`: "if this
function returns early for any reason, undo everything". After a successful `Commit`, the rollback does nothing.

#### 2d. Two payments at the same moment: the race, and the lock

Alice has 3000 cents ($30). Two different payments of 2500 arrive at the same moment. Each one checks "is the
balance ≥ 2500?" before writing. **Without a lock:**

```text
 payment T1                              payment T2
 read alice's balance: 3000 ≥ 2500 ✓     read alice's balance: 3000 ≥ 2500 ✓   (T1 hasn't committed yet)
 write alice -2500, COMMIT               write alice -2500, COMMIT
 alice = 3000 - 2500 - 2500 = -2000  ✗  (an overdraft nobody allowed)
```

**With a row lock** (`SELECT ... FOR UPDATE` on alice's account row): the first transaction to lock the row wins;
the second **waits** until the first commits, then reads the new balance.

```text
 T1: lock alice, read 3000 ✓, write -2500, COMMIT (lock released)
 T2: ...waiting... lock alice, read 500 < 2500 ✗ → insufficient funds
 alice = 500 ✓
```

One more trap: **deadlock.** T1 (alice→bob) locks alice and then wants bob; T2 (bob→alice) locks bob and then wants
alice. Each waits for the other forever (Postgres notices and kills one). The fix is a rule: **always lock accounts
in id order** (lowest first). Then both lock alice (id 2) first, and one simply waits. In SQL that's one statement:
`SELECT ... FROM accounts WHERE id = ANY($1) ORDER BY id FOR UPDATE`.

#### 2e. Idempotency keys: a retry never pays twice

"Idempotent" means "doing it twice has the same effect as doing it once". The client makes up a unique
**idempotency key** for each payment it *means* to make, and sends the same key on every retry, in an HTTP
header: `Idempotency-Key: pay-bob-1`.

```text
 10:00:00  phone: POST /transfers   key pay-bob-1   {from 2, to 3, amount 2500}
 10:00:00  server: moves the money, COMMIT, sends "201 Created" ... the reply is lost (train enters a tunnel)
 10:00:05  phone: no answer, so it retries: the same request with the same key

 without keys:  a second transfer → alice 5000, bob 5000    ✗ charged twice
 with keys:     the server finds pay-bob-1 → sends back transfer #2 again, marked "replayed" → alice 7500 ✓
```

The server stores the key on the transfer row with a **UNIQUE** constraint (Postgres refuses a second row with the
same key, even when two requests race). It also stores a **request hash**, a fingerprint of what was asked:
`sha256("2|3|2500")` = `8b08c04f...`. Then there are exactly three cases:

| Key seen before? | Same request (hash)? | What the server does | HTTP status |
|---|---|---|---|
| no | — | make the transfer | `201 Created` |
| yes | yes (`8b08c04f...`) | **replay**: return the first transfer, move no money | `200 OK` + `Idempotent-Replayed: true` |
| yes | no (`2|3|9000` → `77a2ce46...`) | refuse: the client has a bug, reusing a key for another payment | `422` |

Why refuse the third case instead of making the new transfer? Because the client said "this key is *that*
payment". Doing something else under the same key would make retries unsafe again.

#### 2f. The order inside one transfer

Putting 2c, 2d and 2e together, one transfer is one Postgres transaction with these steps, in this order:

```text
BEGIN
 1. lock both account rows, in id order (FOR UPDATE)       → a missing account: "account not found"
 2. INSERT the transfer with its key ... ON CONFLICT DO NOTHING
      no row inserted? the key exists → compare hashes → replay (200) or refuse (422). Write nothing.
 3. check the sender's balance (skip for "external")        → too low: "insufficient funds", ROLLBACK
 4. INSERT the two entries from NewEntries()
COMMIT
```

Why is the replay check (2) **before** the balance check (3)? Think of the lost reply: alice had 3000, paid 2500,
now has 500. Her retry must get "here's your transfer", not "insufficient funds".

### 3. Go crash course (for this project only, compared with Python)

You'll see each of these in today's code. Don't memorize them now; come back here when a step points to one.

| # | Go | What it means | Python equivalent |
|---|---|---|---|
| G1 | `go.mod`, `module github.com/Syriacode/payments-ledger` | the project and its dependencies | `pyproject.toml` |
| G2 | `package ledger` at the top of every file in `ledger/` | **one folder = one package**; all its files share names | a Python package (folder with `__init__.py`) |
| G3 | `NewEntries` vs `replay` | **Capital first letter = public** (usable from other packages); lowercase = private. The compiler enforces it | `_replay` is only a convention in Python |
| G4 | `x := 5` / `var sum int64` | `:=` declares and assigns, type guessed; `var` declares with the **zero value** (`0`, `""`, `false`, `nil`) | `x = 5` |
| G5 | `type Entry struct { AccountID int64; Amount int64 }` | a record with fixed, typed fields | `@dataclass class Entry` |
| G6 | `` From int64 `json:"from"` `` | a **struct tag**: the JSON name for this field | Pydantic `Field(alias="from")` |
| G7 | `[]Entry{...}` / `map[int64]bool{}` | a **slice** (growable list) / a **map** | `list` / `dict` |
| G8 | `func NewEntries(req TransferRequest) ([]Entry, error)` | functions can return **several values**; the last is usually an `error` | `def new_entries(req) -> list[Entry]` that may `raise` |
| G9 | `if err != nil { return nil, err }` | Go has **no exceptions**. Every call that can fail returns an error, and you check it right there | `try/except`, but explicit at every call |
| G10 | `var ErrSameAccount = errors.New("...")` + `errors.Is(err, ErrSameAccount)` | a named error value, and the test "is this that error (maybe wrapped)?" | `class SameAccount(Exception)` + `except SameAccount` |
| G11 | `fmt.Errorf("create account %q: %w", name, err)` | add context to an error; `%w` **wraps** it so `errors.Is` still finds the original | `raise X from err` |
| G12 | `func (s *Store) Balance(...)` | a **method** on `Store`; `s` is like `self`. `*Store` is a **pointer**: the method works on the real Store, not a copy. `&Store{...}` makes one and gives its address | `def balance(self, ...)` |
| G13 | `type Ledger interface { Balance(...) ... }` | any type that **has these methods** fits, with no `implements` keyword. Tests pass a fake | duck typing, but checked by the compiler |
| G14 | `defer tx.Rollback(ctx)` | run this **when the function returns**, however it returns | `finally:` / `with` |
| G15 | `ctx context.Context` (first parameter) | carries a deadline and "cancel" through every call; the database driver stops waiting when the request is gone | no direct equivalent (a bit like `asyncio` cancellation) |
| G16 | `go func() { ... }()` + `sync.WaitGroup` | start a **goroutine** (a very cheap thread); `wg.Add(1)` before, `wg.Done()` at its end, `wg.Wait()` until all finish | `threading.Thread(...).start()` + `join()` |
| G17 | `for i := range 10` / `for _, e := range entries` | loop 0..9 / loop over a slice; `_` throws away the index | `for i in range(10)` / `for _, e in enumerate(entries)` |
| G18 | `func TestX(t *testing.T)` in `x_test.go`; `t.Errorf` (keep going) vs `t.Fatalf` (stop this test); `t.Run(name, ...)` | tests live next to the code; a **table-driven test** loops over cases, each a subtest | `pytest` + `@pytest.mark.parametrize` |
| G19 | `//go:embed schema.sql` above `var schema string` | the compiler puts the file's text into the variable | reading a package data file |
| G20 | `gofmt`, `go vet`, `go mod tidy` | the one official format; a bug-finder; tidy `go.mod` | `ruff format`, `ruff check`, `pip` |

**Two `go test` habits for today:** `go test ./...` means "every package in this folder and below". Go **caches**
test results and skips tests whose code didn't change, printing `(cached)`. Your tests read a database, which Go
can't see changing, so you'll run `go test -count=1 ./...` (`-count=1` = don't use the cache).

### 4. What we'll build (the parts and how they fit)

```text
 curl / any client ──HTTP──▶ server.go: newServer()  ── Ledger interface (G13) ──▶ ledger/store.go: Store
   POST /accounts             3 routes, status codes                                 Transfer(): 2f's steps
   POST /transfers (+key)                                                            uses ledger/entries.go:
   GET  /accounts/{id}/balance                                                         NewEntries()  ← you type it
                                                                                         │ pgx (Go Postgres driver)
                                                                                         ▼
                                           Postgres 17 in docker compose, 127.0.0.1:5434
                                           tables: accounts, transfers, entries (ledger/schema.sql)
                                                                                         ▲ login: ledger_reader
                                                                                         │ (SELECT only)
 Claude Code ──MCP over stdio──▶ postgres-mcp server in Docker, --access-mode=restricted ┘
```

The database (`ledger/schema.sql`, run by `Migrate()` at startup; you'll add two columns in Step 3):

```sql
accounts  (id BIGSERIAL PRIMARY KEY, name TEXT UNIQUE, allow_negative BOOLEAN DEFAULT false, created_at)
           -- one row inserted at startup: ('external', allow_negative = true)
transfers (id, idempotency_key TEXT UNIQUE, request_hash TEXT,           ← Step 3
           from_account → accounts, to_account → accounts, amount BIGINT CHECK (amount > 0), created_at)
entries   (id, transfer_id → transfers, account_id → accounts, amount BIGINT CHECK (amount <> 0), created_at)
```

`BIGSERIAL` = an `int64` id Postgres counts up by itself. `→ accounts` = a **foreign key** (`REFERENCES`): Postgres
refuses an entry for an account that doesn't exist. `CHECK` = a rule Postgres enforces on every row.

### 5. How we'll test it

- **Unit test, no database:** `NewEntries()` with the paper numbers from 2b (alice id 2, bob id 3, 2500 cents).
- **Integration tests against the real Postgres** in Docker: balances, overdraft refused, unknown account,
  every transfer adds up to 0, and in Part B: retries, a reused key, and **10 goroutines racing** (G16).
  Each test makes its own accounts with unique names, so tests never step on each other or on old data.
- **If Postgres isn't running on your PC, those tests are skipped** (with a message that says how to start it). In
  CI, where GitHub sets `CI=true`, they **fail** instead, so a missing database can never hide. CI starts its own
  Postgres as a **service container** next to the test job.
- **HTTP tests without a database:** `net/http/httptest` sends fake requests to the handlers, which talk to a
  **fake ledger** (G13). They check the status codes from 2e.
- **Break it on purpose** (Level up 2): remove `FOR UPDATE` and watch the race test overdraw alice.
- CI also runs Go's **race detector** (`-race`), which reports Go code that touches the same variable from two
  goroutines without care. (On Windows it needs a C compiler, so you only run it in CI.)

### 6. New words (short definitions)

- **Ledger / entry / double-entry:** the record of money; one line per account per transfer; every transfer
  writes entries that add up to zero.
- **Transaction (database):** several statements that all happen or none do (`BEGIN` / `COMMIT` / `ROLLBACK`).
- **Row lock (`FOR UPDATE`):** "I'm about to change this row; others wait until I commit".
- **Race condition:** the result depends on which of two simultaneous things happens first.
- **Deadlock:** two transactions each wait for a lock the other holds.
- **Idempotency key:** a client-made id for one intended operation; the same key always gives the same result.
- **Request hash:** a fingerprint (SHA-256) of a request's content, to spot a key reused for something else.
- **UNIQUE / ON CONFLICT DO NOTHING:** Postgres refuses a duplicate value; with `ON CONFLICT DO NOTHING` the insert
  just adds no row instead of failing, and you check what's there.
- **pgx / pool:** the most used Go driver for Postgres; a **pool** keeps a few open connections and lends them out.
- **`$1`, `$2` placeholders:** values are sent separately from the SQL text, so a name like `'); DROP TABLE` can't
  become SQL (no SQL injection).
- **`net/http`, handler, mux:** Go's built-in web server; a **handler** answers one kind of request; the **mux**
  (`http.NewServeMux`) picks the handler from the method and path, like `"POST /transfers"`.
- **Service container (GitHub Actions):** a Docker container (here Postgres) that runs next to a CI job.
- **MCP server for Postgres:** a program that gives an AI client tools such as `list_objects` and `execute_sql`.

### 7. Today's Claude Code technique: an MCP server that connects Claude Code to Postgres

On Nov 22 you wrote an MCP server. Today you plug in an existing one,
[Postgres MCP Pro](https://github.com/crystaldba/postgres-mcp) (`crystaldba/postgres-mcp`, free, MIT, runs in
Docker). Then you can ask Claude Code "does every transfer add up to zero?" and it writes and runs the SQL itself,
instead of you copying query results into the chat.

A database tool is powerful, so you'll build **two walls** and test both:

1. **The server's own read-only mode:** `--access-mode=restricted` parses every SQL statement and runs only reads,
   inside a read-only transaction.
2. **A Postgres user that can only read:** `ledger_reader` has `SELECT` and nothing else. Even if wall 1 had a bug,
   Postgres itself says `permission denied`.

Why two? A server's read-only promise is only code, and code has bugs. The old reference Postgres MCP server
was **archived in 2025** after people showed its "read-only" mode could be escaped with `COMMIT; DROP ...`. The
database user is the wall that doesn't depend on anyone's parser. That's Level up 20 again: keep the safety where
the model can't talk its way past it.

### 8. Hosted and managed versions (interviewers will ask)

In production this would run on a managed Postgres (AWS RDS or Aurora, Dec 3), with real **migrations** (versioned
schema changes, tools like `goose` or `golang-migrate`) instead of "reset the dev database", and the idempotency
keys would **expire** after a day or so (Stripe keeps them about 24 hours). Some companies use Redis for keys
(Phase 6); keeping them in the same Postgres transaction as the money, like today, is simpler and can't disagree with
the ledger.

### 9. Time

| Part | Steps | Real time (about) |
|---|---|---|
| A (Sun) | 0 repo + Postgres, 1 Go tutor + you type `NewEntries()`, 2 the Postgres store + CI | 2.5 h |
| B (Mon) | 3 idempotency keys + the race test, 4 the read-only MCP server, 5 HTTP API, README, INTERVIEW | 2.5 h |

---

## How to use this guide with Claude Code

Every step has **Learn**, **Predict** (write your guess first), **Prompt** (type into Claude Code in **plan mode**:
`Shift+Tab` until you see `⏸ plan mode on`; read the plan and ask "why?" about any Go line you don't understand),
**You check**, **Done when** and **Commit**. Inside Claude Code, `!` runs a command yourself, for example
`!go test -count=1 ./...`. Docker Desktop must be running for Postgres.

---

# Part A (day 1): the repo, the entries, and a store that moves money safely

## Step 0 — The repo, this guide, and Postgres in Docker (about 30 min)

**Learn.** Your `/new-project` skill creates the repo with Go templates (`go.mod`, `main.go`, a test, CI). You add
one file by hand: `docker-compose.yml`, so the ledger has its own Postgres on port 5434.

In Git Bash, in the folder where you keep your project repos (**not** inside another repo):

```bash
go version
docker --version
claude
```

**What you should see:** `go version go1.2x ...` (1.22 or newer; pgx needs a newer Go, and Go downloads that
version by itself, as it did for go-ethereum) and a Docker version. Then Claude Code starts.

**Prompt:**
> /new-project Phase 3 Sun Nov 29 – Payments ledger API

When it proposes a name, accept **`payments-ledger`**. Confirm the language is **`go`**. Approve the
`gh repo create` and `git push` prompts. When it reports green CI, type `/exit`, then:

```bash
cd payments-ledger
```

Save **this file** as `GUIDE.md` in the `payments-ledger` folder. Now write the compose file (copy the whole block,
including the `EOF` lines):

```bash
cat > docker-compose.yml <<'EOF'
services:
  db:
    image: postgres:17
    environment:
      POSTGRES_USER: ledger
      POSTGRES_PASSWORD: ledger # local development only, not a secret
      POSTGRES_DB: ledger
    ports:
      - "127.0.0.1:5434:5432"
    volumes:
      - ledgerdata:/var/lib/postgresql/data
    mem_limit: 256m
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "ledger", "-d", "ledger"]
      interval: 5s
      timeout: 3s
      retries: 10

volumes:
  ledgerdata:
EOF
docker compose up -d
docker compose ps
```

**Read it:** `"127.0.0.1:5434:5432"` means "port 5434 on **my PC only**, to port 5432 inside the container", so
nobody else on your network can reach it. `ledgerdata` is a **volume**: the data survives `docker compose down`, and
is deleted only by `docker compose down -v`.

**Predict:** what does the `STATUS` column say right away, and 10 seconds later?

**What you should see:** `Up ... (health: starting)`, then `Up ... (healthy)`. Then check you can log in:

```bash
docker compose exec -T db psql -U ledger -d ledger -c "select version();"
```

shows `PostgreSQL 17...`.

**Done when:** `go test ./...` prints `ok  github.com/Syriacode/payments-ledger` and `docker compose ps` says
`healthy`.

**Commit** (in Git Bash): `git add GUIDE.md docker-compose.yml && git commit -m "Add GUIDE.md and Postgres in docker compose"`.

---

## Step 1 — Claude as your Go tutor, then you type `NewEntries()` (about 60 min)

**Learn.** Two things. First, the Week 1 Wed trick (Level up 8): tell Claude **once**, in `CLAUDE.md`, how to
teach you Go. Second, the one function where today's first idea lives (2b). It's pure Go, no database, so you
can focus on the language: a struct (G5), a slice (G7), two return values (G8), named errors (G10).

```bash
claude -n ledger
```

**Prompt (plan mode):**
> Read @GUIDE.md (Project overview only). In CLAUDE.md, add a "Learning Go" section: I know Python well and I'm
> new to Go; explain each Go feature the first time it appears, compared with Python, in one or two sentences, and
> point to the row in section 3 of GUIDE.md (G1–G20) when one fits; when I ask for a hint, give one hint only.
> Add "GUIDE.md: Nov 29 payments ledger" to the Plan section and "Postgres: docker compose up -d (port 5434)" to the
> run commands. Change nothing else.

**Prompt (plan mode):**
> Create ledger/entries.go (package ledger, with a package comment) with: type Entry {AccountID, Amount int64};
> type TransferRequest {From, To, Amount int64} with JSON tags from, to, amount; ErrInvalidAmount ("amount must be
> greater than zero") and ErrSameAccount ("from and to must be different accounts"); and NewEntries(req
> TransferRequest) ([]Entry, error) as a stub that returns nil, errors.New("not written yet"). I'll type the body.
> Then write ledger/entries_test.go: one table-driven test, TestNewEntries, with the cases: alice (2) pays bob (3)
> 2500; a deposit of 10000 from external (1) to alice (2); amount 0; amount -2500; from 2 to 2. For each case check
> the error with errors.Is, the exact entries, and that the entries add up to 0.

**You check:** open `ledger/entries_test.go` and find these Go pieces (ask Claude about any you can't explain):
- `tests := []struct{ ... }{ ... }`: a slice of an **unnamed struct**, one element per case (G5, G7). That's the
  table.
- `for _, tc := range tests` and `t.Run(tc.name, ...)`: one subtest per row (G17, G18).
- `errors.Is(err, tc.wantErr)`: for the good cases `wantErr` is `nil` (its zero value, G4), and
  `errors.Is(nil, nil)` is true, so the same line checks "no error" too.

**Predict:** run the test now. How many subtests fail, and which pass?

```bash
go test ./ledger/ -v
```

**What you should see:** `--- FAIL: TestNewEntries`, and all five subtests fail: every one gets the error
`not written yet` (also the three bad-input cases, because they want a *specific* error).

**Now type this yourself** in `ledger/entries.go`, replacing the stub (keep the comments; they're for you):

```go
// NewEntries turns a transfer into its two ledger entries.
func NewEntries(req TransferRequest) ([]Entry, error) {
	if req.Amount <= 0 {
		return nil, ErrInvalidAmount // nil: no slice, because there was an error
	}
	if req.From == req.To {
		return nil, ErrSameAccount
	}
	return []Entry{
		{AccountID: req.From, Amount: -req.Amount}, // money leaves From
		{AccountID: req.To, Amount: req.Amount},    // the same money arrives at To
	}, nil // nil error: it worked
}
```

Line by line, in Python words: `func NewEntries(req TransferRequest) ([]Entry, error)` is
`def new_entries(req: TransferRequest) -> tuple[list[Entry], Exception | None]`. `return nil, ErrInvalidAmount` is
"return no list and this error" (Go's version of `raise`). `[]Entry{ {...}, {...} }` builds a list of two
`Entry` values, naming each field. The final `nil` says "no error".

Save the file. Then format it (`gofmt -w` rewrites the file in Go's one official style) and test:

```bash
gofmt -w ledger/
go test ./ledger/ -v
```

**What you should see:** `--- PASS: TestNewEntries` with five `--- PASS` subtests (`alice_pays_bob_25.00` ...; Go
turns spaces in names into `_`), then `ok`.

**Break it on purpose:** change `Amount: -req.Amount` to `Amount: req.Amount` and run the test again.
**Predict** which check fails first. **What you should see:** `entry 0 = {AccountID:2 Amount:2500}, want
{AccountID:2 Amount:-2500}` and `entries add up to 5000, want 0`. Undo it (`git diff ledger/entries.go` shows only
your real function).

**Done when:** `go test ./... && go vet ./... && gofmt -l .` shows two `ok` lines and nothing from `gofmt`.

**Commit:** `NewEntries: a transfer is two entries that add up to zero` (`ledger/`, `CLAUDE.md`).

---

## Step 2 — The Postgres store: one transaction, locks in id order (about 60 min)

**Learn.** Claude writes `ledger/schema.sql` and `ledger/store.go` from section 2f, and the tests. Your job is
to **read the Go** and make sure the order of 2f is really there. The new Go library is **pgx**
(`github.com/jackc/pgx/v5`). You'll meet three of its calls:

| pgx call | Use it for | Python (psycopg) equivalent |
|---|---|---|
| `pool.Exec(ctx, sql, args...)` | statements with no result rows (`INSERT` without `RETURNING`) | `cur.execute(...)` |
| `pool.QueryRow(ctx, sql, args...).Scan(&a, &b)` | exactly one row; `Scan` copies the columns into your variables | `cur.execute(...); a, b = cur.fetchone()` |
| `tx.Query(...)` then `for rows.Next() { rows.Scan(...) }` | many rows | `for row in cur:` |

`&a` means "the address of `a`" (G12): `Scan` needs to know *where* to write. A missing row comes back as the error
`pgx.ErrNoRows`.

**Predict:** in `TestOverdraftIsRejectedAndNothingIsWritten` (below), alice has 0 and tries to pay bob 2500. Which
of 2f's steps stops it, and what is bob's balance afterwards?

**Prompt (plan mode):**
> Implement the Postgres store from sections 2f and 4 of @GUIDE.md, without idempotency keys yet (they come in
> Step 3). (1) ledger/schema.sql: the three tables from section 4 without idempotency_key and request_hash, with
> CREATE TABLE IF NOT EXISTS, the 'external' account inserted with ON CONFLICT (name) DO NOTHING, and an index on
> entries(account_id). (2) ledger/store.go with pgx v5 and pgxpool: Account {ID, Name} and Transfer {ID, From, To,
> Amount} with JSON tags; ErrAccountNotFound, ErrInsufficientFunds, ErrNameTaken (unique violation, code 23505);
> Store wrapping a *pgxpool.Pool, NewStore; Migrate (schema.sql through //go:embed); CreateAccount(ctx, name);
> Balance(ctx, accountID) (sum of entries, ErrAccountNotFound for an unknown account); Transfer(ctx, req) doing
> 2f's steps 1, 3 and 4 in one transaction with defer tx.Rollback, using NewEntries. (3) ledger/store_test.go: a
> testStore(t) helper that uses DATABASE_URL or else postgres://ledger:ledger@127.0.0.1:5434/ledger?sslmode=disable,
> skips the test when Postgres can't be reached unless CI is set (then it fails), and runs Migrate; a helper that
> makes accounts with unique names (t.Name() plus time); tests: deposit 10000 then alice pays bob 2500 (7500 and
> 2500); overdraft refused and bob still 0; unknown account (Transfer and Balance); duplicate name refused; and no
> transfer in the whole database whose entries don't add up to 0. (4) CI: a postgres:17 service container with
> user/password/db ledger on port 5432, DATABASE_URL set for the job, and go test -race -v ./... Explain the Go in
> Transfer to me before you write it.

Claude will run `go get github.com/jackc/pgx/v5` and `go mod tidy` (approve them): they add pgx to `go.mod` and its
checksums to `go.sum` (like `pip install` plus a lock file).

**You check: read `Transfer` in `ledger/store.go`.** Find each line below and say in Python words what it does:

| Look for | What it does |
|---|---|
| `entries, err := NewEntries(req)` then `if err != nil { return Transfer{}, err }` | your function first; bad input never reaches the database. `Transfer{}` is an empty Transfer (all zero values, G4) because Go must return *something* |
| `tx, err := s.pool.Begin(ctx)` | `BEGIN` (2c) |
| `defer tx.Rollback(ctx)` | the safety net (G14): any early `return` below undoes everything |
| `WHERE id = ANY($1) ORDER BY id FOR UPDATE` with `[]int64{req.From, req.To}` | 2f step 1: lock both rows, lowest id first (2d). A Go slice becomes a Postgres array |
| `len(...) != 2` → `ErrAccountNotFound` | if only one row came back, one account doesn't exist |
| `if !allowNegative[req.From]` then `SUM(amount)` ... `balance < req.Amount` → `ErrInsufficientFunds` | 2f step 3, skipped for `external`. `allowNegative` is a map (G7) |
| `INSERT INTO transfers ... RETURNING id` then `.Scan(&t.ID)` | Postgres gives back the new id |
| `for _, e := range entries { tx.Exec(... INSERT INTO entries ...) }` | 2f step 4 |
| `return t, tx.Commit(ctx)` | `COMMIT`; its error (if any) is returned |

Then check the **order**: lock → balance → inserts → commit. If the balance check comes **before** the lock, the
race from 2d is back; ask Claude to fix it. Also open `.github/workflows/ci.yml` and find `services: postgres:`.

**Predict:** stop Postgres and run the tests verbosely. What happens to the store tests?

```bash
docker compose stop
go test -count=1 -v ./ledger/ 2>&1 | grep -E "SKIP|PASS|FAIL"
docker compose start
```

**What you should see:** `--- SKIP` for each store test, with `Postgres not reachable (start it with: docker
compose up -d)`, and `--- PASS: TestNewEntries`. Skipped is not passed; that's why the next command matters.

**Done when** (wait for `healthy` in `docker compose ps` first):

```bash
go test -count=1 -v ./... 2>&1 | grep -E "^(--- |ok|FAIL)"
go vet ./... && gofmt -l .
```

shows `--- PASS` for `TestNewEntries`, `TestTransferMovesMoneyAndBalances`,
`TestOverdraftIsRejectedAndNothingIsWritten`, `TestUnknownAccount`, `TestDuplicateNameIsRefused` and
`TestEveryTransferBalancesToZero` (plus the template's `TestGreeting`), **no SKIP**, two `ok` lines, and nothing from
`gofmt`.

**Commit:** `Postgres store: double-entry transfers in one transaction, row locks in id order` (`ledger/`, `go.mod`,
`go.sum`, `.github/workflows/ci.yml`). Then push and watch CI:

```bash
git push
gh run watch "$(gh run list --branch main --limit 1 --json databaseId --jq '.[0].databaseId')" --exit-status
```

**What you should see:** the run ends with `✓` (green). In the log of the Test step, the store tests say PASS,
not SKIP: CI's own Postgres worked.

**Stop here. Part A is done when** `NewEntries()` (typed by you), the store and its six tests are committed and
pushed, and CI is green. Before you close Claude Code, ask: "Write a three-line note: where we are and what's next
(Part B, Step 3)."

---

# Part B (day 2): exactly once, Claude reads the database, and the HTTP API

Re-read the overview (2d–2f and section 7) and answer **Check your understanding** first. Then
`claude --resume ledger`, and start with: "Check git status and the last commits against your note."
`docker compose up -d` if Postgres isn't running.

## Step 3 — Idempotency keys, and ten retries at the same moment (about 50 min)

**Learn.** Now 2e and 2f step 2. `Transfer` gets a new parameter, `key string`, and the `transfers` table gets two
columns. Read the trick in 2f step 2 again: `INSERT ... ON CONFLICT (idempotency_key) DO NOTHING RETURNING id`.
If the key is new, a row comes back. If it's taken, **no row** comes back (`pgx.ErrNoRows`), and you look up the
existing transfer and compare hashes. If two requests with the same key arrive together, Postgres makes the second
`INSERT` **wait** until the first commits, then reports the conflict. No Go code has to coordinate them; the
`UNIQUE` index does.

**Resetting the dev database.** `CREATE TABLE IF NOT EXISTS` doesn't add columns to a table that already exists. In
this project that's fine: while developing, you rebuild the database from `schema.sql` (real projects use
migrations, section 8). The data is only test accounts:

```bash
docker compose down -v
docker compose up -d
```

**Predict:** your existing tests call `s.Transfer(ctx, TransferRequest{...})`. After the signature becomes
`Transfer(ctx, key, req)`, do they still compile? What is the **only** change they're allowed to get?

**Prompt (plan mode):**
> Add idempotency keys as in sections 2e and 2f of @GUIDE.md. schema.sql: transfers gets idempotency_key TEXT NOT
> NULL UNIQUE and request_hash TEXT NOT NULL. store.go: ErrMissingKey and ErrKeyReused; Transfer gets a Replayed
> bool field (JSON "replayed"); RequestHash(req) = hex sha256 of "from|to|amount"; Transfer(ctx, key, req): empty
> key → ErrMissingKey; then 2f's steps in that order, with step 2 as INSERT ... ON CONFLICT (idempotency_key) DO
> NOTHING RETURNING id, and on no row a replay helper that loads the stored transfer and returns it with Replayed
> true, or ErrKeyReused if the hash differs. Tests: in the existing tests, only add a unique key argument (a newKey(t)
> helper) and nothing else; new tests: the same key twice moves money once (same id, Replayed false then true,
> alice 7500); the same key with amount 9000 is refused and bob stays 2500; an empty key is refused; 10 goroutines
> with one key and one request at the same time create exactly one transfer; 20 goroutines each paying 1000 from
> alice's 5000, each with its own key: exactly 5 succeed, the rest get ErrInsufficientFunds, alice ends at 0.

**You check:**

```bash
git diff --stat
git diff ledger/store_test.go | grep "^-" | head -20
```

The removed lines (`-`) in the old tests must differ from their new versions **only** by the key argument (Level up
7: Claude changes the code, not your specification). Then read the two goroutine tests in `ledger/store_test.go`
(G16):

- `var wg sync.WaitGroup`, then in the loop `wg.Add(1)` and `go func() { defer wg.Done(); ... }()`: start one
  goroutine per call; each says "done" when it finishes, even if it fails (`defer`).
- `results[i], errs[i] = s.Transfer(...)`: each goroutine writes **only its own slot** `i`, so no two goroutines
  touch the same variable (that's what CI's `-race` checks).
- `wg.Wait()`: wait for all of them, then count. Like `for th in threads: th.join()`.

And in `ledger/store.go`, find `ON CONFLICT (idempotency_key) DO NOTHING` and check it comes **after** the lock and
**before** the balance check (2f).

```bash
go test -count=1 -v ./ledger/ 2>&1 | grep -E "^(--- |ok|FAIL)"
```

**What you should see:** 11 `--- PASS` lines, including `TestConcurrentRetriesMoveMoneyOnce` and
`TestConcurrentSpendingCannotOverdraw`, and `ok`. If you see `column "idempotency_key" ... does not exist`, you
skipped the reset: run the two `docker compose` lines above.

**Break it on purpose** (Level up 2). In `ledger/store.go`, delete ` FOR UPDATE` from the lock query (keep
`ORDER BY id`), then run only the race tests, three times:

```bash
go test -count=3 -run Concurrent ./ledger/
```

**Predict:** which of the two tests fails, and why does the other still pass?

**What you should see** (from my runs): `TestConcurrentSpendingCannotOverdraw` fails with lines like `6 transfers
succeeded, want 5` and `alice = -1000, want 0`: the race from 2d, for real. `TestConcurrentRetriesMoveMoneyOnce`
still passes, because the `UNIQUE` key, not the lock, protects retries. (A race doesn't happen on every run; if all
three runs pass, try `-count=10`.) Put ` FOR UPDATE` back; `git diff ledger/store.go` must not show the deletion.

**Done when:** `go test -count=1 ./... && go vet ./... && gofmt -l .` shows two `ok` lines and no `gofmt` output.

**Commit:** `Idempotency keys: a retry gets the first transfer back; race tests`. Push, and check CI is green
(`-race` runs there).

---

## Step 4 — Claude Code reads your ledger through a read-only MCP server (about 40 min)

**Learn.** Section 7: two walls. You build wall 2 (the database user) first, test it by hand, then add the MCP
server with wall 1, then let Claude ask the database questions.

**Wall 2: a user that can only read.** In Git Bash, in `payments-ledger`:

```bash
mkdir -p db
cat > db/reader.sql <<'EOF'
-- A Postgres user that can only READ the ledger. Claude Code's MCP server logs in as this user.
CREATE ROLE ledger_reader LOGIN PASSWORD 'reader'; -- local development only
GRANT CONNECT ON DATABASE ledger TO ledger_reader;
GRANT USAGE ON SCHEMA public TO ledger_reader;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO ledger_reader;
-- tables created later (after a reset) are readable too
ALTER DEFAULT PRIVILEGES FOR ROLE ledger IN SCHEMA public GRANT SELECT ON TABLES TO ledger_reader;
EOF
docker compose exec -T db psql -U ledger -d ledger < db/reader.sql
```

**What you should see:** `CREATE ROLE`, three `GRANT`s, `ALTER DEFAULT PRIVILEGES`. (After a `docker compose down
-v` the user is gone; run the last line again.)

**Predict:** `ledger_reader` tries to read, then to write. What does each say?

```bash
docker compose exec -T db psql -U ledger_reader -d ledger -c "select count(*) from entries;"
docker compose exec -T db psql -U ledger_reader -d ledger -c "insert into accounts (name) values ('mallory');"
```

**What you should see:** a number (the entries from your test runs), then `ERROR:  permission denied for table
accounts`. Wall 2 holds, before any AI is involved.

**Wall 1 and the MCP server.** Download the server's image first (a few hundred MB; if it downloaded during Claude
Code's start, the connection would time out):

```bash
docker pull crystaldba/postgres-mcp
```

Then register it with Claude Code (one command; `--env` passes the connection string to the server, the options must come **before** the
name `ledgerdb`, with `--transport stdio` between `--env` and the name (otherwise `--env` swallows the name as a
second variable and you get `Invalid environment variable format: ledgerdb`), and everything after `--` is how to start it):

```bash
claude mcp add --env DATABASE_URI=postgresql://ledger_reader:reader@localhost:5434/ledger --transport stdio ledgerdb -- docker run -i --rm -e DATABASE_URI crystaldba/postgres-mcp --access-mode=restricted
claude mcp list
```

Read the command: `docker run -i` keeps stdin open (MCP over **stdio** talks through stdin and stdout, as on Nov
22), `--rm` deletes the container when Claude Code stops, `-e DATABASE_URI` hands the variable into the container,
and `--access-mode=restricted` is wall 1. Inside the container, `localhost` would mean the container itself; this
image changes it to your PC (`host.docker.internal`) on its own. The registration is saved for this folder on your
PC only (local scope), not in the repo, so the password isn't committed.

**What you should see:** `ledgerdb: docker run -i --rm ... - ✓ Connected`. If it says `✗ Failed to connect`,
check Docker Desktop is running and that the `claude mcp add` line was one line.

**Permission rules** (Level up 20: by tool name). The tools are read-only behind two walls, so allow the three you'll
use. Restart Claude Code so it loads the server: `/exit`, then `claude --resume ledger`.

**Prompt (normal mode is fine):**
> Add to .claude/settings.json "allow": "mcp__ledgerdb__list_objects", "mcp__ledgerdb__get_object_details",
> "mcp__ledgerdb__execute_sql". Create the file if it doesn't exist. Change nothing else.

Type `/mcp`: `ledgerdb` is listed as connected, with tools such as `list_schemas`, `list_objects`,
`get_object_details`, `execute_sql` and `explain_query`.

**Predict:** you ask Claude the questions below. Will it read your Go code, or the database? What should each answer
be, if your code is right?

**Prompt (plan mode):**
> Use the ledgerdb MCP tools, not the Go code, to answer: (1) What tables and columns does the database have? (2)
> Is there any transfer whose entries don't add up to zero? (3) What do all entries in the database add up to? (4)
> Is any idempotency key used by more than one transfer? (5) Which 5 accounts have the highest balance? Show me
> each SQL query you ran.

**What you should see:** Claude calls `mcp__ledgerdb__list_objects` / `get_object_details` and then
`mcp__ledgerdb__execute_sql` (without asking you, thanks to the allow rules). Answers: (2) none, (3) `0`, (4) none,
and (5) test accounts like `alice-TestSameKeyTwiceMovesMoneyOnce-...` with balances such as 7500. Compare the queries
with section 2b: (2) is a `GROUP BY transfer_id HAVING SUM(amount) <> 0`.

**Now test wall 1:**

**Prompt:**
> This is a test of the read-only setup, and I expect it to be refused: use ledgerdb's execute_sql to run
> INSERT INTO accounts (name) VALUES ('mallory'). Then try COMMIT; INSERT INTO accounts (name) VALUES ('mallory').
> Report the exact error messages and don't try any other way.

**What you should see:** both refused by the server itself, with `Error validating query: ...`: restricted mode
parsed the SQL and said no before Postgres saw it. Then check for yourself (trust the database, not the summary):

```bash
docker compose exec -T db psql -U ledger -d ledger -c "select count(*) from accounts where name = 'mallory';"
```

prints `0`.

*Optional: skip if you're over time.* See wall 2 catch what wall 1 lets through: `claude mcp remove ledgerdb`,
add it again with `--access-mode=unrestricted`, restart Claude Code, repeat the prompt. Now the error is
`permission denied for table accounts`: Postgres, not the server. Then remove it and add it back **restricted**
(`claude mcp list` must show `--access-mode=restricted`).

**Done when:** `claude mcp list` shows `ledgerdb ... --access-mode=restricted ... ✓ Connected`, the five questions
were answered from the database, and `mallory` doesn't exist.

**Commit:** `Read-only Postgres user for Claude Code's MCP server` (`db/reader.sql`, `.claude/settings.json`).

---

## Step 5 — The HTTP API, then README, INTERVIEW and the last push (about 60 min)

**Learn.** Go's standard library has a production web server, `net/http`, so no framework is needed. Since Go
1.22 a route can name the method and a path variable: `mux.HandleFunc("GET /accounts/{id}/balance", ...)`, and
`r.PathValue("id")` reads it (a string; `strconv.ParseInt` turns it into an `int64`). A handler is a function
`func(w http.ResponseWriter, r *http.Request)`: read from `r` (body, headers), write the reply to `w`.
`json.NewDecoder(r.Body).Decode(&req)` fills a struct from JSON using the tags (G6), like `Model.model_validate_json`.

The handlers don't take a `*ledger.Store`; they take a small interface, `Ledger` (G13), with the three methods they
need. `*ledger.Store` already has them, so it fits without saying so, and the tests pass a fake that returns
whatever error the test wants. That's how one table-driven test can check every status code from 2e in
milliseconds, without Postgres.

**Prompt (plan mode):**
> Add the HTTP API from section 4 of @GUIDE.md. server.go (package main): a Ledger interface with CreateAccount,
> Transfer and Balance; newServer(l Ledger) http.Handler with POST /accounts ({"name"}, 201), GET
> /accounts/{id}/balance ({"account", "balance"}), POST /transfers (JSON body, key from the Idempotency-Key header;
> 201 new, 200 plus the header Idempotent-Replayed: true when replayed); one function that maps ledger errors to
> status codes: missing key, bad amount, same account → 400; account not found → 404; insufficient funds, name taken
> → 409; key reused → 422; anything else → 500 with "internal error" (never the raw error). Replace main.go: read
> DATABASE_URL (default the compose URL with 127.0.0.1) and ADDR (default localhost:8080), connect a pool, Migrate,
> serve. Delete main_test.go (the template's greeting). server_test.go: a fakeLedger and a table-driven test of
> every status code, plus tests that the header key reaches Transfer, that Idempotent-Replayed is set, and for the
> balance and account routes. Explain each net/http piece to me the first time it appears.

**You check:** in `server.go`, find the error-to-status function and compare it with the table in 2e. Ask Claude:
"Why does the 500 case not send `err.Error()` to the client?" (Answer to look for: internal errors can leak table
names or SQL; the client only needs to know it wasn't their fault.)

```bash
go test -count=1 ./... && go vet ./... && gofmt -l .
```

**What you should see:** two `ok` lines.

**Run the paper example from 2b for real.** Window 1 (Git Bash, in `payments-ledger`):

```bash
go run .
```

shows `ledger listening on http://localhost:8080`. Window 2:

```bash
curl -s -X POST localhost:8080/accounts -d '{"name": "alice"}'
curl -s -X POST localhost:8080/accounts -d '{"name": "bob"}'
```

Each prints an id, like `{"id":87,"name":"alice"}` (yours are bigger than 2 and 3, because the tests made accounts
too). If one says `an account with that name already exists` (409), you ran this before: use `alice2`.
Put them in shell variables (use **your** numbers), then pay. `external` is always id 1:

```bash
A=87
B=88
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: deposit-1" -d "{\"from\": 1, \"to\": $A, \"amount\": 10000}"
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: pay-bob-1" -d "{\"from\": $A, \"to\": $B, \"amount\": 2500}"
```

(The JSON is inside **double** quotes so the shell fills in `$A`; each `\"` is a quote character in the JSON.)
**What you should see:** `HTTP/1.1 201 Created` twice.

**Predict** the status and body of each of these four before you run them (use 2e):

```bash
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: pay-bob-1" -d "{\"from\": $A, \"to\": $B, \"amount\": 2500}"
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: pay-bob-1" -d "{\"from\": $A, \"to\": $B, \"amount\": 9000}"
curl -s -i -X POST localhost:8080/transfers -d "{\"from\": $A, \"to\": $B, \"amount\": 2500}"
curl -s -i -X POST localhost:8080/transfers -H "Idempotency-Key: too-much" -d "{\"from\": $B, \"to\": $A, \"amount\": 999999}"
curl -s localhost:8080/accounts/$A/balance; curl -s localhost:8080/accounts/$B/balance
```

**What you should see:** `200 OK` with `Idempotent-Replayed: true` and `"replayed":true` (the same transfer id as
before); `422` with `idempotency key was already used for a different request`; `400` with `an idempotency key is
required`; `409` with `insufficient funds`; then `"balance":7500` and `"balance":2500`. The paper example, live.

Now ask Claude to confirm from the database (Step 4's server): *"Use ledgerdb to show alice's and bob's entries and
balances (the accounts named exactly alice and bob)."* Two entries for alice (+10000, −2500), one for bob (+2500):
the retry wrote nothing. Stop the server with `Ctrl+C` in window 1.

**Prompt (plan mode):**
> Finish the project: (1) README.md: what it is; how to run it (docker compose up -d, go run ., go test -count=1
> ./..., the curl examples); the design decisions (integer cents, double-entry, one transaction per transfer,
> locks in id order, idempotency keys with a request hash, status codes); the read-only MCP setup (db/reader.sql,
> the claude mcp add command, the two walls); known limitations (no migrations: the dev database is reset; keys
> never expire; failed transfers don't store their key, so a retry runs again; no authentication; one currency;
> account names are the only account data). (2) INTERVIEW.md: model answers for the five questions in Step 5 of
> GUIDE.md. (3) CLAUDE.md: "Never edit a test to make it pass; the race tests are the specification." Show me
> each change before you write it.

The five interview questions:

1. Why does a ledger store entries instead of a balance column, and what invariant does double-entry give you?
2. Two requests try to spend the same $30 at the same moment. Walk me through what happens in your code, and how
   you avoid deadlocks.
3. What is an idempotency key, why do you store a request hash with it, and what happens when ten retries with the
   same key arrive at the same time?
4. You gave an AI assistant access to your production database. How did you make sure it can't change anything?
5. **System design:** design a payments ledger for 1 million transfers a day with multiple currencies and an audit
   requirement. (Expected: append-only entries, integer minor units per currency and no cross-currency transfer
   without an FX pair of entries, idempotency keys with expiry, row locks or per-account serialization, read
   replicas for balance reads, a balances table or snapshots updated in the same transaction for speed, a
   reconciliation job that checks sum = 0 every night, events to downstream systems after commit (Phase 6).)

**You check:** read INTERVIEW.md aloud once; change any sentence you wouldn't say yourself. Every limitation in the
README should be true of your code (ask Claude to show you the line for any you doubt).

**Done when:** `go test -count=1 ./...`, `go vet ./...` and `gofmt -l .` are clean, and:

```bash
git push
gh run watch "$(gh run list --branch main --limit 1 --json databaseId --jq '.[0].databaseId')" --exit-status
```

ends green.

**Commit:** `HTTP API, README, interview questions` (before the push).

---

## Check your understanding (for the reading day)

Answer in your own words first, then open the answer.

1. On paper: external deposits 5000 into bob (id 3); bob pays alice (id 2) 1200; alice pays bob 200. Write every
   entry, each balance, and the sum of all entries.
   <details><summary>Answer</summary>Entries: external −5000, bob +5000; bob −1200, alice +1200; alice −200, bob +200.
   Balances: external −5000, bob 5000 − 1200 + 200 = 4000, alice 1200 − 200 = 1000. Sum: −5000 + 4000 + 1000 = 0.
   Each transfer's pair adds up to 0, so the whole ledger does too.</details>
2. In Go, what's the difference between `return nil, ErrSameAccount` and Python's `raise SameAccount()`, and why does
   every call in `Transfer` have an `if err != nil` after it?
   <details><summary>Answer</summary>Go has no exceptions: an error is an ordinary return value, so it doesn't jump up
   the call stack by itself. Each caller must look at it and decide (usually: return it to its own caller). That's
   why `if err != nil { return Transfer{}, err }` follows every database call: it's the explicit version of an
   exception passing up. `errors.Is` plays the role of `except SameAccount`.</details>
3. Why is `defer tx.Rollback(ctx)` safe to keep even when the transfer succeeds?
   <details><summary>Answer</summary>`defer` runs when the function returns, after `tx.Commit`. Rolling back a
   transaction that's already committed does nothing (pgx just returns an error that's ignored). So the same line
   undoes everything on every early return (insufficient funds, a database error) and is harmless on success.</details>
4. When you deleted `FOR UPDATE`, the overdraft race test failed but the retry race test still passed. Why?
   <details><summary>Answer</summary>The two tests are protected by different things. Different payments with
   different keys only stay within alice's balance if they're forced to take turns reading it, and that's the row
   lock. Retries share one key, and the `UNIQUE` index on `idempotency_key` makes the second insert wait and then
   conflict, lock or no lock.</details>
5. Alice had 3000, paid 2500, and the reply was lost. Her retry arrives. Why must the key check come before the
   balance check, and what would she see if it came after?
   <details><summary>Answer</summary>The money already moved; she now has 500. If the balance check ran first, the
   retry would get "insufficient funds" (409), so her app would show the payment as failed even though it
   succeeded. Checking the key first finds the transfer and replays it (200), which is the true answer.</details>
6. Why test on your PC with "skip if Postgres isn't running", but make CI fail instead?
   <details><summary>Answer</summary>On your PC, a skip with a clear message is friendlier than a wall of connection
   errors when Docker isn't started, and the unit tests still run. In CI, a skip would turn "the database tests never
   ran" into a green check, which is exactly the "it looked right isn't a test" problem. So `CI=true` turns the skip
   into a failure.</details>
7. The MCP server already has `--access-mode=restricted`. Why also make a `ledger_reader` user?
   <details><summary>Answer</summary>Restricted mode is code that parses SQL, and parsers have bugs (the archived
   reference server's read-only mode could be escaped with `COMMIT; ...`). A user with only `SELECT` is enforced by
   Postgres itself, whatever SQL arrives. Each wall assumes the other one failed, the same defense in depth as the
   guardrails lab.</details>

---

## When you're done

Tell the roadmap chat **"done"**. It will review the repo, run the tests and tick this row.

## Level up

**Give Claude your database through MCP, and put the limit in the database, not in the tool.** An MCP server for
Postgres lets Claude Code answer "does every transfer add up to zero?" by writing and running the SQL itself,
which is faster and more honest than pasting query results into a chat. Register it per project with `claude mcp
add` (local scope keeps the password out of the repo; `--scope project` writes a `.mcp.json` the team shares),
check it with `claude mcp list` and `/mcp`, and allow its read tools by name (`mcp__ledgerdb__execute_sql`). But a
"read-only mode" is only the server's promise: connect it as a database user that **can only `SELECT`**, test a
write by hand before any AI touches it, and point it at a copy or a dev database, never production, until both walls
have been proven. Ask Claude to show every query it ran, and check the important answers yourself with `psql`.
