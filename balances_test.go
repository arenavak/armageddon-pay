package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// chainFake plays the TRON and BNB nodes, the TON indexer, AtlasPay's balance,
// the coin prices and the invoice list of the crypto gateway.
type chainFake struct {
	mu       sync.Mutex
	down     map[string]bool
	atlas    string
	usdt     map[string]string // hex or raw address -> raw units, decimal
	native   map[string]string
	invoices []map[string]any
	calls    map[string]int
}

const (
	tronA = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	tronB = "TKzxdSv2FZKQrEqkKVgp5DcwEXBEKMg2Ax"
	tonA  = "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs"
	tonHx = "0:B113A994B5024A16719F69139328EB759596C38A25F59028B146FECDC3621DFE"
	bscA  = "0x55d398326f99059fF775485246999027B3197955"
)

func hexInt(dec string) string {
	n, _ := new(big.Int).SetString(dec, 10)
	if n == nil {
		n = new(big.Int)
	}
	return "0x" + n.Text(16)
}

func (f *chainFake) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kind := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[0]
	f.calls[kind]++
	if f.down[kind] {
		rw.WriteHeader(503)
		return
	}
	out := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
	switch kind {
	case "atlas":
		_, _ = io.WriteString(rw, f.atlas)
	case "price":
		_, _ = io.WriteString(rw, `{"tron":{"usd":0.5},"the-open-network":{"usd":2},"binancecoin":{"usd":600}}`)
	case "gw":
		out(map[string]any{"data": f.invoices})
	case "tron", "bsc":
		var q struct {
			Method string
			Params []json.RawMessage
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		if q.Method == "eth_call" {
			var c struct{ To, Data string }
			_ = json.Unmarshal(q.Params[0], &c)
			if c.To != chainsInfo[kind].usdt || len(c.Data) != 74 {
				out(map[string]any{"error": map[string]string{"message": "wrong contract call"}})
				return
			}
			out(map[string]any{"result": hexInt(f.usdt["0x"+c.Data[34:]])})
			return
		}
		var a string
		_ = json.Unmarshal(q.Params[0], &a)
		out(map[string]any{"result": hexInt(f.native[a])})
	case "ton":
		list := []map[string]string{}
		if strings.HasSuffix(r.URL.Path, "accountStates") {
			for k, v := range f.native {
				if strings.HasPrefix(k, "0:") {
					list = append(list, map[string]string{"address": k, "balance": v})
				}
			}
			out(map[string]any{"accounts": list})
			return
		}
		for k, v := range f.usdt {
			if strings.HasPrefix(k, "0:") {
				list = append(list, map[string]string{"owner": k, "balance": v})
			}
		}
		out(map[string]any{"jetton_wallets": list})
	default:
		rw.WriteHeader(429)
	}
}

func balWorld(t *testing.T) (*world, *chainFake) {
	w := newWorld(t)
	a, _ := tronHex(tronA)
	b, _ := tronHex(tronB)
	f := &chainFake{down: map[string]bool{}, calls: map[string]int{}, atlas: `{"success":true,"data":{"availableTrx":10.944031753264328}}`,
		usdt:   map[string]string{a: "3000000", tonHx: "2500000", strings.ToLower(bscA): "1250000000000000000"},
		native: map[string]string{a: "12129335", b: "740030", tonHx: "444992539"},
		invoices: []map[string]any{{"chain": "tron", "deposit_address": tronA, "created_at": "2026-12-01T00:00:00Z"}, {"chain": "ton", "deposit_address": tonA, "created_at": "2026-12-01T00:00:00Z"},
			{"chain": "bsc", "deposit_address": bscA, "created_at": "2026-12-01T00:00:00Z"}}}
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	atlasBase, priceURL, tronRPC, bscRPC, tonAPI = s.URL+"/atlas", s.URL+"/price", []string{s.URL + "/tron"}, []string{s.URL + "/bsc"}, s.URL+"/ton"
	chainPace, tonPace = 0, 0
	prices.Lock()
	prices.usd, prices.at, prices.tried = nil, time.Time{}, time.Time{}
	prices.Unlock()
	_ = w.a.store.Set("crypto_url", s.URL+"/gw")
	_ = w.a.store.Set("tronado_wallet", tronB)
	w.pr.Balances = true
	if err := w.a.store.SaveProject(w.pr); err != nil {
		t.Fatal(err)
	}
	return w, f
}

func wallet(t *testing.T, b map[string]any, id string) map[string]any {
	t.Helper()
	for _, x := range b["wallets"].([]any) {
		if m := x.(map[string]any); m["id"] == id {
			return m
		}
	}
	t.Fatalf("no wallet %s in %v", id, b)
	return nil
}

// age makes the cached answers old, so the next call asks the gateway again.
func (w *world) age(m string) {
	c := w.a.bal.get(m)
	if c.at > 0 {
		c.at -= 120
	}
	c.tried -= 120
	w.a.bal.set(m, c)
}

func TestAddresses(t *testing.T) {
	if h, err := tronHex(tronA); err != nil || h != "0xa614f803b6fd780986a42c78ec9c7f77e6ded13c" {
		t.Error(h, err)
	}
	if h, err := tonRaw(tonA); err != nil || h != tonHx {
		t.Error(h, err)
	}
	for c, a := range map[string]string{"tron": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6u", "ton": tonA[:47] + "t", "bsc": "0x55d3", "doge": "x"} {
		if checkAddr(c, a) == nil {
			t.Errorf("%s accepted %s", c, a)
		}
	}
	for _, a := range []string{"", "0", strings.Repeat("z", 80)} {
		for _, c := range chainOrder {
			if checkAddr(c, a) == nil {
				t.Errorf("%s accepted %q", c, a)
			}
		}
	}
	for _, c := range []struct {
		n    string
		dec  int
		want string
	}{{"12129335", 6, "12.129335"}, {"0", 6, "0"}, {"1", 18, "0.000000000000000001"}, {"3000000", 6, "3"}, {"-1500000", 6, "-1.5"}, {"1200", 0, "1200"}, {"100000000", 6, "100"}} {
		n, _ := new(big.Int).SetString(c.n, 10)
		if g := units(n, c.dec); g != c.want {
			t.Errorf("units(%s,%d)=%s want %s", c.n, c.dec, g, c.want)
		}
	}
}

func TestBalancesLive(t *testing.T) {
	w, _ := balWorld(t)
	b := w.call("GET", "/api/v1/balances/atlas", nil, 200)
	w.want(wallet(t, b, "trx"), "amount", "10.944031")
	w.want(b, "usd", "5.47")
	w.want(b, "stale", false)
	b = w.call("GET", "/api/v1/balances/tronado", nil, 200)
	w.want(wallet(t, b, "trx"), "amount", "0.74003")
	w.want(wallet(t, b, "usdt"), "amount", "0")
	b = w.call("GET", "/api/v1/balances/crypto", nil, 200)
	for id, amt := range map[string]string{"tron-usdt": "3", "tron-trx": "12.129335", "ton-usdt": "2.5", "ton-ton": "0.444992539", "bsc-usdt": "1.25", "bsc-bnb": "0"} {
		w.want(wallet(t, b, id), "amount", amt)
		w.want(w.call("GET", "/api/v1/balances/crypto/"+id, nil, 200)["wallet"].(map[string]any), "amount", amt)
	}
	w.want(b, "usd", "13.70") // 3 + 6.06 + 2.5 + 0.89 + 1.25
	w.want(b, "stale", false)
	all := w.call("GET", "/api/v1/balances", nil, 200)
	w.want(all, "complete", true)
	w.want(all, "total_usd", "19.55") // atlas 5.47 + tronado 0.37 + crypto 13.70 + empty card
	if n := len(all["balances"].([]any)); n != 4 {
		t.Errorf("%d methods", n)
	}
}

// The most important rule: a source that is down is never shown as zero.
func TestBalanceNeverFalseZero(t *testing.T) {
	w, f := balWorld(t)
	set := func(k string, v bool) { f.mu.Lock(); f.down[k] = v; f.mu.Unlock() }
	for _, k := range []string{"atlas", "tron", "ton", "bsc", "gw"} {
		set(k, true)
	}
	for _, m := range []string{"atlas", "tronado"} {
		b := w.call("GET", "/api/v1/balances/"+m, nil, 200)
		if b["usd"] != nil || b["stale"] != true || b["error"] == nil || len(b["wallets"].([]any)) != 0 {
			t.Errorf("%s down from the start: %v", m, b)
		}
	}
	w.call("GET", "/api/v1/balances/atlas/trx", nil, 502)
	// addresses known, but nothing read yet
	_ = w.a.store.AddAddr("tron", tronA, 0)
	b := w.call("GET", "/api/v1/balances/crypto", nil, 200)
	if wallet(t, b, "tron-usdt")["amount"] != nil || b["usd"] != nil || b["stale"] != true {
		t.Errorf("unread address looks empty: %v", b)
	}
	w.want(w.call("GET", "/api/v1/balances", nil, 200), "complete", false)
	// everything works once, then goes down: last known numbers, marked old
	for _, k := range []string{"atlas", "tron", "ton", "bsc", "gw"} {
		set(k, false)
	}
	w.age("atlas")
	w.age("tronado")
	w.age("crypto")
	w.a.refreshCrypto(true)
	w.want(w.call("GET", "/api/v1/balances", nil, 200), "complete", true)
	for _, k := range []string{"atlas", "tron"} {
		set(k, true)
	}
	for _, m := range []string{"atlas", "tronado", "crypto"} {
		w.age(m)
	}
	w.a.refreshCrypto(true)
	b = w.call("GET", "/api/v1/balances/atlas", nil, 200)
	w.want(wallet(t, b, "trx"), "amount", "10.944031")
	w.want(b, "stale", true)
	b = w.call("GET", "/api/v1/balances/crypto", nil, 200)
	w.want(wallet(t, b, "tron-usdt"), "amount", "3")
	w.want(b, "stale", true)
	w.want(w.call("GET", "/api/v1/balances", nil, 200), "complete", false)
	// strange answers are failures too
	set("atlas", false)
	for _, s := range []string{`{"success":true,"data":{}}`, `{"success":false}`, `<html>`} {
		f.mu.Lock()
		f.atlas = s
		f.mu.Unlock()
		w.age("atlas")
		b = w.call("GET", "/api/v1/balances/atlas", nil, 200)
		w.want(wallet(t, b, "trx"), "amount", "10.944031")
		w.want(b, "stale", true)
	}
}

func TestBalanceCacheAndFresh(t *testing.T) {
	w, f := balWorld(t)
	var wg sync.WaitGroup
	for range 15 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = w.a.Balance("atlas", w.pr, balMaxAge) }()
	}
	wg.Wait()
	if f.calls["atlas"] != 1 {
		t.Errorf("%d calls to AtlasPay for 15 questions", f.calls["atlas"])
	}
	f.mu.Lock()
	f.atlas = `{"data":{"availableTrx":20}}`
	f.mu.Unlock()
	w.want(wallet(t, w.call("GET", "/api/v1/balances/atlas", nil, 200), "trx"), "amount", "10.944031")
	c := w.a.bal.get("atlas")
	c.at, c.tried = c.at-10, c.tried-10
	w.a.bal.set("atlas", c)
	w.want(wallet(t, w.call("GET", "/api/v1/balances/atlas?fresh=1", nil, 200), "trx"), "amount", "20")
	// quiet addresses are read once a day, funded ones every time
	w.a.refreshCrypto(true)
	_ = w.a.store.AddAddr("tron", tronB, 0)
	w.a.refreshCrypto(true)
	f.mu.Lock()
	b, _ := tronHex(tronB)
	f.native[b] = "0"
	f.usdt[b] = "0"
	f.mu.Unlock()
	w.a.refreshCrypto(true)
	f.mu.Lock()
	n := f.calls["tron"]
	f.mu.Unlock()
	w.a.refreshCrypto(true)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["tron"]-n != 2 {
		t.Errorf("%d TRON calls, want 2 for the one funded address", f.calls["tron"]-n)
	}
}

func TestSecondNode(t *testing.T) {
	w, _ := balWorld(t)
	tronRPC = []string{tronRPC[0] + "x-refuses", tronRPC[0]}
	w.a.refreshCrypto(true)
	b, _ := w.a.Balance("crypto", nil, balPeek)
	if b.Stale || *b.Wallets[0].Amount != "3" {
		t.Errorf("%+v", b)
	}
}

// Half-read networks have no balance yet; a new empty address does not hide the known one.
func TestHalfReadNetwork(t *testing.T) {
	w, _ := balWorld(t)
	w.a.refreshCrypto(true)
	amount := func() any {
		b, err := w.a.Balance("crypto", nil, balPeek)
		if err != nil || len(b.Wallets) != 6 {
			t.Fatal(err)
		}
		if b.Wallets[0].Amount == nil {
			return nil
		}
		return *b.Wallets[0].Amount
	}
	if amount() != "3" {
		t.Error(amount())
	}
	_ = w.a.store.AddAddr("tron", "Tnew", now())
	if amount() != "3" {
		t.Errorf("a new address hid the balance: %v", amount())
	}
	_ = w.a.store.AddAddr("tron", "Told", now()-30*86400)
	if amount() != nil {
		t.Errorf("half a sum was shown: %v", amount())
	}
}

// A long background read must not hold up a project's request.
func TestBalanceDoesNotWait(t *testing.T) {
	w, _ := balWorld(t)
	w.a.bal.chain.Lock()
	defer w.a.bal.chain.Unlock()
	_ = w.a.store.AddAddr("tron", tronA, 0)
	at := time.Now()
	b := w.call("GET", "/api/v1/balances/crypto?fresh=1", nil, 200)
	if time.Since(at) > 2*time.Second || b["stale"] != true || wallet(t, b, "tron-usdt")["amount"] != nil {
		t.Errorf("%v %v", time.Since(at), b)
	}
}

func TestCardBalances(t *testing.T) {
	w, _ := balWorld(t)
	card := func(want string) map[string]any {
		t.Helper()
		x := w.call("GET", "/api/v1/balances/card/1", nil, 200)["wallet"].(map[string]any)
		w.want(x, "amount", want)
		return x
	}
	x := card("0")
	w.want(x, "last4", "0006")
	w.want(x, "confirmed_at", 0)
	if strings.Contains(fmt.Sprint(w.call("GET", "/api/v1/balances", nil, 200)), "6037990000000006") {
		t.Error("full card number in the answer")
	}
	p := w.pay("card", "100000", "IRT")
	id := w.db(p["id"]).ID
	w.receipt(p["id"], png, 200)
	card("0") // only a promise so far
	_ = w.a.Approve(id, 0, "x")
	card("100000")
	if err := w.a.Refund(id, 30000, "", "x"); err != nil {
		t.Fatal(err)
	}
	x = card("70000")
	w.want(x, "refunded", "30000")
	p = w.pay("card", "100000", "IRT") // too little arrived: it is on the card all the same
	_ = w.a.ReviewAmount(w.db(p["id"]).ID, 60000, "x")
	card("130000")
	_ = w.a.Reject(w.db(p["id"]).ID, "", "x")
	card("130000")
	for _, m := range []struct {
		kind string
		n    int64
		want string
	}{{"set", 5000000, "5000000"}, {"out", 1000000, "4000000"}, {"in", 250, "4000250"}, {"set", 0, "0"}, {"out", 500, "-500"}} {
		if err := w.a.MoveCard(1, m.kind, m.n, "", "x"); err != nil {
			t.Fatal(err)
		}
		x = card(m.want)
	}
	if fmt.Sprint(x["confirmed_at"]) == "0" {
		t.Error("the comparison was not dated")
	}
	for _, m := range []struct {
		id   int64
		kind string
		n    int64
	}{{1, "out", 0}, {1, "in", -5}, {1, "steal", 5}, {99, "set", 5}} {
		if w.a.MoveCard(m.id, m.kind, m.n, "", "x") == nil {
			t.Errorf("accepted %+v", m)
		}
	}
	w.pr.TestMode = true // money of test payments never counts
	_ = w.a.store.SaveProject(w.pr)
	q := w.pay("card", "100000", "IRT")
	w.receipt(q["id"], png, 200)
	_ = w.a.Approve(w.db(q["id"]).ID, 0, "x")
	w.pr.TestMode = false
	_ = w.a.store.SaveProject(w.pr)
	card("-500")
	// a project with its own cards sees only those
	_, _ = w.a.store.db.Exec(`INSERT INTO cards(number,holder) VALUES('6219861000000000','B')`)
	_, _ = w.a.store.db.Exec(`INSERT INTO project_cards VALUES(?,2)`, w.pr.ID)
	w.call("GET", "/api/v1/balances/card/1", nil, 404)
	w.call("GET", "/api/v1/balances/card/2", nil, 200)
}

func TestSetBalanceWhileMoneyArrives(t *testing.T) {
	w, _ := balWorld(t)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(2)
		go func() { defer wg.Done(); _ = w.a.MoveCard(1, "in", 10, "", "x") }()
		go func() { defer wg.Done(); _ = w.a.MoveCard(1, "out", 10, "", "x") }()
	}
	wg.Wait()
	if m, _ := cardMoney(w.a.store.db, 1); m.Balance() != 0 {
		t.Error(m)
	}
}

func TestBalanceAccess(t *testing.T) {
	w, f := balWorld(t)
	w.pr.Balances = false
	_ = w.a.store.SaveProject(w.pr)
	for _, p := range []string{"", "/card", "/card/1", "/atlas"} {
		if c := w.code(w.call("GET", "/api/v1/balances"+p, nil, 403)); c != "balances_not_allowed" {
			t.Error(c)
		}
		w.callAs("ap_wrong", "GET", "/api/v1/balances"+p, nil, 401)
	}
	w.pr.TestMode = true // made-up numbers, and nothing real is asked
	_ = w.a.store.SaveProject(w.pr)
	b := w.call("GET", "/api/v1/balances", nil, 200)
	w.want(b, "test", true)
	w.want(b, "total_usd", "85.50") // 30 + 5 + 35.5 + 15
	if len(f.calls) != 0 {
		t.Errorf("a test project reached %v", f.calls)
	}
	w.pr.TestMode, w.pr.Balances = false, true
	_ = w.a.store.SaveProject(w.pr)
	w.call("GET", "/api/v1/balances/cash", nil, 404)
	w.call("GET", "/api/v1/balances/card/999", nil, 404)
	w.call("GET", "/api/v1/balances/card/1%27--", nil, 404)
	w.call("POST", "/api/v1/balances/card", map[string]any{"amount": 5}, 404)
	_ = w.a.store.Set("atlas_key", "")
	b = w.call("GET", "/api/v1/balances/atlas", nil, 200)
	w.want(b, "error", "AtlasPay is not set up")
}

func TestBalanceInBotAndPanel(t *testing.T) {
	w, f := balWorld(t)
	for _, down := range []bool{false, true} { // the page must work with and without numbers
		if !down {
			w.a.refreshCrypto(true)
			w.a.live("atlas", balMaxAge)
		} else {
			for _, m := range allMethods {
				w.a.bal.set(m, liveBal{})
			}
		}
		rw := httptest.NewRecorder()
		w.a.newWeb().overview(rw, httptest.NewRequest("GET", "/", nil))
		s := rw.Body.String()
		if !strings.Contains(s, "Balances") || !strings.Contains(s, "</html>") || strings.Contains(s, "0xc0") || strings.Contains(s, "%!") {
			t.Errorf("overview (down=%v) is broken", down)
		}
		if !down && !strings.Contains(s, "10.944031 TRX") {
			t.Error("AtlasPay balance missing")
		}
	}
	rw := httptest.NewRecorder()
	_ = w.a.MoveCard(1, "set", 1234567, "app", "Panel")
	w.a.newWeb().cards(rw, httptest.NewRequest("GET", "/cards", nil))
	if s := rw.Body.String(); !strings.Contains(s, "1,234,567") || !strings.Contains(s, "</html>") {
		t.Error("cards page")
	}
	_ = f
	w.typed("/balances")
	w.waitTG("sendMessage", "1,234,567 Toman")
	w.waitTG("sendMessage", "10.944031 TRX")
}
