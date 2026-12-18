package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	target := os.Getenv("TARGET_URL")             // the merchant's webhook URL
	secret := []byte(os.Getenv("SIGNING_SECRET")) // the secret stamp
	if target == "" || len(secret) == 0 {
		log.Fatal("TARGET_URL and SIGNING_SECRET are required")
	}
	client := &http.Client{Timeout: 10 * time.Second}

	log.Default().Printf("TARGET_URL %s", target)
	log.Default().Printf("SIGNING_SECRET %s", secret)

	http.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	http.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		// 1. Read the event (capped at 1 MiB).
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "cannot read body", http.StatusBadRequest)
			return
		}

		// 2. Press the wax seal: HMAC-SHA256 of the exact bytes.
		mac := hmac.New(sha256.New, secret)
		mac.Write(body)
		sig := hex.EncodeToString(mac.Sum(nil))

		// 3. Deliver to the merchant with the seal in a header.
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Signature", sig)

		resp, err := client.Do(req)
		if err != nil {
			log.Printf("forward failed: %v", err)
			http.Error(w, "merchant unreachable", http.StatusBadGateway)
			return
		}
		resp.Body.Close()

		// 4. Pass the merchant's answer back to whoever sent the event.
		log.Printf("forwarded %d bytes, merchant answered %d", len(body), resp.StatusCode)
		w.WriteHeader(resp.StatusCode)
	})

	log.Printf("relay forwarding to %s", target)
	log.Fatal(http.ListenAndServe(":8080", nil))
}
