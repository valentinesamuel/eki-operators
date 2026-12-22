package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type account struct {
	ID        string    `json:"id"`
	Reference string    `json:"reference"` // the merchant's UID
	Name      string    `json:"name"`
	Country   string    `json:"country"`
	Currency  string    `json:"currency"`
	Frozen    bool      `json:"frozen"`
	Closed    bool      `json:"-"`
	CreatedAt time.Time `json:"-"`
}

type apiKey struct {
	ID      string `json:"id"`
	Secret  string `json:"secret"`
	Account string `json:"-"`
	Revoked bool   `json:"revoked"`
}

var (
	mu       sync.Mutex
	accounts = map[string]*account{} // account id → account
	keys     = map[string]*apiKey{}  // key id → key
	replays  = map[string]string{}   // Idempotency-Key → the id it created
	kycDelay = 20 * time.Second
	flaky    = os.Getenv("FLAKY_KEYS") == "true" // Phase 7 test switch
	keyCalls int
)

func newID(prefix string) string {
	b := make([]byte, 6)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// KYC isn't stored: it's worked out from the account's age and name.
func kycStatus(a *account) string {
	switch {
	case time.Since(a.CreatedAt) < kycDelay:
		return "pending"
	case strings.Contains(strings.ToLower(a.Name), "reject"):
		return "rejected"
	default:
		return "approved"
	}
}

func view(a *account) map[string]any {
	return map[string]any{"id": a.ID, "reference": a.Reference, "kyc": kycStatus(a), "frozen": a.Frozen}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// open returns the open account named in the path, or answers 404.
func open(w http.ResponseWriter, r *http.Request) *account {
	a, ok := accounts[r.PathValue("id")]
	if !ok || a.Closed {
		http.NotFound(w, r)
		return nil
	}
	return a
}

func main() {
	if d, err := time.ParseDuration(os.Getenv("KYC_DELAY")); err == nil {
		kycDelay = d
	}

	// Create. The same Idempotency-Key returns the same account, never a second one.
	http.HandleFunc("POST /accounts", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		ik := r.Header.Get("Idempotency-Key")
		if ik == "" {
			http.Error(w, "Idempotency-Key header required", http.StatusBadRequest)
			return
		}
		if id, seen := replays[ik]; seen {
			writeJSON(w, http.StatusOK, view(accounts[id]))
			return
		}
		a := &account{}
		if err := json.NewDecoder(r.Body).Decode(a); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.ID, a.CreatedAt = newID("acct_"), time.Now()
		accounts[a.ID], replays[ik] = a, a.ID
		log.Printf("account %s created for %q", a.ID, a.Name)
		writeJSON(w, http.StatusCreated, view(a))
	})

	// Look up by merchant UID: GET /accounts?reference=<uid>
	http.HandleFunc("GET /accounts", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		ref := r.URL.Query().Get("reference")
		for _, a := range accounts {
			if a.Reference == ref && !a.Closed {
				writeJSON(w, http.StatusOK, view(a))
				return
			}
		}
		http.NotFound(w, r)
	})

	http.HandleFunc("GET /accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if a := open(w, r); a != nil {
			writeJSON(w, http.StatusOK, view(a))
		}
	})

	// Freeze and unfreeze (Phase 6).
	for action, frozen := range map[string]bool{"freeze": true, "unfreeze": false} {
		http.HandleFunc("POST /accounts/{id}/"+action, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if a := open(w, r); a != nil {
				a.Frozen = frozen
				w.WriteHeader(http.StatusNoContent)
			}
		})
	}

	// Close, and revoke every key. A second close answers 404.
	http.HandleFunc("DELETE /accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if a := open(w, r); a != nil {
			a.Closed = true
			for _, k := range keys {
				if k.Account == a.ID {
					k.Revoked = true
				}
			}
			log.Printf("account %s closed", a.ID)
			w.WriteHeader(http.StatusNoContent)
		}
	})

	// Issue an API key (Phase 7). Idempotent, like account creation.
	http.HandleFunc("POST /accounts/{id}/keys", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		a := open(w, r)
		if a == nil {
			return
		}
		ik := r.Header.Get("Idempotency-Key")
		if ik == "" {
			http.Error(w, "Idempotency-Key header required", http.StatusBadRequest)
			return
		}
		k, seen := keys[replays[ik]]
		if !seen {
			k = &apiKey{ID: newID("key_"), Secret: newID("sk_test_"), Account: a.ID}
			keys[k.ID], replays[ik] = k, k.ID
			log.Printf("key %s issued for %s", k.ID, a.ID)
		}
		keyCalls++
		if flaky && keyCalls%2 == 1 { // the key exists, but the caller never hears about it
			http.Error(w, "simulated network failure", http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusCreated, k)
	})

	// List keys, so you can check for orphans (Phase 7).
	http.HandleFunc("GET /accounts/{id}/keys", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		out := []map[string]any{}
		for _, k := range keys {
			if k.Account == r.PathValue("id") {
				out = append(out, map[string]any{"id": k.ID, "revoked": k.Revoked})
			}
		}
		writeJSON(w, http.StatusOK, out)
	})

	// Revoke one key. Unknown or already revoked answers 404.
	http.HandleFunc("DELETE /accounts/{id}/keys/{keyId}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		k, ok := keys[r.PathValue("keyId")]
		if !ok || k.Revoked || k.Account != r.PathValue("id") {
			http.NotFound(w, r)
			return
		}
		k.Revoked = true
		log.Printf("key %s revoked", k.ID)
		w.WriteHeader(http.StatusNoContent)
	})

	log.Printf("fakeprovider listening on :8080 (KYC delay %s)", kycDelay)
	log.Fatal(http.ListenAndServe(":8080", nil))
}
