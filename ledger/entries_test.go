package ledger

import (
	"errors"
	"testing"
)

func TestNewEntries(t *testing.T) {
	// Accounts from GUIDE.md 2b: 1 external, 2 alice, 3 bob.
	tests := []struct {
		name    string
		req     TransferRequest
		want    []Entry
		wantErr error
	}{
		{
			name: "alice pays bob 25.00",
			req:  TransferRequest{From: 2, To: 3, Amount: 2500},
			want: []Entry{{AccountID: 2, Amount: -2500}, {AccountID: 3, Amount: 2500}},
		},
		{
			name: "deposit 100.00 from external to alice",
			req:  TransferRequest{From: 1, To: 2, Amount: 10000},
			want: []Entry{{AccountID: 1, Amount: -10000}, {AccountID: 2, Amount: 10000}},
		},
		{
			name:    "amount 0",
			req:     TransferRequest{From: 2, To: 3, Amount: 0},
			wantErr: ErrInvalidAmount,
		},
		{
			name:    "negative amount",
			req:     TransferRequest{From: 2, To: 3, Amount: -2500},
			wantErr: ErrInvalidAmount,
		},
		{
			name:    "same account",
			req:     TransferRequest{From: 2, To: 2, Amount: 2500},
			wantErr: ErrSameAccount,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewEntries(tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d entries, want %d: %+v", len(got), len(tc.want), got)
			}
			var sum int64
			for i, e := range got {
				if e != tc.want[i] {
					t.Errorf("entry %d = %+v, want %+v", i, e, tc.want[i])
				}
				sum += e.Amount
			}
			if sum != 0 {
				t.Errorf("entries add up to %d, want 0", sum)
			}
		})
	}
}
