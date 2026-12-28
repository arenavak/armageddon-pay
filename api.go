package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- what a project sees ----------

func (a *App) payJSON(p *Payment, pr *Project) map[string]any {
	m := map[string]any{
		"id": p.PID, "order_id": p.Ref, "project": pr.Name, "test": p.Test, "status": p.Status,
		"method": p.Method, "amount": decStr(p.Amount, p.Currency), "currency": p.Currency,
		"pay_amount": decStr(p.PayAmount, p.PayCurrency), "pay_currency": p.PayCurrency,
		"received": decStr(p.Received, p.PayCurrency), "remaining": decStr(p.Due(), p.PayCurrency),
		"fee": decStr(p.Fee, p.PayCurrency), "usd_rate": p.Rate, "description": p.Descr,
		"customer":   map[string]any{"id": p.CustID, "name": p.CustName, "telegram_id": p.CustTG},
		"created_at": p.CreatedAt, "expires_at": p.ExpiresAt, "paid_at": nil, "metadata": nil,
	}
	if p.Status == "paid" || p.Status == "refunded" {
		m["remaining"] = decStr(0, p.PayCurrency)
	}
	if p.PaidAt > 0 {
		m["paid_at"] = p.PaidAt
	}
	if p.Metadata != "" {
		m["metadata"] = json.RawMessage(p.Metadata)
	}
	if p.Network != "" {
		m["network"] = p.Network
	}
	if p.Issue != "" {
		m["issue"] = p.Issue
	}
	if p.Status == "rejected" && p.Note != "" {
		m["reason"] = p.Note
	}
	if p.Status == "pending" || p.Status == "review" {
		m["instructions"] = p.Info() // what to show the customer
	}
	if t := p.InfoStr("tx_hash"); t != "" {
		m["tx_hash"] = t
	}
	if r := a.refunded(p.ID); r > 0 {
		m["refunded"] = decStr(r, p.PayCurrency)
	}
	return m
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func apiFail(w http.ResponseWriter, e *APIError) { writeJSON(w, e.HTTP, map[string]any{"error": e}) }

func toAPIError(err error) *APIError {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae
	}
	if errors.Is(err, errState) {
		return &APIError{409, "wrong_status", err.Error()}
	}
	return &APIError{409, "not_possible", err.Error()}
}

// ---------- limits ----------

type limiter struct {
	mu   sync.Mutex
	hits map[string]*bucket
}
type bucket struct {
	n  int
	at time.Time
}

// allow permits n calls a minute per key.
func (l *limiter) allow(key string, n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := time.Now()
	if len(l.hits) > 5000 {
		for k, b := range l.hits {
			if t.Sub(b.at) > time.Minute {
				delete(l.hits, k)
			}
		}
	}
	b := l.hits[key]
	if b == nil || t.Sub(b.at) > time.Minute {
		b = &bucket{0, t}
		l.hits[key] = b
	}
	b.n++
	return b.n <= n
}

// clientIP believes X-Forwarded-For only when the service is told that it runs
// behind a proxy (ARMPAY_TRUST_PROXY=1), and only from a private address. The proxy
// appends the real peer, so the last entry counts.
func (w *Web) clientIP(r *http.Request) string {
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(h)
	if f := r.Header.Get("X-Forwarded-For"); w.app.trustProxy && f != "" && ip != nil && (ip.IsPrivate() || ip.IsLoopback()) {
		parts := strings.Split(f, ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}
	return h
}

func ipAllowed(list, ip string) bool {
	items := strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == '\n' || r == ' ' || r == '\r' })
	if len(items) == 0 {
		return true
	}
	x := net.ParseIP(ip)
	for _, it := range items {
		if it == ip {
			return true
		}
		if _, n, err := net.ParseCIDR(it); err == nil && x != nil && n.Contains(x) {
			return true
		}
	}
	return false
}

// ---------- routes ----------

type apiFn func(w http.ResponseWriter, r *http.Request, pr *Project)

func (w *Web) api(fn apiFn) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		ip := w.clientIP(r)
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !strings.HasPrefix(tok, "ap_") {
			apiFail(rw, &APIError{401, "unauthorized", "send the project token: Authorization: Bearer ap_…"})
			return
		}
		pr, err := w.app.store.ProjectByToken(hashToken(strings.TrimSpace(tok)))
		if err != nil {
			if !w.limit.allow("bad"+ip, 30) {
				apiFail(rw, &APIError{429, "too_many_requests", "too many wrong tokens"})
				return
			}
			apiFail(rw, &APIError{401, "unauthorized", "unknown token"})
			return
		}
		if !ipAllowed(pr.AllowIPs, ip) {
			apiFail(rw, &APIError{403, "ip_not_allowed", "this server address (" + ip + ") is not on the project's list"})
			return
		}
		if !pr.Enabled {
			apiFail(rw, &APIError{403, "project_disabled", "this project is switched off"})
			return
		}
		if !w.limit.allow("p"+itoa(pr.ID), 300) {
			apiFail(rw, &APIError{429, "too_many_requests", "at most 300 calls a minute"})
			return
		}
		fn(rw, r, pr)
	}
}

func (w *Web) apiRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/project", w.api(w.apiProject))
	mux.HandleFunc("GET /api/v1/methods", w.api(w.apiMethods))
	mux.HandleFunc("GET /api/v1/rates", w.api(w.apiRates))
	mux.HandleFunc("GET /api/v1/balances", w.api(w.apiBalances))
	mux.HandleFunc("GET /api/v1/balances/{method}", w.api(w.apiBalance))
	mux.HandleFunc("GET /api/v1/balances/{method}/{id}", w.api(w.apiBalance))
	mux.HandleFunc("POST /api/v1/payments", w.api(w.apiCreate))
	mux.HandleFunc("GET /api/v1/payments", w.api(w.apiList))
	mux.HandleFunc("GET /api/v1/payments/{id}", w.api(w.apiGet))
	mux.HandleFunc("POST /api/v1/payments/{id}/receipt", w.api(w.apiReceipt))
	mux.HandleFunc("POST /api/v1/payments/{id}/check", w.api(w.apiCheck))
	mux.HandleFunc("POST /api/v1/payments/{id}/cancel", w.api(w.apiCancel))
	mux.HandleFunc("POST /api/v1/payments/{id}/refund", w.api(w.apiRefund))
	mux.HandleFunc("POST /api/v1/payments/{id}/simulate", w.api(w.apiSimulate))
	mux.HandleFunc("/api/", func(rw http.ResponseWriter, r *http.Request) {
		apiFail(rw, &APIError{404, "not_found", "no such endpoint: " + r.Method + " " + r.URL.Path})
	})
	mux.HandleFunc("POST /hook/tronado", w.tronadoHook)
	mux.HandleFunc("POST /hook/crypto", w.cryptoHook)
}

func (w *Web) apiProject(rw http.ResponseWriter, r *http.Request, pr *Project) {
	writeJSON(rw, 200, map[string]any{"id": pr.ID, "name": pr.Name, "test": pr.TestMode, "callback_url": pr.CallbackURL, "expires_in": pr.ExpireMin, "currencies": currencies()})
}

// apiMethods lists the methods; with ?amount=&currency= also what each would cost.
func (w *Web) apiMethods(rw http.ResponseWriter, r *http.Request, pr *Project) {
	a := w.app
	amt, cur := r.URL.Query().Get("amount"), strings.ToUpper(r.URL.Query().Get("currency"))
	var n int64
	if amt != "" {
		if !validCurrency(cur) {
			apiFail(rw, bad("unknown_currency", "currency must be one of %s", strings.Join(currencies(), ", ")))
			return
		}
		var err error
		if n, err = parseDec(amt, cur); err != nil {
			apiFail(rw, bad("bad_amount", "amount: %v", err))
			return
		}
	}
	pms := a.store.ProjMethods(pr.ID)
	list := []map[string]any{}
	for _, m := range allMethods {
		if !pms[m].Enabled || (!pr.TestMode && (!a.store.GetBool("m_"+m) || !a.configured(m))) {
			continue
		}
		x := map[string]any{"method": m, "name": methodName(m), "pay_currency": payCurrency(m), "fee_percent": pms[m].FeePct, "available": true}
		lo, hi := a.limits(pms[m], m)
		if lo > 0 {
			x["min"] = decStr(lo, payCurrency(m))
		}
		if hi > 0 {
			x["max"] = decStr(hi, payCurrency(m))
		}
		if m == "crypto" {
			nets := []map[string]string{}
			for _, c := range a.cryptoChains() {
				nets = append(nets, map[string]string{"network": c, "name": cryptoNets[c], "asset": "USDT"})
			}
			x["networks"] = nets
		}
		if amt != "" {
			q, e := a.quote(pr, n, cur, m)
			if e == nil && m == "card" && !pr.TestMode {
				_, e = a.pickCardDry(pr, q.PayAmount)
			}
			if e != nil {
				x["available"], x["reason"], x["message"] = false, e.Code, e.Msg
			} else {
				x["pay_amount"], x["fee"] = decStr(q.PayAmount, q.PayCurrency), decStr(q.Fee, q.PayCurrency)
			}
		}
		list = append(list, x)
	}
	writeJSON(rw, 200, map[string]any{"methods": list})
}

// pickCardDry answers "would a card have room" without moving the rotation.
func (a *App) pickCardDry(pr *Project, amount int64) (*Card, *APIError) {
	cards, _ := a.store.Cards(true)
	only := a.store.ProjCards(pr.ID)
	full := false
	for _, c := range cards {
		if len(only) > 0 && !only[c.ID] {
			continue
		}
		if c.DailyLimit == 0 || c.Used+amount <= c.DailyLimit {
			return c, nil
		}
		full = true
	}
	if full {
		return nil, bad("card_limit_reached", "every card of this project has reached its daily limit")
	}
	return nil, bad("method_unavailable", "no bank card is available for this project")
}

func (w *Web) apiRates(rw http.ResponseWriter, r *http.Request, pr *Project) {
	out := map[string]any{}
	for _, c := range currencies() {
		if v, err := w.app.rates.perUSD(c, pr); err == nil {
			if decimals(c) == 2 {
				v /= 100
			}
			out[c] = v
		}
	}
	writeJSON(rw, 200, map[string]any{"base": "USD", "rates": out, "updated_at": w.app.store.GetInt("rate_last_at")})
}

func (w *Web) apiCreate(rw http.ResponseWriter, r *http.Request, pr *Project) {
	var b struct {
		Amount      json.RawMessage `json:"amount"`
		Currency    string          `json:"currency"`
		Method      string          `json:"method"`
		Network     string          `json:"network"`
		OrderID     any             `json:"order_id"`
		Description string          `json:"description"`
		CallbackURL string          `json:"callback_url"`
		Metadata    json.RawMessage `json:"metadata"`
		ExpiresIn   int64           `json:"expires_in"`
		Idem        string          `json:"idempotency_key"`
		Customer    struct {
			ID   any    `json:"id"`
			Name string `json:"name"`
			TG   int64  `json:"telegram_id"`
		} `json:"customer"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 64<<10))
	dec.UseNumber() // big ids keep every digit
	if err := dec.Decode(&b); err != nil {
		apiFail(rw, bad("bad_json", "the body is not valid JSON: %v", err))
		return
	}
	str := func(v any) string {
		if v == nil {
			return ""
		}
		return fmt.Sprint(v)
	}
	if h := r.Header.Get("Idempotency-Key"); h != "" {
		b.Idem = h
	}
	if string(b.Metadata) == "null" {
		b.Metadata = nil
	}
	p, fresh, e := w.app.Create(pr, CreateReq{Amount: strings.Trim(string(b.Amount), `"`), Currency: b.Currency, Method: b.Method, Network: b.Network, OrderID: str(b.OrderID),
		Description: b.Description, CustID: str(b.Customer.ID), CustName: b.Customer.Name, CustTG: b.Customer.TG, CallbackURL: b.CallbackURL,
		Metadata: b.Metadata, ExpiresIn: b.ExpiresIn, Idem: b.Idem})
	if e != nil {
		apiFail(rw, e)
		return
	}
	code := 201
	if !fresh {
		code = 200
	}
	writeJSON(rw, code, w.app.payJSON(p, pr))
}

// find returns a payment only to the project that owns it.
func (w *Web) find(rw http.ResponseWriter, r *http.Request, pr *Project) *Payment {
	p, err := w.app.store.payOne(`WHERE pid=? AND project_id=?`, r.PathValue("id"), pr.ID)
	if err != nil {
		apiFail(rw, &APIError{404, "not_found", "this project has no such payment"})
		return nil
	}
	return p
}

func (w *Web) reply(rw http.ResponseWriter, id int64, pr *Project) {
	p, err := w.app.store.Payment(id)
	if err != nil {
		apiFail(rw, &APIError{500, "internal", "could not read the payment"})
		return
	}
	writeJSON(rw, 200, w.app.payJSON(p, pr))
}

func (w *Web) apiGet(rw http.ResponseWriter, r *http.Request, pr *Project) {
	if p := w.find(rw, r, pr); p != nil {
		writeJSON(rw, 200, w.app.payJSON(p, pr))
	}
}

func (w *Web) apiList(rw http.ResponseWriter, r *http.Request, pr *Project) {
	q := r.URL.Query()
	where, args := `WHERE project_id=?`, []any{pr.ID}
	if v := q.Get("order_id"); v != "" {
		where += ` AND ref=?`
		args = append(args, v)
	}
	if v := q.Get("status"); v != "" {
		where += ` AND status=?`
		args = append(args, v)
	}
	if v := q.Get("customer_id"); v != "" {
		where += ` AND cust_id=?`
		args = append(args, v)
	}
	if v := q.Get("before"); v != "" {
		where += ` AND id<(SELECT id FROM payments WHERE pid=?)`
		args = append(args, v)
	}
	n, _ := strconv.Atoi(q.Get("limit"))
	if n <= 0 || n > 100 {
		n = 25
	}
	list, err := w.app.store.Payments(where+` ORDER BY id DESC LIMIT `+strconv.Itoa(n), args...)
	if err != nil {
		apiFail(rw, &APIError{500, "internal", "could not read the payments"})
		return
	}
	out := []map[string]any{}
	for _, p := range list {
		out = append(out, w.app.payJSON(p, pr))
	}
	writeJSON(rw, 200, map[string]any{"payments": out})
}

// apiReceipt takes multipart (file, note) or JSON {"file_base64","note"}.
func (w *Web) apiReceipt(rw http.ResponseWriter, r *http.Request, pr *Project) {
	p := w.find(rw, r, pr)
	if p == nil {
		return
	}
	var data []byte
	var note string
	r.Body = http.MaxBytesReader(rw, r.Body, maxReceipt*4/3+(1<<20))
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			apiFail(rw, bad("bad_file", "could not read the upload (at most 10 MB)"))
			return
		}
		defer r.MultipartForm.RemoveAll()
		note = r.FormValue("note")
		if f, _, err := r.FormFile("file"); err == nil {
			data, err = io.ReadAll(io.LimitReader(f, maxReceipt+1))
			f.Close()
			if err != nil {
				apiFail(rw, bad("bad_file", "could not read the upload"))
				return
			}
		}
	} else {
		var b struct {
			File string `json:"file_base64"`
			Note string `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			apiFail(rw, bad("bad_json", "send multipart/form-data, or JSON with file_base64"))
			return
		}
		note = b.Note
		if i := strings.Index(b.File, ";base64,"); i >= 0 {
			b.File = b.File[i+8:]
		}
		var err error
		if data, err = base64.StdEncoding.DecodeString(b.File); err != nil {
			apiFail(rw, bad("bad_file", "file_base64 is not valid base64"))
			return
		}
	}
	if len(data) > maxReceipt {
		apiFail(rw, &APIError{413, "file_too_large", "the receipt is larger than 10 MB"})
		return
	}
	if err := w.app.AddReceipt(p.ID, data, note); err != nil {
		apiFail(rw, toAPIError(err))
		return
	}
	w.reply(rw, p.ID, pr)
}

// apiCheck is the "I have paid" button: ask the gateway right now.
func (w *Web) apiCheck(rw http.ResponseWriter, r *http.Request, pr *Project) {
	p := w.find(rw, r, pr)
	if p == nil {
		return
	}
	if p.Status == "pending" && !p.Test && now()-p.GwChecked >= 3 {
		if err := w.app.checkGateway(p); err != nil {
			log.Printf("check %s: %v", p.PID, err)
		}
	}
	w.reply(rw, p.ID, pr)
}

func (w *Web) apiCancel(rw http.ResponseWriter, r *http.Request, pr *Project) {
	p := w.find(rw, r, pr)
	if p == nil {
		return
	}
	if err := w.app.Cancel(p.ID, "API"); err != nil {
		apiFail(rw, toAPIError(err))
		return
	}
	w.reply(rw, p.ID, pr)
}

// apiRefund records money the project gave back. It moves no money.
func (w *Web) apiRefund(rw http.ResponseWriter, r *http.Request, pr *Project) {
	p := w.find(rw, r, pr)
	if p == nil {
		return
	}
	var b struct {
		Amount json.RawMessage `json:"amount"` // in pay_currency
		Note   string          `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 8192)).Decode(&b); err != nil {
		apiFail(rw, bad("bad_json", "send {\"amount\":\"10000\",\"note\":\"why\"}"))
		return
	}
	amt, err := parseDec(strings.Trim(string(b.Amount), `"`), p.PayCurrency)
	if err != nil || amt <= 0 {
		apiFail(rw, bad("bad_amount", "amount must be above zero, in %s", p.PayCurrency))
		return
	}
	if len(b.Note) > 1000 {
		apiFail(rw, bad("too_long", "note is longer than 1000 bytes"))
		return
	}
	if err := w.app.Refund(p.ID, amt, b.Note, "API"); err != nil {
		apiFail(rw, toAPIError(err))
		return
	}
	w.reply(rw, p.ID, pr)
}

// apiSimulate plays the gateway for test projects.
func (w *Web) apiSimulate(rw http.ResponseWriter, r *http.Request, pr *Project) {
	p := w.find(rw, r, pr)
	if p == nil {
		return
	}
	if !p.Test {
		apiFail(rw, &APIError{403, "not_a_test", "only payments of a test project can be simulated"})
		return
	}
	var b struct {
		Result string `json:"result"` // paid | expired
		Amount string `json:"amount"` // optional: what "arrived", in pay_currency
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&b); err != nil {
		apiFail(rw, bad("bad_json", "send {\"result\":\"paid\"}"))
		return
	}
	var err error
	switch b.Result {
	case "paid":
		got := p.Due()
		if b.Amount != "" {
			if got, err = parseDec(b.Amount, p.PayCurrency); err != nil {
				apiFail(rw, bad("bad_amount", "amount: %v", err))
				return
			}
		}
		if p.Method == "card" {
			apiFail(rw, bad("card_needs_receipt", "card payments are settled by sending a receipt and approving it"))
			return
		}
		err = w.app.Settle(p.ID, p.GwID, got, "Simulator")
	case "expired":
		_, err = w.app.Expire(p.ID, "Simulated")
	default:
		apiFail(rw, bad("bad_result", "result must be paid or expired"))
		return
	}
	if err != nil {
		apiFail(rw, toAPIError(err))
		return
	}
	w.reply(rw, p.ID, pr)
}

// ---------- gateway webhooks: only a hint, except Tronado's signed one ----------

func (w *Web) tronadoHook(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if !w.app.verifyTronado(body, r.Header.Get("X-Tronado-Sig")) {
		writeJSON(rw, 401, map[string]string{"error": "bad signature"})
		return
	}
	var evt struct {
		PaymentID     string `json:"PaymentID"` // the decoder ignores case, so PaymentId fits too
		IsPaid        bool   `json:"IsPaid"`
		OrderStatusID int    `json:"OrderStatusID"`
	}
	_ = json.Unmarshal(body, &evt)
	if evt.PaymentID != "" && (evt.IsPaid || evt.OrderStatusID == 30) {
		if p, err := w.app.store.payOne(`WHERE gw_id=?`, "tronado:"+evt.PaymentID); err == nil {
			if err := w.app.Settle(p.ID, p.GwID, p.Due(), "Tronado"); err != nil {
				log.Printf("tronado %s: %v", p.PID, err)
				writeJSON(rw, 500, map[string]string{"error": "try again"})
				return
			}
		} else {
			log.Printf("tronado: unknown payment %.80q", evt.PaymentID)
		}
	}
	writeJSON(rw, 200, map[string]bool{"ok": true})
}

func (w *Web) cryptoHook(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if !w.app.verifyCrypto(body, r.Header.Get("X-Signature")) {
		writeJSON(rw, 401, map[string]string{"error": "bad signature"})
		return
	}
	var evt struct {
		InvoiceID string `json:"invoice_id"`
	}
	_ = json.Unmarshal(body, &evt)
	if p, err := w.app.store.payOne(`WHERE gw_id=?`, "crypto:"+evt.InvoiceID); err == nil {
		go func() { // read the real state from the gateway instead of trusting the message
			if err := w.app.checkGateway(p); err != nil {
				log.Printf("crypto hook %s: %v", p.PID, err)
			}
		}()
	}
	writeJSON(rw, 200, map[string]bool{"ok": true})
}
