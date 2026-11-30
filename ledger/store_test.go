package ledger

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The Postgres from docker-compose.yml. Local development only, not a secret.
const defaultDatabaseURL = "postgres://ledger:ledger@127.0.0.1:5434/ledger?sslmode=disable"

// noSuchAccount is an id the database will never hand out in these tests.
const noSuchAccount = math.MaxInt64

// testStore returns a Store on a real Postgres. Without Postgres the test is
// skipped on a PC and fails in CI, so a missing database can't hide there.
func testStore(t *testing.T) *Store {
	t.Helper()

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = defaultDatabaseURL
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, url)
	if err == nil {
		t.Cleanup(pool.Close)
		err = pool.Ping(ctx) // New doesn't connect yet; Ping does
	}
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("Postgres not reachable in CI: %v", err)
		}
		t.Skipf("Postgres not reachable (start it with: docker compose up -d): %v", err)
	}

	s := NewStore(pool)
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

// uniqueName makes a name no other test or earlier run has used.
func uniqueName(t *testing.T, name string) string {
	t.Helper()
	return fmt.Sprintf("%s-%s-%d", name, t.Name(), time.Now().UnixNano())
}

// newAccount creates an account for this test and returns its id.
func newAccount(t *testing.T, s *Store, name string) int64 {
	t.Helper()
	a, err := s.CreateAccount(t.Context(), uniqueName(t, name))
	if err != nil {
		t.Fatalf("create account %s: %v", name, err)
	}
	return a.ID
}

// externalID looks up the account that Migrate creates for outside money.
func externalID(t *testing.T, s *Store) int64 {
	t.Helper()
	var id int64
	err := s.pool.QueryRow(t.Context(), `SELECT id FROM accounts WHERE name = 'external'`).Scan(&id)
	if err != nil {
		t.Fatalf("find external account: %v", err)
	}
	return id
}

// checkBalance fails the test if the account's balance isn't want.
func checkBalance(t *testing.T, s *Store, name string, id, want int64) {
	t.Helper()
	got, err := s.Balance(t.Context(), id)
	if err != nil {
		t.Fatalf("balance of %s: %v", name, err)
	}
	if got != want {
		t.Errorf("%s = %d, want %d", name, got, want)
	}
}

// transfer makes a transfer that must succeed.
func transfer(t *testing.T, s *Store, from, to, amount int64) Transfer {
	t.Helper()
	got, err := s.Transfer(t.Context(), newKey(t), TransferRequest{From: from, To: to, Amount: amount})
	if err != nil {
		t.Fatalf("transfer %d from %d to %d: %v", amount, from, to, err)
	}
	return got
}

func TestTransferMovesMoneyAndBalances(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")
	bob := newAccount(t, s, "bob")

	transfer(t, s, externalID(t, s), alice, 10000)
	got := transfer(t, s, alice, bob, 2500)

	if got.ID <= 0 {
		t.Errorf("transfer id = %d, want a positive id", got.ID)
	}
	want := Transfer{ID: got.ID, From: alice, To: bob, Amount: 2500}
	if got != want {
		t.Errorf("transfer = %+v, want %+v", got, want)
	}
	checkBalance(t, s, "alice", alice, 7500)
	checkBalance(t, s, "bob", bob, 2500)
}

func TestOverdraftIsRejectedAndNothingIsWritten(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")
	bob := newAccount(t, s, "bob")

	_, err := s.Transfer(t.Context(), newKey(t), TransferRequest{From: alice, To: bob, Amount: 2500})
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("error = %v, want %v", err, ErrInsufficientFunds)
	}

	checkBalance(t, s, "alice", alice, 0)
	checkBalance(t, s, "bob", bob, 0)
	var transfers int
	err = s.pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM transfers WHERE from_account = $1`, alice).Scan(&transfers)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if transfers != 0 {
		t.Errorf("%d transfer rows were written, want 0", transfers)
	}
}

func TestUnknownAccount(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")

	tests := []struct {
		name     string
		from, to int64
	}{
		{name: "unknown receiver", from: alice, to: noSuchAccount},
		{name: "unknown sender", from: noSuchAccount, to: alice},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Transfer(t.Context(), newKey(t), TransferRequest{From: tc.from, To: tc.to, Amount: 2500})
			if !errors.Is(err, ErrAccountNotFound) {
				t.Errorf("error = %v, want %v", err, ErrAccountNotFound)
			}
		})
	}

	t.Run("balance", func(t *testing.T) {
		_, err := s.Balance(t.Context(), noSuchAccount)
		if !errors.Is(err, ErrAccountNotFound) {
			t.Errorf("error = %v, want %v", err, ErrAccountNotFound)
		}
	})
}

func TestDuplicateNameIsRefused(t *testing.T) {
	s := testStore(t)
	name := uniqueName(t, "alice")

	if _, err := s.CreateAccount(t.Context(), name); err != nil {
		t.Fatalf("first create: %v", err)
	}
	_, err := s.CreateAccount(t.Context(), name)
	if !errors.Is(err, ErrNameTaken) {
		t.Errorf("error = %v, want %v", err, ErrNameTaken)
	}
}

func TestEveryTransferBalancesToZero(t *testing.T) {
	s := testStore(t)
	// Make one transfer first, so the check never runs on an empty table.
	transfer(t, s, externalID(t, s), newAccount(t, s, "alice"), 10000)

	var unbalanced int
	err := s.pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM (
		     SELECT transfer_id FROM entries GROUP BY transfer_id HAVING SUM(amount) <> 0
		 ) AS bad`).Scan(&unbalanced)
	if err != nil {
		t.Fatalf("find unbalanced transfers: %v", err)
	}
	if unbalanced != 0 {
		t.Errorf("%d transfers don't add up to zero, want 0", unbalanced)
	}

	var total int64
	err = s.pool.QueryRow(t.Context(),
		`SELECT COALESCE(SUM(amount), 0)::bigint FROM entries`).Scan(&total)
	if err != nil {
		t.Fatalf("sum all entries: %v", err)
	}
	if total != 0 {
		t.Errorf("all entries add up to %d, want 0", total)
	}
}

// keyCounter keeps keys unique even when two are made at the same clock reading.
var keyCounter atomic.Int64

// newKey makes an idempotency key no other test or earlier run has used.
func newKey(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("key-%s-%d-%d", t.Name(), time.Now().UnixNano(), keyCounter.Add(1))
}

// transferAtOnce starts one Transfer of req per key, all at the same moment,
// and returns each call's result and error in the same order as keys.
func transferAtOnce(t *testing.T, s *Store, keys []string, req TransferRequest) ([]Transfer, []error) {
	t.Helper()
	results := make([]Transfer, len(keys))
	errs := make([]error, len(keys))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range len(keys) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // wait here until every goroutine has been created
			// Each goroutine writes only its own slot i.
			results[i], errs[i] = s.Transfer(t.Context(), keys[i], req)
		}()
	}
	close(start) // go
	wg.Wait()
	return results, errs
}

func TestSameKeyTwiceMovesMoneyOnce(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")
	bob := newAccount(t, s, "bob")
	transfer(t, s, externalID(t, s), alice, 10000)
	key := newKey(t)
	req := TransferRequest{From: alice, To: bob, Amount: 2500}

	first, err := s.Transfer(t.Context(), key, req)
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}
	second, err := s.Transfer(t.Context(), key, req)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}

	if first.Replayed {
		t.Errorf("first call: Replayed = true, want false")
	}
	if !second.Replayed {
		t.Errorf("retry: Replayed = false, want true")
	}
	want := first
	want.Replayed = true
	if second != want {
		t.Errorf("retry returned %+v, want %+v", second, want)
	}
	checkBalance(t, s, "alice", alice, 7500)
	checkBalance(t, s, "bob", bob, 2500)
}

func TestSameKeyDifferentRequestIsRefused(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")
	bob := newAccount(t, s, "bob")
	transfer(t, s, externalID(t, s), alice, 10000)
	key := newKey(t)

	_, err := s.Transfer(t.Context(), key, TransferRequest{From: alice, To: bob, Amount: 2500})
	if err != nil {
		t.Fatalf("first transfer: %v", err)
	}
	// 9000 is also more than alice has left, so getting ErrKeyReused shows the
	// key is checked before the balance.
	_, err = s.Transfer(t.Context(), key, TransferRequest{From: alice, To: bob, Amount: 9000})
	if !errors.Is(err, ErrKeyReused) {
		t.Errorf("error = %v, want %v", err, ErrKeyReused)
	}
	checkBalance(t, s, "alice", alice, 7500)
	checkBalance(t, s, "bob", bob, 2500)
}

func TestEmptyKeyIsRefused(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")
	bob := newAccount(t, s, "bob")
	transfer(t, s, externalID(t, s), alice, 10000)

	_, err := s.Transfer(t.Context(), "", TransferRequest{From: alice, To: bob, Amount: 2500})
	if !errors.Is(err, ErrMissingKey) {
		t.Errorf("error = %v, want %v", err, ErrMissingKey)
	}
	checkBalance(t, s, "alice", alice, 10000)
	checkBalance(t, s, "bob", bob, 0)
}

func TestConcurrentRetriesMoveMoneyOnce(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")
	bob := newAccount(t, s, "bob")
	transfer(t, s, externalID(t, s), alice, 10000)

	// Ten goroutines, one key, one request.
	key := newKey(t)
	keys := make([]string, 10)
	for i := range keys {
		keys[i] = key
	}
	results, errs := transferAtOnce(t, s, keys, TransferRequest{From: alice, To: bob, Amount: 2500})

	made := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if !results[i].Replayed {
			made++
		}
		if results[i].ID != results[0].ID {
			t.Errorf("call %d got transfer %d, want %d", i, results[i].ID, results[0].ID)
		}
	}
	if made != 1 {
		t.Errorf("%d calls made a new transfer, want 1", made)
	}
	var rows int
	err := s.pool.QueryRow(t.Context(),
		`SELECT COUNT(*) FROM transfers WHERE idempotency_key = $1`, key).Scan(&rows)
	if err != nil {
		t.Fatalf("count transfers: %v", err)
	}
	if rows != 1 {
		t.Errorf("%d transfer rows have the key, want 1", rows)
	}
	checkBalance(t, s, "alice", alice, 7500)
	checkBalance(t, s, "bob", bob, 2500)
}

func TestConcurrentSpendingCannotOverdraw(t *testing.T) {
	s := testStore(t)
	alice := newAccount(t, s, "alice")
	bob := newAccount(t, s, "bob")
	transfer(t, s, externalID(t, s), alice, 5000)

	// Twenty different payments of 1000, but alice can only afford five.
	keys := make([]string, 20)
	for i := range keys {
		keys[i] = newKey(t)
	}
	_, errs := transferAtOnce(t, s, keys, TransferRequest{From: alice, To: bob, Amount: 1000})

	succeeded := 0
	for i, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case !errors.Is(err, ErrInsufficientFunds):
			t.Errorf("call %d: error = %v, want %v", i, err, ErrInsufficientFunds)
		}
	}
	if succeeded != 5 {
		t.Errorf("%d transfers succeeded, want 5", succeeded)
	}
	checkBalance(t, s, "alice", alice, 0)
	checkBalance(t, s, "bob", bob, 5000)
}
