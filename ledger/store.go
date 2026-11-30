package ledger

import (
	"context"
	"crypto/sha256"
	_ "embed" // needed for the //go:embed line below
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// uniqueViolation is Postgres's error code for a duplicate value in a UNIQUE column.
const uniqueViolation = "23505"

var (
	// ErrAccountNotFound means an account id doesn't exist.
	ErrAccountNotFound = errors.New("account not found")
	// ErrInsufficientFunds means the sender's balance is lower than the amount.
	ErrInsufficientFunds = errors.New("insufficient funds")
	// ErrNameTaken means another account already has this name.
	ErrNameTaken = errors.New("an account with that name already exists")
	// ErrMissingKey means a transfer was asked for without an idempotency key.
	ErrMissingKey = errors.New("an idempotency key is required")
	// ErrKeyReused means the key already belongs to a different request.
	ErrKeyReused = errors.New("idempotency key was already used for a different request")
)

// Account is one account in the ledger.
type Account struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Transfer is a completed movement of money, in cents.
type Transfer struct {
	ID     int64 `json:"id"`
	From   int64 `json:"from"`
	To     int64 `json:"to"`
	Amount int64 `json:"amount"`
	// Replayed is true when an earlier request with the same key made this
	// transfer, so this call moved no money.
	Replayed bool `json:"replayed"`
}

// RequestHash is a fingerprint of what a transfer request asks for.
func RequestHash(req TransferRequest) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%d|%d", req.From, req.To, req.Amount)))
	return hex.EncodeToString(sum[:])
}

// Store keeps the ledger in Postgres.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store that uses pool. The caller closes the pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Migrate creates the tables and the "external" account if they don't exist.
func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, schema); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

// CreateAccount adds an account with a unique name.
func (s *Store) CreateAccount(ctx context.Context, name string) (Account, error) {
	a := Account{Name: name}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO accounts (name) VALUES ($1) RETURNING id`,
		name).Scan(&a.ID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
			return Account{}, ErrNameTaken
		}
		return Account{}, fmt.Errorf("create account %q: %w", name, err)
	}
	return a, nil
}

// Balance returns the sum of the account's entries, in cents.
func (s *Store) Balance(ctx context.Context, accountID int64) (int64, error) {
	// The LEFT JOIN gives one row for an account with no entries (balance 0)
	// and no row at all for an account that doesn't exist.
	var balance int64
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(e.amount), 0)::bigint
		   FROM accounts a
		   LEFT JOIN entries e ON e.account_id = a.id
		  WHERE a.id = $1
		  GROUP BY a.id`,
		accountID).Scan(&balance)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrAccountNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("balance of account %d: %w", accountID, err)
	}
	return balance, nil
}

// Transfer moves money between two accounts in one database transaction:
// the transfer and both of its entries are written, or nothing is.
//
// key identifies one intended payment. Calling again with the same key and
// request returns the first transfer, marked Replayed, and moves no money.
func (s *Store) Transfer(ctx context.Context, key string, req TransferRequest) (Transfer, error) {
	// Bad input is refused before it reaches the database.
	if key == "" {
		return Transfer{}, ErrMissingKey
	}
	entries, err := NewEntries(req)
	if err != nil {
		return Transfer{}, err
	}
	hash := RequestHash(req)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Transfer{}, fmt.Errorf("begin: %w", err)
	}
	// Undoes everything on any early return. Does nothing after a Commit.
	defer tx.Rollback(ctx)

	// Step 1: lock both accounts, lowest id first, so two transfers can't
	// deadlock and nobody else can spend this money until we commit.
	rows, err := tx.Query(ctx,
		`SELECT id, allow_negative FROM accounts WHERE id = ANY($1) ORDER BY id FOR UPDATE`,
		[]int64{req.From, req.To})
	if err != nil {
		return Transfer{}, fmt.Errorf("lock accounts: %w", err)
	}
	defer rows.Close()

	allowNegative := map[int64]bool{}
	for rows.Next() {
		var id int64
		var negative bool
		if err := rows.Scan(&id, &negative); err != nil {
			return Transfer{}, fmt.Errorf("lock accounts: %w", err)
		}
		allowNegative[id] = negative
	}
	if err := rows.Err(); err != nil {
		return Transfer{}, fmt.Errorf("lock accounts: %w", err)
	}
	if len(allowNegative) != 2 {
		return Transfer{}, ErrAccountNotFound
	}

	// Step 2: claim the key by inserting the transfer row. If the key is taken,
	// no row comes back. This must happen before the balance check, so a retry
	// gets its transfer back even when the money is already spent.
	t := Transfer{From: req.From, To: req.To, Amount: req.Amount}
	err = tx.QueryRow(ctx,
		`INSERT INTO transfers (idempotency_key, request_hash, from_account, to_account, amount)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (idempotency_key) DO NOTHING
		 RETURNING id`,
		key, hash, req.From, req.To, req.Amount).Scan(&t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return replay(ctx, tx, key, hash)
	}
	if err != nil {
		return Transfer{}, fmt.Errorf("insert transfer: %w", err)
	}

	// Step 3: the sender must have enough. Only "external" may go negative.
	// Returning here also rolls back the transfer row from step 2.
	if !allowNegative[req.From] {
		var balance int64
		err := tx.QueryRow(ctx,
			`SELECT COALESCE(SUM(amount), 0)::bigint FROM entries WHERE account_id = $1`,
			req.From).Scan(&balance)
		if err != nil {
			return Transfer{}, fmt.Errorf("sender balance: %w", err)
		}
		if balance < req.Amount {
			return Transfer{}, ErrInsufficientFunds
		}
	}

	// Step 4: the two entries.
	for _, e := range entries {
		_, err := tx.Exec(ctx,
			`INSERT INTO entries (transfer_id, account_id, amount) VALUES ($1, $2, $3)`,
			t.ID, e.AccountID, e.Amount)
		if err != nil {
			return Transfer{}, fmt.Errorf("insert entry: %w", err)
		}
	}

	// COMMIT: only now can other connections see any of it. If it fails, the
	// error is returned and the caller must ignore t.
	return t, tx.Commit(ctx)
}

// replay returns the transfer already stored under key, or ErrKeyReused if it
// was made for a different request. It writes nothing.
func replay(ctx context.Context, tx pgx.Tx, key, hash string) (Transfer, error) {
	t := Transfer{Replayed: true}
	var storedHash string
	err := tx.QueryRow(ctx,
		`SELECT id, from_account, to_account, amount, request_hash
		   FROM transfers
		  WHERE idempotency_key = $1`,
		key).Scan(&t.ID, &t.From, &t.To, &t.Amount, &storedHash)
	if err != nil {
		return Transfer{}, fmt.Errorf("replay transfer: %w", err)
	}
	if storedHash != hash {
		return Transfer{}, ErrKeyReused
	}
	return t, nil
}
