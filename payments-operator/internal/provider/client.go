package provider

import (
	"bytes"
	"context"
	// jsonv2 "encoding/json/v2"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

type Account struct {
	ID     string `json:"id"`
	KYC    string `json:"kyc"` // pending | approved | rejected
	Frozen bool   `json:"frozen"`
}

type NewAccount struct {
	Reference string `json:"reference"`
	Name      string `json:"name"`
	Country   string `json:"country"`
	Currency  string `json:"currency"`
}

type Key struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

type Client interface {
	CreateAccount(ctx context.Context, idemKey string, in NewAccount) (Account, error)
	GetAccount(ctx context.Context, id string) (Account, error)
	FindByReference(ctx context.Context, ref string) (*Account, error) // nil if none
	CloseAccount(ctx context.Context, id string) error                 // nil if already closed
	SetFrozen(ctx context.Context, id string, frozen bool) error
	CreateKey(ctx context.Context, id, idemKey string) (Key, error)
	RevokeKey(ctx context.Context, id, keyID string) error // nil if already gone
}

var ErrNotFound = errors.New("provider: not found")

type HTTPClient struct {
	BaseURL string
	HTTP    *http.Client // with a Timeout: a hung call blocks a worker
}

func (c *HTTPClient) CreateAccount(ctx context.Context, idemKey string, in NewAccount) (Account, error) {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/accounts", bytes.NewReader(body))
	if err != nil {
		return Account{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idemKey)
	var out Account
	return out, c.do(req, &out)
}

func (c *HTTPClient) GetAccount(ctx context.Context, id string) (Account, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/accounts/"+url.PathEscape(id), nil)
	if err != nil {
		return Account{}, err
	}
	var out Account
	return out, c.do(req, &out)
}

func (c *HTTPClient) FindByReference(ctx context.Context, ref string) (*Account, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/accounts?reference="+url.QueryEscape(ref), nil)
	if err != nil {
		return nil, err
	}
	var out Account
	switch err := c.do(req, &out); {
	case errors.Is(err, ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &out, nil
}

func (c *HTTPClient) CloseAccount(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/accounts/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	if err := c.do(req, nil); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil // closed now, or already closed: both are success
}

func (c *HTTPClient) SetFrozen(ctx context.Context, id string, frozen bool) error {

	action := "unfreeze"
	if frozen {
		action = "freeze"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/accounts/"+url.PathEscape(id)+"/"+action, nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

func (c *HTTPClient) CreateKey(ctx context.Context, id, idemKey string) (Key,
	error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/accounts/"+url.PathEscape(id)+"/keys", nil)
	if err != nil {
		return Key{}, err
	}
	req.Header.Set("Idempotency-Key", idemKey)
	var k Key
	return k, c.do(req, &k)
}
func (c *HTTPClient) RevokeKey(ctx context.Context, id, keyID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		c.BaseURL+"/accounts/"+url.PathEscape(id)+"/keys/"+url.PathEscape(keyID),
		nil)
	if err != nil {
		return err
	}
	if err := c.do(req, nil); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}
func (c *HTTPClient) do(req *http.Request, out any) error {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode >= 300:
		return fmt.Errorf("provider: %s %s: %s", req.Method, req.URL.Path, resp.Status)
	case out != nil:
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}
