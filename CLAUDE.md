# payments-ledger

This repo is payments-ledger: A double-entry payments ledger API in Go with idempotency keys and Postgres.

Language: go

## How to work with me

- I'm learning, so explain each change and the reasoning behind it.
- Always run the tests after changing code, and show me the output:

```bash
go run .
go test ./...
go vet ./...
gofmt -l .
```

- Postgres: docker compose up -d (port 5434)
- Never edit a test to make it pass; the race tests are the specification.

## Learning Go

- I know Python well and I'm new to Go.
- Explain each Go feature the first time it appears, compared with Python, in one or two sentences.
- When one fits, point to its row in section 3 of GUIDE.md (G1–G20), e.g. "(G9)".
- When I ask for a hint, give one hint only.

## Plan

- `GUIDE.md` holds the step-by-step plan once it's added.
- GUIDE.md: Nov 29 payments ledger

## Environment

- My machine runs Windows with Git Bash. Shell commands are POSIX bash.
