package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Syriacode/payments-ledger/ledger"
)

// fakeLedger returns whatever the test sets, and records what it was asked.
type fakeLedger struct {
	// what to return
	account  ledger.Account
	transfer ledger.Transfer
	balance  int64
	err      error

	// what was passed in
	gotName string
	gotKey  string
	gotReq  ledger.TransferRequest
	gotID   int64
}

func (f *fakeLedger) CreateAccount(_ context.Context, name string) (ledger.Account, error) {
	f.gotName = name
	return f.account, f.err
}

func (f *fakeLedger) Transfer(_ context.Context, key string, req ledger.TransferRequest) (ledger.Transfer, error) {
	f.gotKey = key
	f.gotReq = req
	return f.transfer, f.err
}

func (f *fakeLedger) Balance(_ context.Context, accountID int64) (int64, error) {
	f.gotID = accountID
	return f.balance, f.err
}

// do sends one fake request to a server that uses l. No network is involved.
func do(l Ledger, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	newServer(l).ServeHTTP(rec, req)
	return rec
}

// checkJSON fails the test unless the reply body is the same JSON as want.
func checkJSON(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

const transferBody = `{"from": 2, "to": 3, "amount": 2500}`

func TestStatusCodes(t *testing.T) {
	// An error whose text must never reach a client.
	secret := errors.New(`pq: relation "entries" does not exist`)

	type request struct{ method, path, body string }
	var (
		createAccount = request{"POST", "/accounts", `{"name": "alice"}`}
		getBalance    = request{"GET", "/accounts/2/balance", ""}
		makeTransfer  = request{"POST", "/transfers", transferBody}
	)

	tests := []struct {
		name      string
		req       request
		fake      fakeLedger
		want      int
		wantError string // the "error" field of the reply, "" for success
	}{
		{name: "new transfer", req: makeTransfer, want: 201},
		{name: "replayed transfer", req: makeTransfer,
			fake: fakeLedger{transfer: ledger.Transfer{Replayed: true}}, want: 200},
		{name: "new account", req: createAccount, want: 201},
		{name: "balance", req: getBalance, want: 200},

		{name: "missing key", req: makeTransfer,
			fake: fakeLedger{err: ledger.ErrMissingKey}, want: 400,
			wantError: "an idempotency key is required"},
		{name: "bad amount", req: makeTransfer,
			fake: fakeLedger{err: ledger.ErrInvalidAmount}, want: 400,
			wantError: "amount must be greater than zero"},
		{name: "same account", req: makeTransfer,
			fake: fakeLedger{err: ledger.ErrSameAccount}, want: 400,
			wantError: "from and to must be different accounts"},
		{name: "transfer with bad JSON", req: request{"POST", "/transfers", `{"from":`},
			want: 400, wantError: "invalid JSON"},
		{name: "amount with a fraction", req: request{"POST", "/transfers", `{"from": 2, "to": 3, "amount": 25.5}`},
			want: 400, wantError: "invalid JSON"},
		{name: "account with bad JSON", req: request{"POST", "/accounts", `not json`},
			want: 400, wantError: "invalid JSON"},
		{name: "account without a name", req: request{"POST", "/accounts", `{}`},
			want: 400, wantError: "name is required"},
		{name: "balance with a bad id", req: request{"GET", "/accounts/abc/balance", ""},
			want: 400, wantError: "invalid account id"},

		{name: "transfer, account not found", req: makeTransfer,
			fake: fakeLedger{err: ledger.ErrAccountNotFound}, want: 404,
			wantError: "account not found"},
		{name: "balance, account not found", req: getBalance,
			fake: fakeLedger{err: ledger.ErrAccountNotFound}, want: 404,
			wantError: "account not found"},
		{name: "wrapped error keeps its status and hides the wrapping", req: getBalance,
			fake: fakeLedger{err: fmt.Errorf("select from accounts: %w", ledger.ErrAccountNotFound)},
			want: 404, wantError: "account not found"},

		{name: "insufficient funds", req: makeTransfer,
			fake: fakeLedger{err: ledger.ErrInsufficientFunds}, want: 409,
			wantError: "insufficient funds"},
		{name: "name taken", req: createAccount,
			fake: fakeLedger{err: ledger.ErrNameTaken}, want: 409,
			wantError: "an account with that name already exists"},

		{name: "key reused", req: makeTransfer,
			fake: fakeLedger{err: ledger.ErrKeyReused}, want: 422,
			wantError: "idempotency key was already used for a different request"},

		{name: "transfer, unknown error", req: makeTransfer,
			fake: fakeLedger{err: secret}, want: 500, wantError: "internal error"},
		{name: "balance, unknown error", req: getBalance,
			fake: fakeLedger{err: secret}, want: 500, wantError: "internal error"},
		{name: "account, unknown error", req: createAccount,
			fake: fakeLedger{err: secret}, want: 500, wantError: "internal error"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(&tc.fake, tc.req.method, tc.req.path, "key-1", tc.req.body)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
			}
			if tc.wantError == "" {
				return
			}
			// The whole body must be the safe message and nothing else.
			want, err := json.Marshal(map[string]string{"error": tc.wantError})
			if err != nil {
				t.Fatal(err)
			}
			checkJSON(t, rec, string(want))
		})
	}
}

func TestTransferPassesKeyAndRequest(t *testing.T) {
	fake := &fakeLedger{transfer: ledger.Transfer{ID: 9, From: 2, To: 3, Amount: 2500}}

	rec := do(fake, "POST", "/transfers", "pay-bob-1", transferBody)

	if fake.gotKey != "pay-bob-1" {
		t.Errorf("key = %q, want %q", fake.gotKey, "pay-bob-1")
	}
	want := ledger.TransferRequest{From: 2, To: 3, Amount: 2500}
	if fake.gotReq != want {
		t.Errorf("request = %+v, want %+v", fake.gotReq, want)
	}
	checkJSON(t, rec, `{"id":9,"from":2,"to":3,"amount":2500,"replayed":false}`)
}

func TestReplayedHeader(t *testing.T) {
	tests := []struct {
		name       string
		replayed   bool
		wantStatus int
		wantHeader string
	}{
		{name: "new", replayed: false, wantStatus: 201, wantHeader: ""},
		{name: "replayed", replayed: true, wantStatus: 200, wantHeader: "true"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLedger{transfer: ledger.Transfer{ID: 9, Replayed: tc.replayed}}

			rec := do(fake, "POST", "/transfers", "pay-bob-1", transferBody)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			// Result() holds the headers as they were when the status was sent.
			if got := rec.Result().Header.Get("Idempotent-Replayed"); got != tc.wantHeader {
				t.Errorf("Idempotent-Replayed = %q, want %q", got, tc.wantHeader)
			}
		})
	}
}

func TestBalanceRoute(t *testing.T) {
	fake := &fakeLedger{balance: 7500}

	rec := do(fake, "GET", "/accounts/7/balance", "", "")

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if fake.gotID != 7 {
		t.Errorf("account id = %d, want 7", fake.gotID)
	}
	checkJSON(t, rec, `{"account":7,"balance":7500}`)
}

func TestAccountRoute(t *testing.T) {
	fake := &fakeLedger{account: ledger.Account{ID: 87, Name: "alice"}}

	rec := do(fake, "POST", "/accounts", "", `{"name": "alice"}`)

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want 201", rec.Code)
	}
	if fake.gotName != "alice" {
		t.Errorf("name = %q, want %q", fake.gotName, "alice")
	}
	checkJSON(t, rec, `{"id":87,"name":"alice"}`)
}
