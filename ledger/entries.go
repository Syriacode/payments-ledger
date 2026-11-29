// Package ledger is a double-entry payments ledger: every transfer is stored as
// entries (one per account) that add up to zero. Amounts are integer cents.
package ledger

import "errors"

// Entry is one line in the ledger: money into (+) or out of (-) one account, in cents.
type Entry struct {
	AccountID int64
	Amount    int64
}

// TransferRequest asks to move Amount cents from one account to another.
type TransferRequest struct {
	From   int64 `json:"from"`
	To     int64 `json:"to"`
	Amount int64 `json:"amount"`
}

var (
	// ErrInvalidAmount means the amount was zero or negative.
	ErrInvalidAmount = errors.New("amount must be greater than zero")
	// ErrSameAccount means From and To were the same account.
	ErrSameAccount = errors.New("from and to must be different accounts")
)

// NewEntries turns a transfer into its two ledger entries.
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
