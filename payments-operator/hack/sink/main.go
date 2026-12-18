package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"os"
)

func main() {
	// Optional: give the sink the same secret, and it checks every seal.
	secret := []byte(os.Getenv("SIGNING_SECRET"))

	log.Default().Printf("SIGNING_SECRET %s", secret)

	http.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		verdict := "not checked"
		if len(secret) > 0 {
			mac := hmac.New(sha256.New, secret)
			mac.Write(body)
			want := hex.EncodeToString(mac.Sum(nil))
			verdict = "invalid"
			if hmac.Equal([]byte(r.Header.Get("X-Signature")), []byte(want)) { // constant-time compare
				verdict = "valid"
			}
		}
		log.Printf("event received, signature %s: %s", verdict, body)
		w.WriteHeader(http.StatusNoContent)
	})

	log.Println("sink listening on :8080")
	log.Fatal(http.ListenAndServe(":8080", nil))
}
