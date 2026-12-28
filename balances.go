package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// What is in each method's wallet. AtlasPay, Tronado and crypto are read live.
// Banks have no API, so a card shows what was recorded on it: money that arrived,
// minus refunds, plus the corrections the admin entered.
//
// One rule everywhere: a balance that could not be read is never shown as zero.
// It keeps the last known value and says it is old, or stays empty.

type Wallet struct {
	ID          string  `json:"id"`
	Asset       string  `json:"asset"`
	Network     string  `json:"network,omitempty"`
	Amount      *string `json:"amount"` // null: not known
	USD         *string `json:"usd"`    // estimate
	Last4       string  `json:"last4,omitempty"`
	Bank        string  `json:"bank,omitempty"`
	Holder      string  `json:"holder,omitempty"`
	Enabled     *bool   `json:"enabled,omitempty"`
	Received    *string `json:"received,omitempty"`
	Out         *string `json:"refunded,omitempty"`
	Corrected   *string `json:"corrections,omitempty"`
	ConfirmedAt *int64  `json:"confirmed_at,omitempty"` // when the admin last compared it with the bank, 0 = never
	usd         *float64
	toman       int64
}

type Balance struct {
	Method    string   `json:"method"`
	Name      string   `json:"name"`
	Source    string   `json:"source"` // live | recorded | test
	Wallets   []Wallet `json:"wallets"`
	USD       *string  `json:"usd"`
	Toman     *string  `json:"toman"`
	UpdatedAt int64    `json:"updated_at"`
	Stale     bool     `json:"stale"`
	Error     string   `json:"error,omitempty"`
	usd       float64
}

type liveBal struct {
	wallets []Wallet
	at      int64 // last good answer
	tried   int64
	err     string
}

type balCache struct {
	mu    sync.Mutex
	m     map[string]liveBal
	chain sync.Mutex // one reader of the blockchains at a time
}

func (c *balCache) get(k string) liveBal { c.mu.Lock(); defer c.mu.Unlock(); return c.m[k] }
func (c *balCache) set(k string, v liveBal) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]liveBal{}
	}
	c.m[k] = v
}

const (
	balPeek   = -1 // only what is already known, never waits for a gateway
	balMaxAge = 60
	balFresh  = 5
)

func strp(s string) *string { return &s }

// ---------- prices ----------

var priceURL = "https://api.coingecko.com/api/v3/simple/price?ids=tron,the-open-network,binancecoin&vs_currencies=usd"

var prices struct {
	sync.Mutex
	usd       map[string]float64
	at, tried time.Time
}

// refreshPrices is called by the refreshers, so reading a balance never waits for it.
func refreshPrices() {
	prices.Lock()
	defer prices.Unlock()
	if time.Since(prices.at) < 5*time.Minute || time.Since(prices.tried) < 30*time.Second {
		return
	}
	prices.tried = time.Now()
	var j map[string]struct {
		USD float64 `json:"usd"`
	}
	if err := getJSON(priceURL, &j); err != nil {
		log.Printf("coin prices: %v", err)
		return
	}
	m := map[string]float64{"TRX": j["tron"].USD, "TON": j["the-open-network"].USD, "BNB": j["binancecoin"].USD}
	prices.usd, prices.at = m, time.Now()
}

func assetUSD(asset string, amount float64) *float64 {
	if asset == "USDT" || amount == 0 {
		return &amount
	}
	prices.Lock()
	defer prices.Unlock()
	p := prices.usd[asset]
	if p <= 0 || time.Since(prices.at) > 24*time.Hour {
		return nil
	}
	v := amount * p
	return &v
}

// ---------- numbers ----------

// units prints a raw on-chain integer exactly ("12129335", 6 -> "12.129335").
func units(n *big.Int, dec int) string {
	s := new(big.Int).Abs(n).String()
	if len(s) <= dec {
		s = strings.Repeat("0", dec-len(s)+1) + s
	}
	if dec > 0 {
		s = strings.TrimRight(strings.TrimRight(s[:len(s)-dec]+"."+s[len(s)-dec:], "0"), ".")
	}
	if n.Sign() < 0 {
		s = "-" + s
	}
	return s
}

func coin(id, asset, network, amount string) Wallet {
	w := Wallet{ID: id, Asset: asset, Network: network, Amount: &amount}
	f, _ := strconv.ParseFloat(amount, 64)
	w.usd = assetUSD(asset, f)
	return w
}

// ---------- addresses ----------

const b58 = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// tronHex turns T… into the 20-byte form the JSON-RPC wants, checking the checksum.
func tronHex(a string) (string, error) {
	n := new(big.Int)
	for _, c := range a {
		i := strings.IndexRune(b58, c)
		if i < 0 {
			return "", errors.New("not a TRON address")
		}
		n.Add(n.Mul(n, big.NewInt(58)), big.NewInt(int64(i)))
	}
	if n.BitLen() > 200 {
		return "", errors.New("not a TRON address")
	}
	b := n.FillBytes(make([]byte, 25))
	h := sha256.Sum256(b[:21])
	h = sha256.Sum256(h[:])
	if b[0] != 0x41 || !bytes.Equal(h[:4], b[21:]) {
		return "", errors.New("not a TRON address")
	}
	return "0x" + hex.EncodeToString(b[1:21]), nil
}

// tonRaw turns EQ…/UQ… into workchain:HEX, the form the indexer answers with.
func tonRaw(a string) (string, error) {
	b, err := base64.URLEncoding.DecodeString(strings.NewReplacer("+", "-", "/", "_").Replace(a))
	if err != nil || len(b) != 36 {
		return "", errors.New("not a TON address")
	}
	var crc uint16
	for _, x := range b[:34] {
		crc ^= uint16(x) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	if byte(crc>>8) != b[34] || byte(crc) != b[35] {
		return "", errors.New("not a TON address")
	}
	return fmt.Sprintf("%d:%X", int8(b[1]), b[2:34]), nil
}

func bscHex(a string) (string, error) {
	if b, err := hex.DecodeString(strings.TrimPrefix(a, "0x")); err != nil || len(b) != 20 || !strings.HasPrefix(a, "0x") {
		return "", errors.New("not a BNB Chain address")
	}
	return strings.ToLower(a), nil
}

func checkAddr(chain, a string) (err error) {
	switch chain {
	case "tron":
		_, err = tronHex(a)
	case "ton":
		_, err = tonRaw(a)
	case "bsc":
		_, err = bscHex(a)
	default:
		err = fmt.Errorf("unknown network %q", chain)
	}
	return
}

// ---------- reading the chains ----------

var (
	// each network has a second node, asked when the first one fails or refuses
	tronRPC   = []string{"https://tron-evm-rpc.publicnode.com", "https://api.trongrid.io/jsonrpc"}
	bscRPC    = []string{"https://bsc-rpc.publicnode.com", "https://bsc-dataseed.binance.org"}
	tonAPI    = "https://toncenter.com/api/v3"
	chainPace = 300 * time.Millisecond // the free endpoints allow only a few calls a second
	tonPace   = 1300 * time.Millisecond
)

type chainInfo struct {
	native    string
	nativeDec int
	usdt      string
	usdtDec   int
}

var chainsInfo = map[string]chainInfo{
	"tron": {"TRX", 6, "0xa614f803b6fd780986a42c78ec9c7f77e6ded13c", 6},
	"ton":  {"TON", 9, "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs", 6},
	"bsc":  {"BNB", 18, "0x55d398326f99059ff775485246999027b3197955", 18},
}

var chainOrder = []string{"tron", "ton", "bsc"}

type holding struct{ usdt, native *big.Int }

func ethCall(rpc []string, method string, params ...any) (*big.Int, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	var last error
	for try := range 4 {
		time.Sleep(chainPace * time.Duration(1+2*try))
		resp, err := (&http.Client{Timeout: 12 * time.Second}).Post(rpc[try%len(rpc)], "application/json", bytes.NewReader(body))
		if err != nil {
			last = err
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			last = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		var j struct {
			Result string `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &j); err != nil {
			last = err
			continue
		}
		if j.Error != nil {
			last = errors.New(j.Error.Message)
			continue
		}
		n, ok := new(big.Int).SetString(strings.TrimPrefix(j.Result, "0x"), 16)
		if !ok { // "0x" would mean the contract did not answer: that is not a zero
			last = fmt.Errorf("unexpected answer %.40q", j.Result)
			continue
		}
		return n, nil
	}
	return nil, last
}

func ethHolding(rpc []string, usdt, addr string) (h holding, err error) {
	if h.usdt, err = ethCall(rpc, "eth_call", map[string]string{"to": usdt, "data": "0x70a08231" + strings.Repeat("0", 24) + strings.TrimPrefix(addr, "0x")}, "latest"); err != nil {
		return
	}
	h.native, err = ethCall(rpc, "eth_getBalance", addr, "latest")
	return
}

func tonGet(path string, q url.Values, out any) (err error) {
	for try := range 3 {
		time.Sleep(tonPace * time.Duration(1+2*try))
		if err = getJSON(or(look().Ton, tonAPI)+path+"?"+q.Encode(), out); err == nil {
			return nil
		}
	}
	return
}

// tonHoldings asks for many addresses in one call.
func tonHoldings(addrs []string) (map[string]holding, error) {
	byRaw := map[string]string{}
	out := map[string]holding{}
	for _, a := range addrs {
		raw, err := tonRaw(a)
		if err != nil {
			return nil, err
		}
		byRaw[raw] = a
		out[a] = holding{new(big.Int), new(big.Int)}
	}
	var st struct {
		Accounts *[]struct {
			Address string `json:"address"`
			Balance string `json:"balance"`
		} `json:"accounts"`
	}
	if err := tonGet("/accountStates", url.Values{"address": addrs, "include_boc": {"false"}}, &st); err != nil {
		return nil, err
	}
	var jw struct {
		Wallets *[]struct {
			Owner   string `json:"owner"`
			Balance string `json:"balance"`
		} `json:"jetton_wallets"`
	}
	if err := tonGet("/jetton/wallets", url.Values{"owner_address": addrs, "jetton_address": {chainsInfo["ton"].usdt}, "limit": {"1000"}}, &jw); err != nil {
		return nil, err
	}
	if st.Accounts == nil || jw.Wallets == nil {
		return nil, errors.New("unexpected answer from the TON indexer")
	}
	add := func(owner, n string, usdt bool) error {
		a, ok := byRaw[strings.ToUpper(owner)]
		if !ok {
			return nil
		}
		v, ok := new(big.Int).SetString(n, 10)
		if !ok {
			return fmt.Errorf("unexpected TON balance %.40q", n)
		}
		if usdt {
			out[a].usdt.Add(out[a].usdt, v)
		} else {
			out[a].native.Set(v)
		}
		return nil
	}
	for _, x := range *st.Accounts {
		if err := add(x.Address, x.Balance, false); err != nil {
			return nil, err
		}
	}
	for _, x := range *jw.Wallets {
		if err := add(x.Owner, x.Balance, true); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func holdingOf(chain, addr string) (holding, error) {
	switch chain {
	case "tron":
		h, err := tronHex(addr)
		if err != nil {
			return holding{}, err
		}
		return ethHolding(orList(look().Tron, tronRPC), chainsInfo["tron"].usdt, h)
	case "bsc":
		h, err := bscHex(addr)
		if err != nil {
			return holding{}, err
		}
		return ethHolding(orList(look().Bsc, bscRPC), chainsInfo["bsc"].usdt, h)
	}
	return holding{}, errors.New("unknown network")
}

// ---------- AtlasPay and the Tronado wallet ----------

func (a *Atlas) Balance() (string, error) {
	var b struct {
		Data struct {
			TRX *json.Number `json:"availableTrx"`
		} `json:"data"`
	}
	if err := a.req("GET", "/balance", nil, &b); err != nil {
		return "", err
	}
	if b.Data.TRX == nil {
		return "", errors.New("AtlasPay sent no balance")
	}
	f, _, err := big.ParseFloat(b.Data.TRX.String(), 10, 128, big.ToZero)
	if err != nil {
		return "", err
	}
	n, _ := f.Mul(f, big.NewFloat(1e6)).Int(nil)
	return units(n, 6), nil
}

func (a *App) fetchLive(m string) ([]Wallet, error) {
	refreshPrices()
	switch m {
	case "atlas":
		at, err := a.atlas()
		if err != nil {
			return nil, err
		}
		n, err := at.Balance()
		if err != nil {
			return nil, err
		}
		return []Wallet{coin("trx", "TRX", "", n)}, nil
	case "tronado":
		h, err := holdingOf("tron", a.store.Get("tronado_wallet"))
		if err != nil {
			return nil, err
		}
		return []Wallet{coin("trx", "TRX", "tron", units(h.native, 6)), coin("usdt", "USDT", "tron", units(h.usdt, 6))}, nil
	}
	return nil, errors.New("not a live method")
}

// live returns the cached answer, asking again when it is older than maxAge seconds.
func (a *App) live(m string, maxAge int64) liveBal {
	c := a.bal.get(m)
	if maxAge == balPeek || !a.configured(m) || now()-c.at < maxAge || now()-c.tried < balFresh {
		return c
	}
	defer a.lock("bal-" + m)()
	if c = a.bal.get(m); now()-c.at < maxAge || now()-c.tried < balFresh { // someone else just asked
		return c
	}
	c.tried = now()
	if ws, err := a.fetchLive(m); err != nil {
		log.Printf("balance %s: %v", m, err)
		c.err = methodName(m) + " did not give its balance"
	} else {
		c.wallets, c.at, c.err = ws, now(), ""
	}
	a.bal.set(m, c)
	return c
}

// ---------- crypto: every deposit address the gateway ever gave out ----------

func (s *Store) AddAddr(chain, addr string, seen int64) error {
	_, err := s.db.Exec(`INSERT INTO chain_addrs(chain,address,seen_at) VALUES(?,?,?) ON CONFLICT(chain,address) DO NOTHING`, chain, addr, seen)
	return err
}

func (a *App) learnAddresses() error {
	var l struct {
		Data *[]struct {
			Chain   string    `json:"chain"`
			Address string    `json:"deposit_address"`
			Created time.Time `json:"created_at"`
		} `json:"data"`
	}
	if err := a.cryptoReq("GET", "/api/invoices", nil, &l); err != nil {
		return err
	}
	if l.Data == nil {
		return errors.New("crypto gateway: unexpected invoice list")
	}
	for _, x := range *l.Data {
		if err := checkAddr(x.Chain, x.Address); err != nil {
			return fmt.Errorf("crypto gateway address: %w", err)
		}
		if err := a.store.AddAddr(x.Chain, x.Address, x.Created.Unix()); err != nil {
			return err
		}
	}
	return nil
}

// refreshCrypto reads the addresses that hold money or are new; the quiet ones
// are looked at again once a day, in case somebody pays to an old address.
func (a *App) refreshCrypto(quiet bool) {
	if !a.configured("crypto") {
		return
	}
	if quiet {
		a.bal.chain.Lock()
	} else if !a.bal.chain.TryLock() {
		return // the background reader is busy with it: answer with what is known
	}
	defer a.bal.chain.Unlock()
	c := a.bal.get("crypto")
	if !quiet && now()-c.tried < balFresh {
		return
	}
	refreshPrices()
	var fails []error
	if err := a.learnAddresses(); err != nil {
		fails = append(fails, err)
	}
	for _, chain := range chainOrder {
		if err := a.refreshChain(chain, quiet); err != nil {
			fails = append(fails, fmt.Errorf("%s: %w", chain, err))
		}
	}
	c.tried, c.err = now(), ""
	if len(fails) > 0 {
		log.Printf("crypto balances: %v", errors.Join(fails...))
		c.err = "some wallets could not be read"
	} else {
		c.at = now()
	}
	a.bal.set("crypto", c)
}

func (a *App) refreshChain(chain string, quiet bool) error {
	where := `(usdt NOT IN ('','0') OR native NOT IN ('','0') OR seen_at>? OR checked_at=0)`
	args := []any{chain, now() - 3*86400}
	if quiet {
		where = `(` + where + ` OR checked_at<?)`
		args = append(args, now()-86400)
	}
	rows, err := a.store.db.Query(`SELECT address FROM chain_addrs WHERE chain=? AND `+where+` ORDER BY checked_at LIMIT 60`, args...)
	if err != nil {
		return err
	}
	var addrs []string
	for rows.Next() {
		var x string
		if err := rows.Scan(&x); err != nil {
			rows.Close()
			return err
		}
		addrs = append(addrs, x)
	}
	rows.Close()
	save := func(addr string, h holding) error {
		_, err := a.store.db.Exec(`UPDATE chain_addrs SET usdt=?,native=?,checked_at=? WHERE chain=? AND address=?`, h.usdt.String(), h.native.String(), now(), chain, addr)
		return err
	}
	if chain == "ton" {
		for len(addrs) > 0 {
			n := min(20, len(addrs))
			hs, err := tonHoldings(addrs[:n])
			if err != nil {
				return err
			}
			for x, h := range hs {
				if err := save(x, h); err != nil {
					return err
				}
			}
			addrs = addrs[n:]
		}
		return nil
	}
	for _, x := range addrs {
		h, err := holdingOf(chain, x)
		if err != nil {
			return err // an endpoint that is down fails for all: try again next time
		}
		if err := save(x, h); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) cryptoWallets() (ws []Wallet, unread int64, oldest int64, err error) {
	rows, err := a.store.db.Query(`SELECT chain,usdt,native,checked_at,seen_at FROM chain_addrs`)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	sums := map[string]holding{}
	for _, c := range chainOrder {
		sums[c] = holding{new(big.Int), new(big.Int)}
	}
	known := map[string]bool{}
	missing := map[string]bool{}
	for rows.Next() {
		var c, u, n string
		var at, seen int64
		if err = rows.Scan(&c, &u, &n, &at, &seen); err != nil {
			return
		}
		if at == 0 {
			unread++
			if now()-seen > 3*86400 { // a brand-new address is almost surely empty, an old one may hold money
				missing[c] = true
			}
			continue
		}
		known[c] = true
		x, ok1 := new(big.Int).SetString(u, 10)
		y, ok2 := new(big.Int).SetString(n, 10)
		if !ok1 || !ok2 {
			err = fmt.Errorf("bad stored balance on %s", c)
			return
		}
		sums[c].usdt.Add(sums[c].usdt, x)
		sums[c].native.Add(sums[c].native, y)
		if (x.Sign() != 0 || y.Sign() != 0) && (oldest == 0 || at < oldest) {
			oldest = at
		}
	}
	for _, c := range chainOrder {
		i := chainsInfo[c]
		for _, p := range []struct {
			asset string
			n     *big.Int
			dec   int
		}{{"USDT", sums[c].usdt, i.usdtDec}, {i.native, sums[c].native, i.nativeDec}} {
			w := coin(c+"-"+strings.ToLower(p.asset), p.asset, c, units(p.n, p.dec))
			if missing[c] || (unread > 0 && !known[c]) { // half a sum is not a balance
				w.Amount, w.usd = nil, nil
			}
			ws = append(ws, w)
		}
	}
	return ws, unread, oldest, rows.Err()
}

// ---------- cards ----------

type CardMoney struct {
	Received, Refunded, Moved int64
	ConfirmedAt               int64
}

func (c CardMoney) Balance() int64 { return c.Received - c.Refunded + c.Moved }

type querier interface{ QueryRow(string, ...any) *sql.Row }

func cardMoney(q querier, id int64) (m CardMoney, err error) {
	// received counts in every state: an underpaid or rejected payment can have left money on the card
	err = q.QueryRow(`SELECT
		(SELECT COALESCE(SUM(received),0) FROM payments WHERE card_id=?1 AND test=0),
		(SELECT COALESCE(SUM(r.amount),0) FROM refunds r JOIN payments p ON p.id=r.payment_id WHERE p.card_id=?1 AND p.test=0),
		(SELECT COALESCE(SUM(amount),0) FROM card_moves WHERE card_id=?1),
		(SELECT COALESCE(MAX(created_at),0) FROM card_moves WHERE card_id=?1 AND kind='set')`, id).Scan(&m.Received, &m.Refunded, &m.Moved, &m.ConfirmedAt)
	return
}

type CardMove struct {
	ID, CardID, Amount, CreatedAt int64
	Kind, Note, Actor             string
}

func (s *Store) CardMoves(id int64, n int) []CardMove {
	rows, err := s.db.Query(`SELECT id,card_id,kind,amount,note,actor,created_at FROM card_moves WHERE card_id=? ORDER BY id DESC LIMIT ?`, id, n)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []CardMove
	for rows.Next() {
		var m CardMove
		if rows.Scan(&m.ID, &m.CardID, &m.Kind, &m.Amount, &m.Note, &m.Actor, &m.CreatedAt) == nil {
			out = append(out, m)
		}
	}
	return out
}

// MoveCard records what the admin did at the bank: "set" (the bank shows exactly
// this), "in" or "out". Payments themselves are counted automatically.
func (a *App) MoveCard(id int64, kind string, amount int64, note, actor string) error {
	c, err := a.store.Card(id)
	if err != nil {
		return errors.New("no such card")
	}
	if amount < 0 || amount > maxAmount || (kind != "set" && amount == 0) {
		return errors.New("enter the amount in Toman")
	}
	tx, err := a.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n, text := amount, ""
	switch kind {
	case "set":
		m, err := cardMoney(tx, id)
		if err != nil {
			return err
		}
		n, text = amount-m.Balance(), "balance set to "+fmtMoney(amount, IRT)
	case "in":
		text = "money in, " + fmtMoney(amount, IRT)
	case "out":
		n, text = -amount, "money out, "+fmtMoney(amount, IRT)
	default:
		return errors.New("unknown action")
	}
	if _, err := tx.Exec(`INSERT INTO card_moves(card_id,kind,amount,note,actor,created_at) VALUES(?,?,?,?,?,?)`, id, kind, n, note, actor, now()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.store.AddEvent(0, 0, "card", "Card •••• "+last4(c.Number)+": "+text, actor)
	return nil
}

// ---------- the answer ----------

var testWallets = map[string][]Wallet{ // a test project never sees real money
	"atlas": {{ID: "trx", Asset: "TRX", Amount: strp("100")}}, "tronado": {{ID: "trx", Asset: "TRX", Network: "tron", Amount: strp("50")}},
	"crypto": {{ID: "tron-usdt", Asset: "USDT", Network: "tron", Amount: strp("25.5")}, {ID: "ton-usdt", Asset: "USDT", Network: "ton", Amount: strp("10")}},
	"card":   {{ID: "1", Asset: IRT, Amount: strp("1500000"), Last4: "0006", Bank: "Test Bank", Holder: "Test Holder"}},
}

// Balance builds one method's answer. pr limits the cards to the project's own.
func (a *App) Balance(m string, pr *Project, maxAge int64) (*Balance, error) {
	b := &Balance{Method: m, Name: methodName(m), Source: "live", Wallets: []Wallet{}}
	switch {
	case pr != nil && pr.TestMode:
		b.Source, b.UpdatedAt = "test", now()
		for _, w := range testWallets[m] {
			f, _ := strconv.ParseFloat(*w.Amount, 64)
			switch w.Asset {
			case "TRX":
				f *= 0.3
			case IRT:
				f /= 300000
			}
			w.usd = &f
			b.Wallets = append(b.Wallets, w)
		}
	case m == "card":
		b.Source, b.UpdatedAt = "recorded", now()
		cards, err := a.store.Cards(false)
		if err != nil {
			return nil, err
		}
		var only map[int64]bool
		if pr != nil {
			only = a.store.ProjCards(pr.ID)
		}
		rate, _ := a.rates.Toman(nil)
		for _, c := range cards {
			if len(only) > 0 && !only[c.ID] {
				continue
			}
			mo, err := cardMoney(a.store.db, c.ID)
			if err != nil {
				return nil, err
			}
			on := c.Enabled
			w := Wallet{ID: itoa(c.ID), Asset: IRT, Amount: strp(itoa(mo.Balance())), Last4: last4(c.Number), Bank: c.Bank, Holder: c.Holder, Enabled: &on,
				Received: strp(itoa(mo.Received)), Out: strp(itoa(mo.Refunded)), Corrected: strp(itoa(mo.Moved)), ConfirmedAt: &mo.ConfirmedAt, toman: mo.Balance()}
			if rate > 0 {
				f := float64(mo.Balance()) / float64(rate)
				w.usd = &f
			}
			b.Wallets = append(b.Wallets, w)
		}
	case !a.configured(m):
		b.Error, b.Stale = methodName(m)+" is not set up", true
	case m == "crypto":
		if c := a.bal.get("crypto"); maxAge != balPeek && now()-c.at >= max(maxAge, balFresh) && (maxAge <= balFresh || c.tried == 0) {
			a.refreshCrypto(false)
		}
		c := a.bal.get("crypto")
		ws, unread, oldest, err := a.cryptoWallets()
		if err != nil {
			return nil, err
		}
		b.Wallets, b.UpdatedAt, b.Error = ws, c.at, c.err
		if c.at == 0 {
			b.UpdatedAt = oldest
		}
		if unread > 0 && b.Error == "" {
			b.Error = fmt.Sprintf(T("%d wallets are not read yet"), unread)
		}
		b.Stale = b.Error != "" || now()-c.at > 30*60
	default:
		c := a.live(m, maxAge)
		b.Wallets, b.UpdatedAt, b.Error = append(b.Wallets, c.wallets...), c.at, c.err
		if c.at == 0 && b.Error == "" {
			b.Error = "not read yet"
		}
		b.Stale = b.Error != "" || now()-c.at > 30*60
	}
	all, toman := len(b.Wallets) > 0 || m == "card", int64(0)
	for i := range b.Wallets {
		w := &b.Wallets[i]
		toman += w.toman
		if w.usd == nil {
			all = false
			continue
		}
		b.usd += *w.usd
		w.USD = strp(fmt.Sprintf("%.2f", *w.usd))
	}
	if all {
		b.USD = strp(fmt.Sprintf("%.2f", b.usd))
		if b.Source == "recorded" {
			b.Toman = strp(itoa(toman))
		} else if r, err := a.rates.Toman(nil); err == nil {
			b.Toman = strp(itoa(int64(b.usd * float64(r))))
		}
	} else if m == "card" {
		b.Toman = strp(itoa(toman))
	}
	return b, nil
}

// Balances asks all methods at the same time.
func (a *App) Balances(pr *Project, maxAge int64) (map[string]any, []*Balance, error) {
	out := make([]*Balance, len(allMethods))
	errs := make([]error, len(allMethods))
	var wg sync.WaitGroup
	for i, m := range allMethods {
		wg.Add(1)
		go func() { defer wg.Done(); out[i], errs[i] = a.Balance(m, pr, maxAge) }()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}
	total, complete := 0.0, true
	for _, b := range out {
		total += b.usd
		if b.USD == nil || b.Stale {
			complete = false
		}
	}
	res := map[string]any{"balances": out, "total_usd": fmt.Sprintf("%.2f", total), "total_toman": nil, "complete": complete, "test": pr != nil && pr.TestMode}
	if r, err := a.rates.Toman(nil); err == nil {
		res["total_toman"] = itoa(int64(total * float64(r)))
	}
	return res, out, nil
}

func (a *App) balanceText() string {
	_, list, err := a.Balances(nil, balMaxAge)
	if err != nil {
		return "Could not read the balances."
	}
	var b strings.Builder
	b.WriteString(T("💼 <b>Balances</b>\n"))
	for _, x := range list {
		fmt.Fprintf(&b, "\n<b>%s</b>", esc(x.Name))
		if x.USD != nil && x.Method != "card" {
			fmt.Fprintf(&b, T(" about $%s"), *x.USD)
		}
		b.WriteString("\n")
		for _, w := range x.Wallets {
			switch {
			case w.Amount == nil:
				fmt.Fprintf(&b, T("%s %s: unknown\n"), esc(w.Network), w.Asset)
			case x.Method == "card":
				fmt.Fprintf(&b, "•••• %s %s: %s\n", w.Last4, esc(w.Bank), fmtMoney(w.toman, IRT))
			case *w.Amount != "0" || len(x.Wallets) == 1:
				fmt.Fprintf(&b, "%s %s\n", *w.Amount, strings.TrimSpace(w.Asset+" "+x.netName(w)))
			}
		}
		if x.Error != "" {
			fmt.Fprintf(&b, "⚠️ %s\n", esc(x.Error))
		}
	}
	b.WriteString(T("\nCards show what was recorded here, not the bank's own number."))
	return b.String()
}

func (b *Balance) netName(w Wallet) string {
	if b.Method != "crypto" {
		return ""
	}
	return "on " + map[string]string{"tron": "TRON", "ton": "TON", "bsc": "BNB Chain"}[w.Network]
}

// ---------- API ----------

func (w *Web) balanceAccess(rw http.ResponseWriter, r *http.Request, pr *Project) (int64, bool) {
	if !pr.Balances && !pr.TestMode {
		apiFail(rw, &APIError{403, "balances_not_allowed", "this project may not read balances; allow it on the project's page in the panel"})
		return 0, false
	}
	if r.URL.Query().Get("fresh") == "1" && w.limit.allow("fresh"+itoa(pr.ID), 6) {
		return balFresh, true
	}
	return balMaxAge, true
}

func (w *Web) apiBalances(rw http.ResponseWriter, r *http.Request, pr *Project) {
	age, ok := w.balanceAccess(rw, r, pr)
	if !ok {
		return
	}
	res, _, err := w.app.Balances(pr, age)
	if err != nil {
		log.Printf("balances: %v", err)
		apiFail(rw, &APIError{500, "internal", "could not read the balances"})
		return
	}
	writeJSON(rw, 200, res)
}

func (w *Web) apiBalance(rw http.ResponseWriter, r *http.Request, pr *Project) {
	age, ok := w.balanceAccess(rw, r, pr)
	if !ok {
		return
	}
	m, id := r.PathValue("method"), r.PathValue("id")
	if !has(allMethods, m) {
		apiFail(rw, &APIError{404, "unknown_method", "method must be one of " + strings.Join(allMethods, ", ")})
		return
	}
	b, err := w.app.Balance(m, pr, age)
	if err != nil {
		log.Printf("balance %s: %v", m, err)
		apiFail(rw, &APIError{500, "internal", "could not read the balance"})
		return
	}
	if id == "" {
		writeJSON(rw, 200, b)
		return
	}
	for _, x := range b.Wallets {
		if x.ID == id {
			writeJSON(rw, 200, map[string]any{"method": m, "source": b.Source, "wallet": x, "updated_at": b.UpdatedAt, "stale": b.Stale, "error": b.Error})
			return
		}
	}
	if len(b.Wallets) == 0 && b.Error != "" {
		apiFail(rw, &APIError{502, "balance_unavailable", b.Error})
		return
	}
	apiFail(rw, &APIError{404, "not_found", "this project has no such wallet or card"})
}
