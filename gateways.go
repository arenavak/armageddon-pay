package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

var allMethods = []string{"atlas", "card", "crypto", "tronado"}

var stdNames = map[string]string{"atlas": "AtlasPay", "card": "Card to card", "crypto": "Crypto", "tronado": "Tronado", "legacy": "Imported"}

func methodName(m string) string {
	if n := look().Names[m]; n != "" {
		return n
	}
	if n := stdNames[m]; n != "" {
		return T(n)
	}
	return m
}

// payCurrency: what the customer actually sends with this method.
func payCurrency(m string) string {
	if m == "crypto" {
		return USD
	}
	return IRT
}

var cryptoNets = map[string]string{"tron": "TRON (TRC20)", "ton": "TON", "bsc": "BNB Chain (BEP20)"}

func (a *App) cryptoChains() []string {
	var out []string
	for _, c := range strings.Split(a.store.Get("crypto_chains"), ",") {
		if c = strings.TrimSpace(c); cryptoNets[c] != "" {
			out = append(out, c)
		}
	}
	return out
}

// configured: the keys this method needs are present.
func (a *App) configured(m string) bool {
	s := a.store
	switch m {
	case "atlas":
		return s.Get("atlas_key") != ""
	case "tronado":
		return s.Get("tronado_key") != "" && s.Get("tronado_wallet") != "" && s.Get("tronado_ipn_key") != ""
	case "crypto":
		return s.Get("crypto_key") != "" && s.Get("crypto_url") != "" && len(a.cryptoChains()) > 0
	case "card":
		c, _ := s.Cards(true)
		return len(c) > 0
	}
	return false
}

func (a *App) payClient(flag string, timeout time.Duration) (*http.Client, error) {
	proxy := ""
	if a.store.GetBool(flag) {
		proxy = a.store.Get("pay_proxy")
	}
	return proxyClient(proxy, timeout)
}

func (a *App) atlas() (*Atlas, error) {
	proxy := ""
	if a.store.GetBool("atlas_proxy") {
		proxy = a.store.Get("pay_proxy")
	}
	return newAtlas(a.store.Get("atlas_key"), proxy)
}

// ---------- Tronado ----------

var coingeckoURL = "https://api.coingecko.com/api/v3/simple/price?ids=tron&vs_currencies=usd"

var trxCache struct {
	sync.Mutex
	usd float64
	at  time.Time
}

func trxUSD() (float64, error) {
	trxCache.Lock()
	defer trxCache.Unlock()
	if trxCache.usd > 0 && time.Since(trxCache.at) < time.Minute {
		return trxCache.usd, nil
	}
	var j struct {
		Tron struct {
			USD float64 `json:"usd"`
		} `json:"tron"`
	}
	if err := getJSON(coingeckoURL, &j); err != nil {
		return 0, fmt.Errorf("TRX price: %w", err)
	}
	if j.Tron.USD <= 0 {
		return 0, errors.New("TRX price unavailable")
	}
	trxCache.usd, trxCache.at = j.Tron.USD, time.Now()
	return j.Tron.USD, nil
}

func (a *App) tronadoCreate(paymentID string, usdCents int64) (link, estimated string, err error) {
	st := a.store
	price, err := trxUSD()
	if err != nil {
		return "", "", err
	}
	trx := math.Round(float64(usdCents)/100/price*1e6) / 1e6
	hc, err := a.payClient("tronado_proxy", 25*time.Second)
	if err != nil {
		return "", "", err
	}
	body, _ := json.Marshal(map[string]any{"PaymentID": paymentID, "WalletAddress": st.Get("tronado_wallet"), "TronAmount": trx,
		"CallbackUrl": st.Get("public_url") + "/hook/tronado"})
	req, err := http.NewRequest("POST", strings.TrimRight(st.Get("tronado_base"), "/")+"/api/v5/GetOrderToken?wageFromBusinessPercentage="+st.Get("tronado_wage"), bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("x-api-key", st.Get("tronado_key"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("Tronado unreachable: %w", err)
	}
	defer resp.Body.Close()
	var j struct {
		IsSuccessful *bool  `json:"IsSuccessful"`
		Code         any    `json:"Code"`
		Message      string `json:"Message"`
		Data         struct {
			Token                string `json:"Token"`
			FullPaymentURL       string `json:"FullPaymentUrl"`
			EstimatedTomanAmount any    `json:"EstimatedTomanAmount"`
		} `json:"Data"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(raw, &j)
	if resp.StatusCode >= 300 || (j.IsSuccessful != nil && !*j.IsSuccessful) || j.Data.Token == "" {
		return "", "", fmt.Errorf("Tronado HTTP %d %v: %s", resp.StatusCode, j.Code, j.Message)
	}
	link = j.Data.FullPaymentURL
	if link == "" {
		link = "https://t.me/tronado_robot/customerpayment?startapp=" + j.Data.Token
	}
	return link, fmt.Sprint(j.Data.EstimatedTomanAmount), nil
}

func (a *App) verifyTronado(body []byte, sig string) bool {
	key := a.store.Get("tronado_ipn_key")
	if key == "" || sig == "" {
		return false
	}
	m := hmac.New(sha512.New, []byte(key))
	m.Write(body)
	return hmac.Equal([]byte(hex.EncodeToString(m.Sum(nil))), []byte(strings.ToLower(strings.TrimSpace(sig))))
}

// ---------- crypto gateway (own service) ----------

type cryptoInvoice struct {
	ID       string `json:"id"`
	Chain    string `json:"chain"`
	Asset    string `json:"asset"`
	Amount   string `json:"amount_asset"`
	Received string `json:"amount_received"`
	Address  string `json:"deposit_address"`
	Status   string `json:"status"`
	TxHash   string `json:"tx_hash"`
}

func (a *App) cryptoReq(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(a.store.Get("crypto_url"), "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.store.Get("crypto_key"))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("crypto gateway unreachable: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("crypto gateway HTTP %d: %.200s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (a *App) verifyCrypto(body []byte, sig string) bool {
	key := a.store.Get("crypto_secret")
	if key == "" || sig == "" {
		return false
	}
	m := hmac.New(sha256.New, []byte(key))
	m.Write(body)
	return hmac.Equal([]byte(hex.EncodeToString(m.Sum(nil))), []byte(strings.TrimSpace(sig)))
}

// ---------- starting a payment at its gateway ----------

// gwError carries a stable code for the project next to the text for the admin.
type gwError struct {
	Code, Msg string
	Quiet     bool // expected refusals do not alarm the admin
}

func (e *gwError) Error() string { return e.Msg }

// startGateway asks the gateway for whatever is still due and stores what the
// customer needs to see.
func (a *App) startGateway(p *Payment) error {
	due := p.Due()
	info := map[string]any{}
	gw := ""
	// The random payment id, not the row number: a gateway gives back the old order for
	// a reference it has seen, and another copy of this database repeats row numbers.
	ref := fmt.Sprintf("armpay-%s-%d", p.PID, p.Part)
	switch {
	case p.Method == "card":
		c, err := a.store.Card(p.CardID)
		if err != nil {
			return err
		}
		info = map[string]any{"type": "card", "card_number": cleanCard(c.Number), "card_holder": c.Holder, "bank": c.Bank, "receipt_required": true}
	case p.Test: // simulated gateways of a test project
		gw = "test:" + ref
		switch p.Method {
		case "atlas":
			info = map[string]any{"type": "atlaspay", "link": "https://example.com/test-payment", "tracking_code": "TEST-" + itoa(p.ID),
				"card_number": "6037990000000006", "card_holder": "Test Holder", "bank": "Test Bank"}
		case "crypto":
			info = map[string]any{"type": "crypto", "network": p.Network, "network_name": cryptoNets[p.Network], "asset": "USDT", "amount": decStr(due, USD),
				"address": "TEST-ADDRESS-DO-NOT-PAY-" + itoa(p.ID)}
		case "tronado":
			info = map[string]any{"type": "link", "link": "https://example.com/test-payment"}
		}
	case p.Method == "atlas":
		at, err := a.atlas()
		if err != nil {
			return err
		}
		o, err := at.Create(ref, due, p.CustTG, "")
		if err != nil {
			s := err.Error()
			switch {
			case strings.Contains(s, "لغو مکرر") || strings.Contains(s, "repeated cancel"):
				return &gwError{"customer_blocked", "AtlasPay refuses this customer for good (too many cancelled payments). Offer another method.", true}
			case strings.Contains(s, "unpaid") || strings.Contains(s, "پرداخت‌نشده"):
				return &gwError{"customer_has_open_payment", "The customer still has an open AtlasPay payment. It must be paid or expire first.", true}
			}
			return err
		}
		gw = "atlas:" + itoa(o.OrderID)
		info = map[string]any{"type": "atlaspay", "link": o.CustomerLink, "receipt_link": o.ReceiptBotLink, "tracking_code": o.TrackingCode,
			"card_number": cleanCard(o.CardNumber), "card_holder": o.CardHolderName, "bank": o.BankName}
		if o.TotalAmountToman > 0 && o.TotalAmountToman != due { // AtlasPay may adjust the total
			p.PayAmount = p.Received + o.TotalAmountToman
			if err := a.store.Update(p.ID, map[string]any{"pay_amount": p.PayAmount}); err != nil {
				return err
			}
		}
	case p.Method == "crypto":
		var inv cryptoInvoice
		err := a.cryptoReq("POST", "/api/invoices", map[string]any{
			"amount_usd": float64(due) / 100, "chain": p.Network, "asset": "USDT",
			"callback_url": a.store.Get("public_url") + "/hook/crypto",
			"metadata":     map[string]any{"source": "armpay", "payment": p.PID}, "idempotency_key": ref,
		}, &inv)
		if err != nil {
			return err
		}
		if inv.ID == "" || inv.Address == "" {
			return errors.New("crypto gateway returned an incomplete invoice")
		}
		// never show a customer an address or amount that belongs to something else
		if n, err := strconv.ParseFloat(inv.Amount, 64); err != nil || math.Abs(n-float64(due)/100) > float64(due)/100*0.03+0.01 || inv.Chain != "" && inv.Chain != p.Network || inv.Status != "" && inv.Status != "pending" {
			return fmt.Errorf("crypto gateway returned a different invoice (%s %s on %s, %s)", inv.Amount, inv.Asset, inv.Chain, inv.Status)
		}
		gw = "crypto:" + inv.ID
		info = map[string]any{"type": "crypto", "network": p.Network, "network_name": cryptoNets[p.Network], "asset": inv.Asset, "amount": inv.Amount, "address": inv.Address}
	case p.Method == "tronado":
		usd, err := a.rates.Convert(due, IRT, USD, a.projectOf(p))
		if err != nil {
			return err
		}
		link, est, err := a.tronadoCreate(ref, usd)
		if err != nil {
			return err
		}
		gw = "tronado:" + ref
		info = map[string]any{"type": "link", "link": link}
		if f, err := strconv.ParseFloat(est, 64); err == nil && f > 0 {
			info["estimated_toman"] = int64(f)
		}
	}
	b, _ := json.Marshal(info)
	p.GwID, p.GwInfo, p.GwState = gw, string(b), ""
	return a.store.Update(p.ID, map[string]any{"gw_id": gw, "gw_info": p.GwInfo, "gw_state": "", "gw_checked": now()})
}

// checkGateway asks the gateway about one payment and settles it.
func (a *App) checkGateway(p *Payment) error {
	kind, id, _ := strings.Cut(p.GwID, ":")
	_ = a.store.Update(p.ID, map[string]any{"gw_checked": now()})
	switch kind {
	case "atlas":
		at, err := a.atlas()
		if err != nil {
			return err
		}
		s, err := at.Status(id)
		if err != nil {
			return err
		}
		switch {
		case atlasPaid(s.Status):
			got := p.Due()
			if s.ActualReceivedAmount != nil && (s.RequiresManualDelivery || *s.ActualReceivedAmount > 0) {
				got = *s.ActualReceivedAmount
			} else if s.RequiresManualDelivery {
				got = 0 // AtlasPay says "check by hand" without telling how much
			}
			return a.Settle(p.ID, p.GwID, got, "AtlasPay")
		case atlasDead(s.Status):
			_, err = a.Expire(p.ID, "AtlasPay: "+s.Status)
			return err
		}
	case "crypto":
		var inv cryptoInvoice
		if err := a.cryptoReq("GET", "/api/invoices/"+id, nil, &inv); err != nil {
			return err
		}
		switch inv.Status {
		case "confirmed", "underpaid":
			got, want := p.Due(), p.Due()
			r, err1 := strconv.ParseFloat(inv.Received, 64)
			t, err2 := strconv.ParseFloat(inv.Amount, 64)
			if err1 == nil && err2 == nil && t > 0 && (inv.Status == "underpaid" || r > t*1.01) {
				got = int64(math.Floor(float64(want)*r/t + 1e-6))
			}
			if inv.TxHash != "" {
				_ = a.mergeInfo(p.ID, "tx_hash", inv.TxHash)
			}
			return a.Settle(p.ID, p.GwID, got, "Crypto")
		case "paid": // on the chain, waiting for confirmations
			if p.GwState != "seen" {
				_ = a.store.Update(p.ID, map[string]any{"gw_state": "seen"})
				a.store.AddEvent(p.ID, p.ProjectID, "gateway", "Transfer seen on the blockchain, waiting for confirmations", "Crypto")
			}
		}
	}
	return nil
}

func (a *App) mergeInfo(id int64, k string, v any) error {
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	m := p.Info()
	m[k] = v
	b, _ := json.Marshal(m)
	return a.store.Update(id, map[string]any{"gw_info": string(b)})
}

// testMethod is the "Test connection" button: it reads, it never opens a payment.
func (a *App) testMethod(m string) (string, error) {
	switch m {
	case "atlas":
		at, err := a.atlas()
		if err != nil {
			return "", err
		}
		acc, trx, err := at.Account()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(T("Connected as %s (%s), balance %.2f TRX"), acc.Name, acc.Status, trx), nil
	case "crypto":
		if err := a.cryptoReq("GET", "/api/invoices?status=paid", nil, nil); err != nil {
			return "", err
		}
		return "Connected, the API key is accepted", nil
	case "tronado":
		p, err := trxUSD()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(T("TRX price is readable ($%.4f). Tronado has no read-only call, so its key is only proven by a real payment."), p), nil
	}
	return "Nothing to test", nil
}
