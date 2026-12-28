package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// AtlasPay card-to-card gateway (https://api.atlaspay.space/api/v1). Amounts are
// Toman; the merchant is credited in TRX. Status is polled; the webhook is only a
// fast path because AtlasPay never retries it.
var atlasBase = "https://api.atlaspay.space/api/v1"

type Atlas struct {
	key string
	hc  *http.Client
}

func newAtlas(key, proxy string) (*Atlas, error) {
	hc, err := proxyClient(proxy, 25*time.Second)
	if err != nil {
		return nil, err
	}
	return &Atlas{key: key, hc: hc}, nil
}

func (a *Atlas) req(method, path string, body any, out any) error {
	if a.key == "" {
		return errors.New("AtlasPay API key is not set")
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, or(look().Atlas, atlasBase)+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", a.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return fmt.Errorf("AtlasPay unreachable: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := e.Message
		if msg == "" {
			msg = e.Error
		}
		switch resp.StatusCode {
		case 401:
			return errors.New("AtlasPay: invalid API key (401)")
		case 503:
			return errors.New("AtlasPay is temporarily unavailable (503)")
		}
		return fmt.Errorf("AtlasPay HTTP %d: %s", resp.StatusCode, msg)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

type AtlasOrder struct {
	OrderID          int64  `json:"orderId"`
	TrackingCode     string `json:"trackingCode"`
	TotalAmountToman int64  `json:"totalAmountToman"`
	CardNumberMasked string `json:"cardNumberMasked"`
	CardNumber       string `json:"cardNumber"`
	CardHolderName   string `json:"cardHolderName"`
	BankName         string `json:"bankName"`
	PaymentDeadline  string `json:"paymentDeadlineAt"`
	CustomerLink     string `json:"customerStartLink"`
	ReceiptBotLink   string `json:"receiptBotLink"`
}

func (a *Atlas) Create(ref string, amount, tgID int64, webhook string) (*AtlasOrder, error) {
	body := map[string]any{"merchantOrderRef": ref, "baseAmountToman": amount, "customerTelegramId": tgID}
	if webhook != "" {
		body["webhookUrl"] = webhook
	}
	var o AtlasOrder
	if err := a.req("POST", "/orders", body, &o); err != nil {
		return nil, err
	}
	if o.OrderID == 0 || o.CustomerLink == "" {
		return nil, errors.New("AtlasPay returned an incomplete order")
	}
	return &o, nil
}

type AtlasStatus struct {
	ID                     int64  `json:"id"`
	Status                 string `json:"status"`
	TotalAmountToman       int64  `json:"totalAmountToman"`
	ActualReceivedAmount   *int64 `json:"actualReceivedAmountToman"`
	RequiresManualDelivery bool   `json:"requiresManualDelivery"`
}

func (a *Atlas) Status(id string) (*AtlasStatus, error) {
	var s AtlasStatus
	err := a.req("GET", "/orders/"+id, nil, &s)
	return &s, err
}

type AtlasAccount struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

func (a *Atlas) Account() (*AtlasAccount, float64, error) {
	var acc struct {
		Data AtlasAccount `json:"data"`
	}
	if err := a.req("GET", "/account", nil, &acc); err != nil {
		return nil, 0, err
	}
	var bal struct {
		Data struct {
			AvailableTrx float64 `json:"availableTrx"`
		} `json:"data"`
	}
	_ = a.req("GET", "/balance", nil, &bal)
	return &acc.Data, bal.Data.AvailableTrx, nil
}

func atlasPaid(status string) bool { return status == "confirmed" || status == "settled" }
func atlasDead(status string) bool {
	return status == "rejected" || status == "expired" || status == "cancelled"
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
