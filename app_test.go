package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// world is the service with fake versions of everything outside it.
type world struct {
	t   *testing.T
	a   *App
	web *httptest.Server
	tok string
	pr  *Project

	mu       sync.Mutex
	atlas    map[string]map[string]any
	atlasErr string
	crypto   map[string]map[string]any
	tgCalls  []tgCall
	tgDown   bool
	hooks    []hook
	hookCode int
	creates  int
}
type tgCall struct{ method, body string }
type hook struct {
	event, body, sig, ts string
}

const adminTG = 777

func newWorld(t *testing.T) *world {
	w := &world{t: t, atlas: map[string]map[string]any{}, crypto: map[string]map[string]any{}, hookCode: 200}
	st, err := openStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	outGap = time.Millisecond
	w.a = newApp(st, t.TempDir())
	fake := httptest.NewServer(http.HandlerFunc(w.outside))
	atlasBase, tgAPI = fake.URL+"/atlas", fake.URL+"/tg"
	coingeckoURL = fake.URL + "/gecko"
	for k, v := range map[string]string{"admin_chat_id": fmt.Sprint(adminTG), "bot_token": "1:T", "rate_last": "300000", "rate_last_at": itoa(now()), "fx_json": `{"EUR":0.9,"RUB":80,"AMD":400,"IRT":1}`, "fx_at": itoa(now()),
		"m_atlas": "1", "m_card": "1", "m_crypto": "1", "m_tronado": "1", "atlas_key": "k", "crypto_url": fake.URL + "/crypto", "crypto_key": "ck", "crypto_secret": "cs",
		"tronado_key": "tk", "tronado_ipn_key": "ipn", "tronado_wallet": "TW", "tronado_base": fake.URL + "/tronado", "admin_pass": hashPass("test-password"), "public_url": "https://pay.test"} {
		_ = st.Set(k, v)
	}
	_ = w.a.configureBot()
	_, _ = st.db.Exec(`INSERT INTO cards(number,holder,bank) VALUES('6037990000000006','Test Holder','Melli')`)
	tok, hash, hint := newToken()
	w.tok, w.pr = tok, &Project{Name: "Shop", Enabled: true, TokenHash: hash, TokenHint: hint, HookSecret: "whs_x", CallbackURL: fake.URL + "/shop/cb"}
	if err := st.AddProject(w.pr); err != nil {
		t.Fatal(err)
	}
	w.pr, _ = st.Project(w.pr.ID)
	w.web = httptest.NewServer(w.a.newWeb().routes())
	ctx, stop := t.Context(), func() {}
	go w.a.runCallbacks(ctx)
	go w.a.runOutbox(ctx)
	t.Cleanup(func() { stop(); w.web.Close(); fake.Close() })
	return w
}

func (w *world) outside(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var in map[string]any
	_ = json.Unmarshal(body, &in)
	w.mu.Lock()
	defer w.mu.Unlock()
	out := func(v any) { rw.Header().Set("Content-Type", "application/json"); _ = json.NewEncoder(rw).Encode(v) }
	p := r.URL.Path
	switch {
	case p == "/atlas/orders":
		w.creates++
		if w.atlasErr != "" {
			rw.WriteHeader(400)
			out(map[string]any{"message": w.atlasErr})
			return
		}
		id := fmt.Sprint(1000 + len(w.atlas))
		w.atlas[id] = map[string]any{"id": 1000 + len(w.atlas), "status": "pending", "totalAmountToman": in["baseAmountToman"], "ref": in["merchantOrderRef"]}
		out(map[string]any{"orderId": w.atlas[id]["id"], "trackingCode": "TR" + id, "totalAmountToman": in["baseAmountToman"], "cardNumber": "6219861000000000", "cardHolderName": "Atlas Holder", "customerStartLink": "https://t.me/x"})
	case strings.HasPrefix(p, "/atlas/orders/"):
		out(w.atlas[strings.TrimPrefix(p, "/atlas/orders/")])
	case p == "/crypto/api/invoices" && r.Method == "POST":
		w.creates++
		for _, old := range w.crypto { // the real gateway answers a known key with the old invoice
			if old["key"] == in["idempotency_key"] {
				out(old)
				return
			}
		}
		id := fmt.Sprintf("inv%d", len(w.crypto))
		w.crypto[id] = map[string]any{"id": id, "key": in["idempotency_key"], "chain": in["chain"], "asset": "USDT", "amount_asset": fmt.Sprintf("%.2f", in["amount_usd"]), "amount_received": "0", "deposit_address": "T" + id, "status": "pending"}
		out(w.crypto[id])
	case strings.HasPrefix(p, "/crypto/api/invoices/"):
		out(w.crypto[strings.TrimPrefix(p, "/crypto/api/invoices/")])
	case strings.HasPrefix(p, "/tronado/"):
		out(map[string]any{"IsSuccessful": true, "Data": map[string]any{"Token": "tok", "FullPaymentUrl": "https://tronado/pay", "EstimatedTomanAmount": 300000}})
	case p == "/gecko":
		out(map[string]any{"tron": map[string]any{"usd": 0.3}})
	case strings.HasPrefix(p, "/tg/"):
		m := p[strings.LastIndex(p, "/")+1:]
		if w.tgDown {
			rw.WriteHeader(502)
			return
		}
		w.tgCalls = append(w.tgCalls, tgCall{m, string(body)})
		out(map[string]any{"ok": true, "result": map[string]any{"message_id": len(w.tgCalls)}})
	case p == "/shop/cb":
		w.hooks = append(w.hooks, hook{r.Header.Get("X-ArmPay-Event"), string(body), r.Header.Get("X-ArmPay-Signature"), r.Header.Get("X-ArmPay-Timestamp")})
		rw.WriteHeader(w.hookCode)
	default:
		rw.WriteHeader(404)
	}
}

func (w *world) call(method, path string, body any, want int) map[string]any {
	w.t.Helper()
	return w.callAs(w.tok, method, path, body, want)
}
func (w *world) callAs(tok, method, path string, body any, want int) map[string]any {
	w.t.Helper()
	var rd io.Reader
	if s, ok := body.(string); ok {
		rd = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, w.web.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != want {
		w.t.Fatalf("%s %s: HTTP %d, want %d: %s", method, path, resp.StatusCode, want, raw)
	}
	return out
}

func (w *world) code(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	return fmt.Sprint(e["code"])
}

func (w *world) pay(method, amount, cur string) map[string]any {
	w.t.Helper()
	return w.call("POST", "/api/v1/payments", map[string]any{"amount": amount, "currency": cur, "method": method, "order_id": "o1", "customer": map[string]any{"id": 5, "name": "<Nora>", "telegram_id": 42}}, 201)
}
func (w *world) get(id any) map[string]any {
	w.t.Helper()
	return w.call("GET", "/api/v1/payments/"+fmt.Sprint(id), nil, 200)
}
func (w *world) db(id any) *Payment {
	p, err := w.a.store.payOne(`WHERE pid=?`, id)
	if err != nil {
		w.t.Fatal(err)
	}
	return p
}
func (w *world) wait(what string, f func() bool) {
	w.t.Helper()
	for range 400 {
		w.mu.Lock()
		ok := f()
		w.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.t.Fatalf("timed out waiting for %s", what)
}
func (w *world) waitHook(event string) hook {
	w.t.Helper()
	var h hook
	w.wait("callback "+event, func() bool {
		for _, x := range w.hooks {
			if x.event == event {
				h = x
				return true
			}
		}
		return false
	})
	return h
}
func (w *world) waitTG(method, contains string) {
	w.t.Helper()
	w.wait("telegram "+method+" "+contains, func() bool {
		for _, c := range w.tgCalls {
			if c.method == method && strings.Contains(c.body, contains) {
				return true
			}
		}
		return false
	})
}
func (w *world) press(data string) {
	w.a.onUpdate(Update{CallbackQuery: &CallbackQuery{ID: "q", From: TGUser{ID: adminTG}, Data: data, Message: &Message{MessageID: 1, Chat: TGChat{ID: adminTG}}}})
}
func (w *world) typed(s string) {
	w.a.onUpdate(Update{Message: &Message{Text: s, From: &TGUser{ID: adminTG}, Chat: TGChat{ID: adminTG}}})
}
func (w *world) want(m map[string]any, k string, v any) {
	w.t.Helper()
	if fmt.Sprint(m[k]) != fmt.Sprint(v) {
		w.t.Fatalf("%s = %v, want %v (%v)", k, m[k], v, m)
	}
}

var png = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)

func (w *world) receipt(id any, data []byte, want int) map[string]any {
	w.t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	f, _ := mw.CreateFormFile("file", "x.png")
	_, _ = f.Write(data)
	_ = mw.WriteField("note", "from my card")
	mw.Close()
	req, _ := http.NewRequest("POST", w.web.URL+"/api/v1/payments/"+fmt.Sprint(id)+"/receipt", &b)
	req.Header.Set("Authorization", "Bearer "+w.tok)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != want {
		w.t.Fatalf("receipt: HTTP %d %v", resp.StatusCode, out)
	}
	return out
}

func TestMoney(t *testing.T) {
	for _, c := range []struct {
		s, cur string
		n      int64
		ok     bool
	}{{"12.5", "USD", 1250, true}, {"12.505", "USD", 0, false}, {"۱۵۰٬۰۰۰", "IRT", 150000, true}, {"1.5", "IRT", 0, false}, {"-5", "USD", 0, false}, {"1e9", "USD", 0, false},
		{"", "USD", 0, false}, {"0.10", "EUR", 10, true}, {"99999999999999999999", "IRT", 0, false}, {"100.00", "IRT", 100, true}} {
		n, err := parseDec(c.s, c.cur)
		if (err == nil) != c.ok || (c.ok && n != c.n) {
			t.Errorf("parseDec(%q,%s) = %d, %v", c.s, c.cur, n, err)
		}
	}
	if !luhn("6037990000000006") || luhn("6037990000000007") {
		t.Error("luhn")
	}
}

func TestCurrencies(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct{ amt, cur, want string }{{"5", "USD", "1500000"}, {"5", "USDT", "1500000"}, {"150000", "IRT", "150000"}, {"1500000", "IRR", "150000"}, {"9", "EUR", "3000000"}, {"800", "RUB", "3000000"}, {"4000", "AMD", "3000000"}} {
		p := w.pay("card", c.amt, c.cur)
		w.want(p, "pay_amount", c.want)
		w.want(p, "pay_currency", "IRT")
	}
	w.want(w.pay("crypto", "3000000", "IRT"), "pay_amount", "10.00")
	// project options: fee, fixed rate, margin
	_ = w.a.store.SaveProjMethod(w.pr.ID, ProjMethod{Method: "card", Enabled: true, FeePct: 2})
	p := w.pay("card", "100000", "IRT")
	w.want(p, "pay_amount", "102000")
	w.want(p, "fee", "2000")
	w.pr.RateFixed = 200000
	_ = w.a.store.SaveProject(w.pr)
	w.want(w.pay("card", "1", "USD"), "pay_amount", "204000")
	w.want(w.call("GET", "/api/v1/rates", nil, 200)["rates"].(map[string]any), "IRT", 200000)
}

func TestValidation(t *testing.T) {
	w := newWorld(t)
	try := func(want string, b map[string]any) {
		t.Helper()
		if c := w.code(w.call("POST", "/api/v1/payments", b, 400)); c != want {
			t.Errorf("%v: %s, want %s", b, c, want)
		}
	}
	try("unknown_currency", map[string]any{"amount": 5, "currency": "XXX", "method": "card"})
	try("bad_amount", map[string]any{"amount": -5, "currency": "USD", "method": "card"})
	try("bad_amount", map[string]any{"amount": 0, "currency": "USD", "method": "card"})
	try("unknown_method", map[string]any{"amount": 5, "currency": "USD", "method": "cash"})
	try("customer_telegram_id_required", map[string]any{"amount": 5, "currency": "USD", "method": "atlas"})
	try("amount_too_small", map[string]any{"amount": 1000, "currency": "IRT", "method": "atlas"})
	try("amount_too_large", map[string]any{"amount": 9000000, "currency": "IRT", "method": "atlas"})
	try("unknown_network", map[string]any{"amount": 5, "currency": "USD", "method": "crypto", "network": "eth"})
	try("bad_callback_url", map[string]any{"amount": 5, "currency": "USD", "method": "card", "callback_url": "http://169.254.169.254/x"})
	w.call("POST", "/api/v1/payments", "{nope", 400)
	w.callAs("ap_wrong", "GET", "/api/v1/project", nil, 401)
	w.callAs("", "GET", "/api/v1/project", nil, 401)
	w.call("GET", "/api/v1/nothing", nil, 404)
	// another project cannot see this one's payments
	p := w.pay("card", "5", "USD")
	tok, hash, hint := newToken()
	_ = w.a.store.AddProject(&Project{Name: "Other", Enabled: true, TokenHash: hash, TokenHint: hint})
	w.callAs(tok, "GET", "/api/v1/payments/"+p["id"].(string), nil, 404)
	w.callAs(tok, "POST", "/api/v1/payments/"+p["id"].(string)+"/cancel", nil, 404)
	if n := len(w.callAs(tok, "GET", "/api/v1/payments", nil, 200)["payments"].([]any)); n != 0 {
		t.Error("foreign payments listed")
	}
	// simulate is refused for real projects
	w.call("POST", "/api/v1/payments/"+p["id"].(string)+"/simulate", map[string]any{"result": "paid"}, 403)
	w.pr.AllowIPs = "10.9.9.9"
	_ = w.a.store.SaveProject(w.pr)
	w.call("GET", "/api/v1/project", nil, 403)
	w.pr.AllowIPs, w.pr.Enabled = "127.0.0.0/8", false
	_ = w.a.store.SaveProject(w.pr)
	if c := w.code(w.call("GET", "/api/v1/project", nil, 403)); c != "project_disabled" {
		t.Error(c)
	}
}

func TestIdempotencyUnderLoad(t *testing.T) {
	w := newWorld(t)
	ids := make(chan string, 20)
	for range 20 {
		go func() {
			b, _ := json.Marshal(map[string]any{"amount": "5", "currency": "USD", "method": "crypto", "idempotency_key": "k1"})
			req, _ := http.NewRequest("POST", w.web.URL+"/api/v1/payments", bytes.NewReader(b))
			req.Header.Set("Authorization", "Bearer "+w.tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				ids <- err.Error()
				return
			}
			defer resp.Body.Close()
			var m map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&m)
			ids <- fmt.Sprint(m["id"])
		}()
	}
	first := <-ids
	for range 19 {
		if x := <-ids; x != first {
			t.Fatalf("two payments for one key: %s %s", first, x)
		}
	}
	if w.creates != 1 {
		t.Fatalf("%d gateway orders", w.creates)
	}
	if c := w.code(w.call("POST", "/api/v1/payments", map[string]any{"amount": "6", "currency": "USD", "method": "crypto", "idempotency_key": "k1"}, 409)); c != "idempotency_conflict" {
		t.Error(c)
	}
}

func TestCardApproved(t *testing.T) {
	w := newWorld(t)
	p := w.pay("card", "5", "USD")
	w.want(p["instructions"].(map[string]any), "card_number", "6037990000000006")
	w.receipt(p["id"], []byte("<html>not an image"), 400)
	w.want(w.receipt(p["id"], png, 200), "status", "review")
	w.waitTG("sendPhoto", "Card receipt to check")
	w.waitTG("sendPhoto", "&lt;Nora&gt;")
	w.waitHook("payment.review")
	// a stranger pressing the button changes nothing
	id := w.db(p["id"]).ID
	w.a.onUpdate(Update{CallbackQuery: &CallbackQuery{ID: "q", From: TGUser{ID: 5}, Data: fmt.Sprintf("ok:%d", id)}})
	w.want(w.get(p["id"]), "status", "review")
	w.press(fmt.Sprintf("ok:%d", id))
	got := w.get(p["id"])
	w.want(got, "status", "paid")
	w.want(got, "received", "1500000")
	h := w.waitHook("payment.paid")
	m := hmac.New(sha256.New, []byte("whs_x"))
	m.Write([]byte(h.ts + "." + h.body))
	if hex.EncodeToString(m.Sum(nil)) != h.sig {
		t.Error("callback signature")
	}
	w.waitTG("editMessageCaption", "Admin in Telegram")
	w.press(fmt.Sprintf("ok:%d", id)) // twice
	w.press(fmt.Sprintf("no2:%d", id))
	w.want(w.get(p["id"]), "status", "paid")
	time.Sleep(50 * time.Millisecond)
	n := 0
	w.mu.Lock()
	for _, h := range w.hooks {
		if h.event == "payment.paid" {
			n++
		}
	}
	w.mu.Unlock()
	if n != 1 {
		t.Errorf("%d paid callbacks", n)
	}
	w.receipt(p["id"], png, 409)
}

func TestCardDifferentAmountAndRest(t *testing.T) {
	w := newWorld(t)
	p := w.pay("card", "100000", "IRT")
	id := w.db(p["id"]).ID
	w.receipt(p["id"], png, 200)
	w.press(fmt.Sprintf("amt:%d", id))
	w.typed("abc")
	w.typed("60,000")
	g := w.get(p["id"])
	w.want(g, "status", "attention")
	w.want(g, "issue", "underpaid")
	w.want(g, "remaining", "40000")
	w.waitTG("sendMessage", "Ask for the rest")
	w.press(fmt.Sprintf("rest:%d", id))
	g = w.get(p["id"])
	w.want(g, "status", "pending")
	w.want(g, "remaining", "40000")
	if !strings.Contains(w.waitHook("payment.partial").body, `"remaining":"40000"`) {
		t.Error("partial callback")
	}
	w.call("POST", "/api/v1/payments/"+p["id"].(string)+"/cancel", nil, 409) // money is already here
	w.receipt(p["id"], png, 200)
	w.press(fmt.Sprintf("ok:%d", id))
	g = w.get(p["id"])
	w.want(g, "status", "paid")
	w.want(g, "received", "100000")
	// too much
	p = w.pay("card", "100000", "IRT")
	id = w.db(p["id"]).ID
	w.receipt(p["id"], png, 200)
	if err := w.a.ReviewAmount(id, 130000, "x"); err != nil {
		t.Fatal(err)
	}
	w.want(w.get(p["id"]), "issue", "overpaid")
	w.press(fmt.Sprintf("ok:%d", id))
	w.want(w.get(p["id"]), "received", "130000")
	// the rest never comes: back to the admin, not silently expired
	p = w.pay("card", "100000", "IRT")
	id = w.db(p["id"]).ID
	_ = w.a.ReviewAmount(id, 60000, "x")
	_ = w.a.AskRest(id, "x")
	_ = w.a.store.Update(id, map[string]any{"expires_at": now() - 5})
	w.a.expireOld()
	w.want(w.get(p["id"]), "status", "attention")
	// reject with a reason
	w.press(fmt.Sprintf("no:%d", id))
	w.typed("wrong card")
	g = w.get(p["id"])
	w.want(g, "status", "rejected")
	w.want(g, "reason", "wrong card")
	if err := w.a.Refund(id, 60000, "sent back", "x"); err != nil {
		t.Fatal(err)
	}
	w.want(w.get(p["id"]), "status", "refunded")
	if w.a.Refund(id, 1, "", "x") == nil {
		t.Error("refunded twice")
	}
}

func TestRefundByProjectAndLimits(t *testing.T) {
	w := newWorld(t)
	_ = w.a.store.Set("atlas_min", "35000")
	_ = w.a.store.Set("atlas_max", "3500000")
	for _, x := range w.call("GET", "/api/v1/methods", nil, 200)["methods"].([]any) {
		m := x.(map[string]any)
		if m["method"] == "atlas" && (m["min"] != "35000" || m["max"] != "3500000") || m["method"] == "card" && m["max"] != nil {
			t.Fatalf("limits %v", m)
		}
	}
	p := w.pay("card", "100000", "IRT")
	u := fmt.Sprintf("/api/v1/payments/%v/refund", p["id"])
	w.want(w.call("POST", u, map[string]any{"amount": 1000}, 409)["error"].(map[string]any), "code", "not_possible")
	if err := w.a.Approve(w.db(p["id"]).ID, 0, "Admin"); err != nil {
		t.Fatal(err)
	}
	w.call("POST", u, map[string]any{"amount": "-5"}, 400)
	w.want(w.call("POST", u, map[string]any{"amount": "40000", "note": "x"}, 200), "refunded", "40000")
	w.call("POST", u, map[string]any{"amount": "70000"}, 409)
	w.want(w.call("POST", u, map[string]any{"amount": 60000}, 200), "status", "refunded")
	w.waitHook("payment.refunded")
}

// A second copy of the service repeats row numbers. Its gateway orders must not be
// mistaken for ours, and an invoice that does not fit is never shown.
func TestInvoiceOfAnotherCopy(t *testing.T) {
	w := newWorld(t)
	w.mu.Lock()
	w.crypto["old"] = map[string]any{"id": "old", "key": "armpay-1-0", "chain": "bsc", "asset": "USDT", "amount_asset": "5", "amount_received": "0", "deposit_address": "0xOLD", "status": "pending"}
	w.mu.Unlock()
	body := map[string]any{"amount": "2.00", "currency": "USD", "method": "crypto", "network": "ton"}
	p := w.call("POST", "/api/v1/payments", body, 201)
	if in := p["instructions"].(map[string]any); in["address"] == "0xOLD" || in["amount"] != "2.00" {
		t.Fatalf("instructions %v", in)
	}
	q := w.db(p["id"])
	w.mu.Lock() // the gateway answers with something else
	w.crypto["old"]["key"] = fmt.Sprintf("armpay-%s-1", q.PID)
	w.mu.Unlock()
	q.Part = 1
	if err := w.a.startGateway(q); err == nil {
		t.Fatal("a different invoice was accepted")
	}
}

func TestTolerance(t *testing.T) {
	w := newWorld(t)
	w.pr.Tolerance = 1
	_ = w.a.store.SaveProject(w.pr)
	p := w.pay("card", "100000", "IRT")
	_ = w.a.ReviewAmount(w.db(p["id"]).ID, 99500, "x")
	w.want(w.get(p["id"]), "status", "paid")
}

func TestCardLimits(t *testing.T) {
	w := newWorld(t)
	st := w.a.store
	_, _ = st.db.Exec(`UPDATE cards SET daily_limit=150000`)
	_, _ = st.db.Exec(`INSERT INTO cards(number,holder,bank,daily_limit) VALUES('6219861000000000','Second','Saman',120000)`)
	var wg sync.WaitGroup
	for range 10 { // at the same moment: only one fits on each card
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = w.a.Create(w.pr, CreateReq{Amount: "100000", Currency: "IRT", Method: "card"})
		}()
	}
	wg.Wait()
	if n := st.count(`SELECT COUNT(*) FROM payments WHERE status='pending'`); n != 2 {
		t.Fatalf("%d payments fit", n)
	}
	if c := w.code(w.call("POST", "/api/v1/payments", map[string]any{"amount": 100000, "currency": "IRT", "method": "card"}, 400)); c != "card_limit_reached" {
		t.Error(c)
	}
	w.waitTG("sendMessage", "daily limit")
	ms := w.call("GET", "/api/v1/methods?amount=100000&currency=IRT", nil, 200)["methods"].([]any)
	for _, x := range ms {
		if m := x.(map[string]any); m["method"] == "card" && (m["available"] != false || m["reason"] != "card_limit_reached") {
			t.Error(m)
		}
	}
	// a project restricted to one card only ever gets that card
	_, _ = st.db.Exec(`UPDATE cards SET daily_limit=0`)
	_, _ = st.db.Exec(`INSERT INTO project_cards VALUES(?,2)`, w.pr.ID)
	for range 8 {
		w.want(w.pay("card", "100000", "IRT")["instructions"].(map[string]any), "card_number", "6219861000000000")
	}
}

func TestAtlas(t *testing.T) {
	w := newWorld(t)
	p := w.pay("atlas", "200000", "IRT")
	w.want(p["instructions"].(map[string]any), "card_holder", "Atlas Holder")
	d := w.db(p["id"])
	set := func(k string, v any) {
		w.mu.Lock()
		w.atlas["1000"][k] = v
		w.mu.Unlock()
	}
	_ = w.a.checkGateway(d)
	w.want(w.get(p["id"]), "status", "pending")
	set("status", "confirmed")
	_ = w.a.store.Update(d.ID, map[string]any{"gw_checked": 0})
	w.want(w.call("POST", "/api/v1/payments/"+d.PID+"/check", nil, 200), "status", "paid")
	w.waitTG("sendMessage", "Paid")
	// underpaid at AtlasPay
	p = w.pay("atlas", "200000", "IRT")
	d = w.db(p["id"])
	w.mu.Lock()
	w.atlas["1001"]["status"], w.atlas["1001"]["requiresManualDelivery"], w.atlas["1001"]["actualReceivedAmountToman"] = "confirmed", true, 150000
	w.mu.Unlock()
	_ = w.a.checkGateway(d)
	g := w.get(p["id"])
	w.want(g, "status", "attention")
	w.want(g, "remaining", "50000")
	if err := w.a.AskRest(d.ID, "x"); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	if fmt.Sprint(w.atlas["1002"]["totalAmountToman"]) != "50000" {
		t.Errorf("second order %v", w.atlas["1002"])
	}
	w.atlas["1002"]["status"] = "settled"
	w.mu.Unlock()
	_ = w.a.checkGateway(d) // the old part reports again: must not count twice
	w.want(w.get(p["id"]), "received", "150000")
	_ = w.a.checkGateway(w.db(p["id"]))
	g = w.get(p["id"])
	w.want(g, "status", "paid")
	w.want(g, "received", "200000")
	// expired, then paid late
	p = w.pay("atlas", "200000", "IRT")
	d = w.db(p["id"])
	w.mu.Lock()
	w.atlas["1003"]["status"] = "expired"
	w.mu.Unlock()
	_ = w.a.checkGateway(d)
	w.want(w.get(p["id"]), "status", "expired")
	w.mu.Lock()
	w.atlas["1003"]["status"] = "confirmed"
	w.mu.Unlock()
	_ = w.a.store.Update(d.ID, map[string]any{"gw_checked": now() - 700})
	w.a.pollGateways()
	w.want(w.get(p["id"]), "status", "paid")
	// refusals have their own codes and do not alarm the admin
	w.atlasErr = "کاربر به دلیل لغو مکرر مسدود است"
	if c := w.code(w.call("POST", "/api/v1/payments", map[string]any{"amount": 200000, "currency": "IRT", "method": "atlas", "customer": map[string]any{"telegram_id": 42}}, 409)); c != "customer_blocked" {
		t.Error(c)
	}
	w.atlasErr = "boom"
	w.call("POST", "/api/v1/payments", map[string]any{"amount": 200000, "currency": "IRT", "method": "atlas", "customer": map[string]any{"telegram_id": 42}}, 502)
	w.waitTG("sendMessage", "could not start")
}

func TestCrypto(t *testing.T) {
	w := newWorld(t)
	inv := func(id, status, got string) {
		w.mu.Lock()
		w.crypto[id]["status"], w.crypto[id]["amount_received"], w.crypto[id]["tx_hash"] = status, got, "0xabc"
		w.mu.Unlock()
	}
	hookCall := func(id, secret string, want int) {
		t.Helper()
		b := `{"invoice_id":"` + id + `","status":"confirmed"}`
		m := hmac.New(sha256.New, []byte(secret))
		m.Write([]byte(b))
		req, _ := http.NewRequest("POST", w.web.URL+"/hook/crypto", strings.NewReader(b))
		req.Header.Set("X-Signature", hex.EncodeToString(m.Sum(nil)))
		resp, _ := http.DefaultClient.Do(req)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("hook HTTP %d", resp.StatusCode)
		}
	}
	p := w.pay("crypto", "10", "USD")
	hookCall("inv0", "wrong", 401)
	hookCall("inv0", "cs", 200) // signed, but the gateway itself still says pending
	time.Sleep(50 * time.Millisecond)
	w.want(w.get(p["id"]), "status", "pending")
	inv("inv0", "paid", "10")
	_ = w.a.checkGateway(w.db(p["id"]))
	_ = w.a.store.Update(w.db(p["id"]).ID, map[string]any{"expires_at": now() - 5})
	w.a.expireOld() // seen on the chain: must not expire
	w.want(w.get(p["id"]), "status", "pending")
	inv("inv0", "confirmed", "10")
	hookCall("inv0", "cs", 200)
	w.waitHook("payment.paid")
	w.want(w.get(p["id"]), "tx_hash", "0xabc")
	// short, then over, then after cancelling
	p = w.pay("crypto", "10", "USD")
	inv("inv1", "underpaid", "7.5")
	_ = w.a.checkGateway(w.db(p["id"]))
	w.want(w.get(p["id"]), "remaining", "2.50")
	p = w.pay("crypto", "10", "USD")
	inv("inv2", "confirmed", "15")
	_ = w.a.checkGateway(w.db(p["id"]))
	w.want(w.get(p["id"]), "issue", "overpaid")
	p = w.pay("crypto", "10", "USD")
	w.want(w.call("POST", "/api/v1/payments/"+p["id"].(string)+"/cancel", nil, 200), "status", "cancelled")
	inv("inv3", "confirmed", "10")
	_ = w.a.store.Update(w.db(p["id"]).ID, map[string]any{"gw_checked": 0})
	w.a.pollGateways()
	w.want(w.get(p["id"]), "issue", "late")
}

func TestTronado(t *testing.T) {
	w := newWorld(t)
	p := w.pay("tronado", "300000", "IRT")
	w.want(p["instructions"].(map[string]any), "link", "https://tronado/pay")
	d := w.db(p["id"])
	send := func(key string) int {
		b := `{"PaymentID":"` + strings.TrimPrefix(d.GwID, "tronado:") + `","IsPaid":true}`
		m := hmac.New(sha512.New, []byte(key))
		m.Write([]byte(b))
		req, _ := http.NewRequest("POST", w.web.URL+"/hook/tronado", strings.NewReader(b))
		req.Header.Set("X-Tronado-Sig", hex.EncodeToString(m.Sum(nil)))
		resp, _ := http.DefaultClient.Do(req)
		resp.Body.Close()
		return resp.StatusCode
	}
	if send("bad") != 401 {
		t.Fatal("forged confirmation accepted")
	}
	w.want(w.get(p["id"]), "status", "pending")
	if send("ipn") != 200 || send("ipn") != 200 {
		t.Fatal("confirmation refused")
	}
	w.want(w.get(p["id"]), "status", "paid")
}

func TestTestProject(t *testing.T) {
	w := newWorld(t)
	w.pr.TestMode = true
	_ = w.a.store.SaveProject(w.pr)
	for _, m := range []string{"atlas", "crypto", "tronado"} {
		p := w.pay(m, "10", "USD")
		w.want(p, "test", true)
		w.want(w.call("POST", "/api/v1/payments/"+p["id"].(string)+"/simulate", map[string]any{"result": "paid"}, 200), "status", "paid")
	}
	if w.creates != 0 {
		t.Fatal("a test project reached a real gateway")
	}
	p := w.pay("crypto", "10", "USD")
	w.want(w.call("POST", "/api/v1/payments/"+p["id"].(string)+"/simulate", map[string]any{"result": "paid", "amount": "4"}, 200), "issue", "underpaid")
	p = w.pay("card", "10", "USD")
	w.receipt(p["id"], png, 200)
	w.waitTG("sendPhoto", "TEST, no real money")
	if s := w.a.Totals(0, now()+10); len(s) != 0 {
		t.Error("test money in the totals")
	}
}

func TestCallbackRetryAndOutbox(t *testing.T) {
	w := newWorld(t)
	retryAfter[0] = 0
	defer func() { retryAfter[0] = 10 }()
	w.mu.Lock()
	w.hookCode, w.tgDown = 500, true
	w.mu.Unlock()
	p := w.pay("card", "5", "USD")
	w.receipt(p["id"], png, 200)
	w.wait("a failed try", func() bool { return len(w.hooks) >= 1 })
	w.mu.Lock()
	w.hookCode, w.tgDown = 200, false
	w.mu.Unlock()
	_, _ = w.a.store.db.Exec(`UPDATE deliveries SET next_at=0`)
	_, _ = w.a.store.db.Exec(`UPDATE outbox SET next_at=0`)
	w.wait("delivery", func() bool { return w.a.store.count(`SELECT COUNT(*) FROM deliveries WHERE status='ok'`) == 1 })
	for range 500 {
		_, _ = w.a.store.db.Exec(`UPDATE outbox SET next_at=0 WHERE status='queued'`)
		if w.a.store.count(`SELECT COUNT(*) FROM outbox WHERE status='sent'`) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.waitTG("sendPhoto", "Card receipt")
}

func TestReportReminder(t *testing.T) {
	w := newWorld(t)
	p := w.pay("card", "150000", "IRT")
	id := w.db(p["id"]).ID
	w.receipt(p["id"], png, 200)
	w.a.remind()
	_ = w.a.store.Update(id, map[string]any{"review_at": now() - 16*60})
	w.a.remind()
	w.a.remind()
	if n := w.a.store.count(`SELECT COUNT(*) FROM outbox WHERE text LIKE '%Still waiting%'`); n != 1 {
		t.Errorf("%d reminders", n)
	}
	_ = w.a.Approve(id, 0, "x")
	noon := dayStart(time.Now()).Add(12 * time.Hour)
	w.a.maybeReport(noon.Add(-time.Minute))
	if w.a.store.Get("report_last") != "" {
		t.Error("report too early")
	}
	w.a.maybeReport(noon.Add(time.Minute))
	w.a.maybeReport(noon.Add(2 * time.Minute))
	if n := w.a.store.count(`SELECT COUNT(*) FROM outbox WHERE text LIKE '%📊%'`); n != 1 {
		t.Errorf("%d reports", n)
	}
	if s := w.a.reportText(time.Now().Add(-time.Hour), time.Now().Add(time.Minute)); !strings.Contains(s, "Card to card: 1 paid, 150,000 Toman") {
		t.Error(s)
	}
}

func TestPanel(t *testing.T) {
	w := newWorld(t)
	jar := map[string]string{}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path string, form url.Values, origin string) (int, string, http.Header) {
		req, _ := http.NewRequest(method, w.web.URL+path, strings.NewReader(form.Encode()))
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", origin)
		}
		for k, v := range jar {
			req.AddCookie(&http.Cookie{Name: k, Value: v})
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		for _, c := range resp.Cookies() {
			jar[c.Name] = c.Value
		}
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	all := []string{"/", "/payments", "/projects", "/project?id=1", "/cards", "/methods", "/reports", "/callbacks", "/log", "/settings", "/guide"}
	for _, p := range all {
		if c, _, h := do("GET", p, nil, ""); c != 303 || h.Get("Location") != "/login" {
			t.Fatalf("%s is open without a login: %d", p, c)
		}
	}
	do("POST", "/login", url.Values{"user": {"admin"}, "pass": {"nope"}}, w.web.URL)
	if jar["appay"] != "" {
		t.Fatal("wrong password accepted")
	}
	do("POST", "/login", url.Values{"user": {"admin"}, "pass": {"test-password"}}, w.web.URL)
	if jar["appay"] == "" {
		t.Fatal("login failed")
	}
	p := w.pay("card", "150000", "IRT")
	w.receipt(p["id"], png, 200)
	w.pay("crypto", "5", "USD")
	id := w.db(p["id"]).ID
	for _, path := range append(all, fmt.Sprintf("/payment?id=%d", id), fmt.Sprintf("/receipt?id=%d", id), "/payments?csv=1", "/payments?q=%25&status=waiting&method=card&project=1&from=2026-01-01&to=2030-01-01") {
		c, b, _ := do("GET", path, nil, "")
		if c != 200 {
			t.Errorf("%s: HTTP %d", path, c)
		}
		if !strings.Contains(path, "receipt") && !strings.Contains(path, "csv") && !strings.Contains(b, "</html>") {
			t.Errorf("%s: page stopped in the middle", path)
		}
		for _, bad := range []string{"<Nora>", "ZgotmplZ", "<no value>", "whs_x\"", "test-password"} {
			if strings.Contains(b, bad) && !strings.Contains(path, "csv") {
				t.Errorf("%s contains %q", path, bad)
			}
		}
	}
	// a foreign page cannot press buttons
	if c, _, _ := do("POST", fmt.Sprintf("/payment?id=%d", id), url.Values{"do": {"approve"}}, "https://evil.example"); c != 403 {
		t.Errorf("cross-site: %d", c)
	}
	do("POST", fmt.Sprintf("/payment?id=%d", id), url.Values{"do": {"approve"}}, w.web.URL)
	w.want(w.get(p["id"]), "status", "paid")
	do("POST", fmt.Sprintf("/payment?id=%d", id), url.Values{"do": {"refund"}, "amount": {"50000"}}, w.web.URL)
	w.want(w.get(p["id"]), "refunded", "50000")
	// new project: the token shows once and works
	_, _, h := do("POST", "/projects", url.Values{"name": {"New one"}, "test_mode": {"on"}}, w.web.URL)
	loc := h.Get("Location")
	_, b, _ := do("GET", loc, nil, "")
	i := strings.Index(b, `id="tok">`)
	if i < 0 {
		t.Fatal("token not shown")
	}
	tok := b[i+9 : i+9+51]
	w.callAs(tok, "GET", "/api/v1/project", nil, 200)
	if _, b, _ = do("GET", loc, nil, ""); strings.Contains(b, tok) {
		t.Error("token shown twice")
	}
	do("POST", "/project?id=2", url.Values{"do": {"token"}}, w.web.URL)
	w.callAs(tok, "GET", "/api/v1/project", nil, 401)
	// project options
	do("POST", "/project?id=2", url.Values{"do": {"methods"}, "on_card": {"on"}, "fee_card": {"1.5"}, "min_card": {"50,000"}, "max_card": {"900000"}}, w.web.URL)
	pm := w.a.store.ProjMethods(2)
	if pm["card"].Min != 50000 || pm["card"].FeePct != 1.5 || pm["atlas"].Enabled {
		t.Errorf("%+v", pm)
	}
	// cards and secrets
	do("POST", "/cards", url.Values{"do": {"save"}, "number": {"6219-8610-0000-0009"}, "holder": {"X"}, "daily_limit": {"1,000,000"}}, w.web.URL)
	if cs, _ := w.a.store.Cards(true); len(cs) != 2 || cs[1].DailyLimit != 1000000 {
		t.Error("card not added")
	}
	do("POST", "/methods", url.Values{"do": {"atlas"}, "m_atlas": {"on"}, "atlas_min": {"35000"}, "atlas_max": {"3500000"}}, w.web.URL)
	if w.a.store.Get("atlas_key") != "k" {
		t.Error("an empty field erased the key")
	}
	// password lock
	delete(jar, "appay")
	for range 8 {
		w2 := url.Values{"user": {"admin"}, "pass": {"x"}}
		go do2(hc, w.web.URL, w2)
	}
	time.Sleep(1500 * time.Millisecond)
	_, b, _ = do("POST", "/login", url.Values{"user": {"admin"}, "pass": {"test-password"}}, w.web.URL)
	if !strings.Contains(b, "Too many attempts") {
		t.Error("no lock after wrong passwords")
	}
}

func do2(hc *http.Client, base string, f url.Values) {
	resp, err := hc.PostForm(base+"/login", f)
	if err == nil {
		resp.Body.Close()
	}
}

func TestBotCommands(t *testing.T) {
	w := newWorld(t)
	w.typed("/pending")
	w.waitTG("sendMessage", "Nothing is waiting")
	p := w.pay("card", "150000", "IRT")
	w.receipt(p["id"], png, 200)
	for _, c := range []string{"/pending", "/today", "/status", "/help", "hello"} {
		w.typed(c)
	}
	w.waitTG("sendMessage", "Dollar: 300,000 Toman")
	n := len(w.tgCalls)
	w.a.onUpdate(Update{Message: &Message{Text: "/pending", From: &TGUser{ID: 9}, Chat: TGChat{ID: 9}}})
	time.Sleep(30 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.tgCalls[min(n, len(w.tgCalls)):] {
		if strings.Contains(c.body, `"chat_id":9`) {
			t.Error("the bot answered a stranger")
		}
	}
}
