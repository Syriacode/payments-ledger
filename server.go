package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/Syriacode/payments-ledger/ledger"
)

// Ledger is what the HTTP handlers need from a ledger. *ledger.Store has these
// methods, and the tests use a fake that has them too.
type Ledger interface {
	CreateAccount(ctx context.Context, name string) (ledger.Account, error)
	Transfer(ctx context.Context, key string, req ledger.TransferRequest) (ledger.Transfer, error)
	Balance(ctx context.Context, accountID int64) (int64, error)
}

// balanceResponse is the reply of GET /accounts/{id}/balance.
type balanceResponse struct {
	Account int64 `json:"account"`
	Balance int64 `json:"balance"`
}

// newServer returns the HTTP API on top of l.
func newServer(l Ledger) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /accounts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody("invalid JSON"))
			return
		}
		if req.Name == "" {
			writeJSON(w, http.StatusBadRequest, errorBody("name is required"))
			return
		}
		account, err := l.CreateAccount(r.Context(), req.Name)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, account)
	})

	mux.HandleFunc("GET /accounts/{id}/balance", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody("invalid account id"))
			return
		}
		balance, err := l.Balance(r.Context(), id)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, balanceResponse{Account: id, Balance: balance})
	})

	mux.HandleFunc("POST /transfers", func(w http.ResponseWriter, r *http.Request) {
		var req ledger.TransferRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody("invalid JSON"))
			return
		}
		// A missing header gives "", which the ledger refuses with ErrMissingKey.
		transfer, err := l.Transfer(r.Context(), r.Header.Get("Idempotency-Key"), req)
		if err != nil {
			writeError(w, err)
			return
		}
		status := http.StatusCreated
		if transfer.Replayed {
			// Headers must be set before the status is written.
			w.Header().Set("Idempotent-Replayed", "true")
			status = http.StatusOK
		}
		writeJSON(w, status, transfer)
	})

	return mux
}

// errorResponse maps a ledger error to an HTTP status and a message that is safe
// to send to the client.
func errorResponse(err error) (status int, message string) {
	known := []struct {
		err    error
		status int
	}{
		{ledger.ErrMissingKey, http.StatusBadRequest},
		{ledger.ErrInvalidAmount, http.StatusBadRequest},
		{ledger.ErrSameAccount, http.StatusBadRequest},
		{ledger.ErrAccountNotFound, http.StatusNotFound},
		{ledger.ErrInsufficientFunds, http.StatusConflict},
		{ledger.ErrNameTaken, http.StatusConflict},
		{ledger.ErrKeyReused, http.StatusUnprocessableEntity},
	}
	for _, k := range known {
		if errors.Is(err, k.err) {
			// The named error's own text, never any wrapped detail.
			return k.status, k.err.Error()
		}
	}
	// Anything else may mention SQL or table names, so the client never sees it.
	return http.StatusInternalServerError, "internal error"
}

// writeError sends the reply for a ledger error.
func writeError(w http.ResponseWriter, err error) {
	status, message := errorResponse(err)
	if status == http.StatusInternalServerError {
		log.Printf("internal error: %v", err) // the details stay in the server log
	}
	writeJSON(w, status, errorBody(message))
}

// errorBody is the JSON shape of every error reply: {"error": "..."}.
func errorBody(message string) map[string]string {
	return map[string]string{"error": message}
}

// writeJSON sends v as JSON with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// The status is already sent, so all we can do is record it.
		log.Printf("write response: %v", err)
	}
}
