package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// App holds the payment rules. The API, the admin bot, the panel and the jobs
// all go through these methods, so a payment can only change in one place.
type App struct {
	store *Store
	rates *Rates
	tg    *TG
	dir   string // receipts live here
	locks sync.Map
	wakeD chan struct{} // callbacks waiting
	wakeO chan struct{} // admin messages waiting
	ask   sync.Map      // admin chat id -> *question (the bot asked for a typed answer)
	warn  sync.Map      // throttled problem messages
	bal   balCache      // last known balances

	custom     string // folder with the owner's texts, pages and styles
	trustProxy bool   // behind a reverse proxy: believe its X-Forwarded headers
}

func newApp(st *Store, dir string) *App {
	a := &App{custom: filepath.Join(filepath.Dir(dir), "custom"), store: st, rates: &Rates{st: st}, tg: &TG{}, dir: dir, wakeD: make(chan struct{}, 1), wakeO: make(chan struct{}, 1)}
	loadTexts(filepath.Join(a.custom, "texts.json"))
	a.applyLook()
	return a
}

func (a *App) lock(key string) func() {
	m, _ := a.locks.LoadOrStore(key, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}
func (a *App) lockPay(id int64) func() { return a.lock("p" + strconv.FormatInt(id%1024, 10)) }

func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashToken(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }

func newToken() (tok, hash, hint string) {
	tok = "ap_" + randHex(24)
	return tok, hashToken(tok), tok[:7] + "…" + tok[len(tok)-4:]
}

func esc(s string) string { return html.EscapeString(s) }

func (a *App) projectOf(p *Payment) *Project {
	pr, err := a.store.Project(p.ProjectID)
	if err != nil {
		return &Project{ID: p.ProjectID, Name: "deleted project", ExpireMin: 60}
	}
	return pr
}

// APIError is what a project gets back: a stable code and a plain explanation.
type APIError struct {
	HTTP int    `json:"-"`
	Code string `json:"code"`
	Msg  string `json:"message"`
}

func (e *APIError) Error() string { return e.Msg }
func bad(code, msg string, args ...any) *APIError {
	return &APIError{http.StatusBadRequest, code, fmt.Sprintf(msg, args...)}
}

// ---------- quotes ----------

type Quote struct {
	Method      string
	PayCurrency string
	PayAmount   int64
	Fee         int64
	Rate        int64
	USD         int64
}

// limits of one payment, in the method's own currency (0 = none).
func (a *App) limits(pm ProjMethod, method string) (lo, hi int64) {
	lo, hi = pm.Min, pm.Max
	if method == "atlas" {
		if g := a.store.GetInt("atlas_min"); g > lo {
			lo = g
		}
		if g := a.store.GetInt("atlas_max"); g > 0 && (hi == 0 || g < hi) {
			hi = g
		}
	}
	return lo, hi
}

func (a *App) quote(pr *Project, amount int64, cur, method string) (*Quote, *APIError) {
	if !has(allMethods, method) {
		return nil, bad("unknown_method", "method must be one of %s", strings.Join(allMethods, ", "))
	}
	pm := a.store.ProjMethods(pr.ID)[method]
	if !pm.Enabled || (!pr.TestMode && (!a.store.GetBool("m_"+method) || !a.configured(method))) {
		return nil, bad("method_unavailable", "%s is not available for this project", methodName(method))
	}
	q := &Quote{Method: method, PayCurrency: payCurrency(method)}
	noRate := func(err error) *APIError { return &APIError{503, "rate_unavailable", err.Error()} }
	usd, err := a.rates.Convert(amount, cur, USD, pr)
	if err != nil {
		return nil, noRate(err)
	}
	q.USD = usd
	q.Rate, _ = a.rates.Toman(pr)
	base, err := a.rates.Convert(amount, cur, q.PayCurrency, pr)
	if err != nil {
		return nil, noRate(err)
	}
	total := base
	if pm.FeePct > 0 {
		total = int64(math.Ceil(float64(base)*(1+pm.FeePct/100) - 1e-6))
	}
	if q.PayCurrency == IRT && (total != base || (cur != IRT && cur != IRR)) {
		total = roundUp(total, a.store.GetInt("rate_round"))
	}
	q.Fee, q.PayAmount = 0, total
	if pm.FeePct > 0 {
		q.Fee = total - base
	}
	lo, hi := a.limits(pm, method)
	if total <= 0 || total < lo {
		return nil, bad("amount_too_small", "the minimum for %s is %s", methodName(method), fmtMoney(max(lo, 1), q.PayCurrency))
	}
	if hi > 0 && total > hi {
		return nil, bad("amount_too_large", "the maximum for %s is %s", methodName(method), fmtMoney(hi, q.PayCurrency))
	}
	return q, nil
}

var testCard = Card{ID: 0, Number: "6037990000000006", Holder: "Test Holder", Bank: "Test Bank", Enabled: true}

// pickCard chooses among the project's cards that still have room today.
func (a *App) pickCard(pr *Project, amount int64) (*Card, *APIError) {
	cards, _ := a.store.Cards(true)
	only := a.store.ProjCards(pr.ID)
	var ok []*Card
	full := false
	for _, c := range cards {
		if len(only) > 0 && !only[c.ID] {
			continue
		}
		if c.DailyLimit > 0 && c.Used+amount > c.DailyLimit {
			full = true
			continue
		}
		ok = append(ok, c)
	}
	if len(ok) == 0 {
		if full {
			return nil, bad("card_limit_reached", "every card of this project has reached its daily limit")
		}
		return nil, bad("method_unavailable", "no bank card is available for this project")
	}
	switch a.store.Get("card_mode") {
	case "first":
		return ok[0], nil
	case "rotate":
		i := a.store.GetInt("card_rotate_idx")
		_ = a.store.Set("card_rotate_idx", itoa(i+1))
		return ok[int(i%int64(len(ok)))], nil
	}
	return ok[int(time.Now().UnixNano()/1000%int64(len(ok)))], nil
}

// ---------- creating ----------

type CreateReq struct {
	Amount      string
	Currency    string
	Method      string
	Network     string
	OrderID     string
	Description string
	CustID      string
	CustName    string
	CustTG      int64
	CallbackURL string
	Metadata    json.RawMessage
	ExpiresIn   int64 // minutes
	Idem        string
}

func (a *App) Create(pr *Project, r CreateReq) (*Payment, bool, *APIError) {
	r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
	if !validCurrency(r.Currency) {
		return nil, false, bad("unknown_currency", "currency must be one of %s", strings.Join(currencies(), ", "))
	}
	amount, err := parseDec(r.Amount, r.Currency)
	if err != nil {
		return nil, false, bad("bad_amount", "amount: %v", err)
	}
	if amount <= 0 {
		return nil, false, bad("bad_amount", "amount must be above zero")
	}
	for name, v := range map[string]string{"order_id": r.OrderID, "customer.id": r.CustID, "customer.name": r.CustName, "idempotency key": r.Idem} {
		if len(v) > 200 {
			return nil, false, bad("too_long", "%s is longer than 200 bytes", name)
		}
	}
	if len(r.Description) > 1000 || len(r.Metadata) > 8192 {
		return nil, false, bad("too_long", "description (1000 bytes) or metadata (8 KB) is too long")
	}
	if r.CallbackURL != "" {
		if e := sameHost(r.CallbackURL, pr.CallbackURL); e != nil {
			return nil, false, e
		}
	}
	if r.ExpiresIn < 0 || r.ExpiresIn > 7*24*60 {
		return nil, false, bad("bad_expiry", "expires_in is in minutes, at most 10080")
	}
	if r.ExpiresIn == 0 {
		r.ExpiresIn = pr.ExpireMin
	}
	if r.Idem != "" {
		defer a.lock(fmt.Sprintf("i%d:%s", pr.ID, r.Idem))()
		if old, err := a.store.payOne(`WHERE project_id=? AND idem=?`, pr.ID, r.Idem); err == nil {
			if old.Amount != amount || old.Currency != r.Currency || old.Method != r.Method {
				return nil, false, &APIError{409, "idempotency_conflict", "this idempotency key was already used for a different payment"}
			}
			return old, false, nil
		}
	}
	q, e := a.quote(pr, amount, r.Currency, r.Method)
	if e != nil {
		return nil, false, e
	}
	switch r.Method {
	case "crypto":
		if r.Network == "" {
			r.Network = "tron"
		}
		if cryptoNets[r.Network] == "" || (!pr.TestMode && !has(a.cryptoChains(), r.Network)) {
			return nil, false, bad("unknown_network", "network must be one of %s", strings.Join(a.cryptoChains(), ", "))
		}
	case "atlas":
		if r.CustTG <= 0 {
			return nil, false, bad("customer_telegram_id_required", "AtlasPay needs customer.telegram_id")
		}
	}
	if r.Method != "crypto" {
		r.Network = ""
	}
	t := now()
	p := &Payment{ProjectID: pr.ID, PID: "pay_" + randHex(10), Ref: r.OrderID, Idem: r.Idem, Method: r.Method, Network: r.Network,
		Currency: r.Currency, Amount: amount, PayCurrency: q.PayCurrency, PayAmount: q.PayAmount, Fee: q.Fee, Rate: q.Rate, USD: q.USD, Status: "pending",
		CustID: r.CustID, CustName: r.CustName, CustTG: r.CustTG, Descr: r.Description, Metadata: string(r.Metadata), CallbackURL: r.CallbackURL,
		Test: pr.TestMode, CreatedAt: t, ExpiresAt: t + r.ExpiresIn*60}
	insert := func() *APIError {
		if p.Method == "card" { // choosing and reserving happen together, so a limit cannot be overshot
			defer a.lock("cards")()
			if !pr.TestMode {
				c, e := a.pickCard(pr, p.PayAmount)
				if e != nil {
					if e.Code == "card_limit_reached" {
						a.problem("cardlimit"+itoa(pr.ID), 6*time.Hour, 0, "💳 <b>All cards of %s have reached their daily limit</b>\nNew card payments are refused until midnight, or until you raise a limit.", esc(pr.Name))
					}
					return e
				}
				p.CardID = c.ID
			}
		}
		if err := a.store.AddPayment(p); err != nil {
			log.Printf("create payment: %v", err)
			return &APIError{500, "internal", "the payment could not be saved"}
		}
		return nil
	}
	if e := insert(); e != nil {
		return nil, false, e
	}
	if p.Method == "card" && p.Test {
		b, _ := json.Marshal(map[string]any{"type": "card", "card_number": testCard.Number, "card_holder": testCard.Holder, "bank": testCard.Bank, "receipt_required": true})
		p.GwInfo = string(b)
		err = a.store.Update(p.ID, map[string]any{"gw_info": p.GwInfo})
	} else {
		err = a.startGateway(p)
	}
	if err != nil {
		_, _ = a.store.Transition(p.ID, "failed", map[string]any{"note": err.Error(), "idem": ""}, "pending")
		a.store.AddEvent(p.ID, pr.ID, "failed", err.Error(), methodName(p.Method))
		log.Printf("payment %s %s: %v", p.PID, p.Method, err)
		var ge *gwError
		if errors.As(err, &ge) {
			return nil, false, &APIError{409, ge.Code, ge.Msg}
		}
		a.problem("gw"+p.Method, 10*time.Minute, 0, "❗️ <b>%s could not start a payment</b>\n%s · %s\n<code>%s</code>", methodName(p.Method), esc(pr.Name), fmtMoney(p.PayAmount, p.PayCurrency), esc(err.Error()))
		return nil, false, &APIError{502, "gateway_error", methodName(p.Method) + " could not start the payment, try again or offer another method"}
	}
	a.store.AddEvent(p.ID, pr.ID, "created", fmt.Sprintf(T("%s by %s, to pay %s"), fmtMoney(p.Amount, p.Currency), methodName(p.Method), fmtMoney(p.PayAmount, p.PayCurrency)), "API")
	if a.store.GetBool("ev_created") {
		a.toAdmin(p.ID, "text", "", a.card(p, T("🆕 <b>Payment started</b>")), nil)
	}
	p, err = a.store.Payment(p.ID)
	if err != nil {
		return nil, false, &APIError{500, "internal", err.Error()}
	}
	return p, true, nil
}

// sameHost: a payment may name its own callback path, but only on the host the
// owner registered, so a leaked token cannot make this server call anything else.
func sameHost(u, base string) *APIError {
	x, err := url.Parse(u)
	b, err2 := url.Parse(base)
	if err != nil || err2 != nil || base == "" || x.Host != b.Host || x.Scheme != b.Scheme || x.User != nil {
		return bad("bad_callback_url", "callback_url must be on the same host as the project's registered callback address")
	}
	return nil
}

// ---------- the life of a payment ----------

var statusLabel = map[string]string{"pending": "Waiting", "review": "To review", "attention": "Needs a decision", "paid": "Paid", "rejected": "Rejected",
	"expired": "Expired", "cancelled": "Cancelled", "failed": "Failed", "refunded": "Refunded"}

var errState = errors.New("this payment was already settled")

func (a *App) tolerance(p *Payment) int64 {
	return int64(float64(p.PayAmount) * a.projectOf(p).Tolerance / 100)
}

// Settle records money a gateway reported for one part of a payment.
func (a *App) Settle(id int64, gwID string, got int64, source string) error {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	if p.GwID != gwID {
		return nil // an older part, already counted
	}
	late := p.Status == "cancelled" || p.Status == "rejected"
	if !late && p.Status != "pending" && p.Status != "expired" {
		return nil
	}
	return a.arrive(p, got, source, late, "pending", "expired", "cancelled", "rejected")
}

// arrive adds money to a payment and decides: paid, or ask the admin.
func (a *App) arrive(p *Payment, got int64, source string, late bool, from ...string) error {
	total := p.Received + got
	tol := a.tolerance(p)
	issue := ""
	switch {
	case late:
		issue = "late"
	case total < p.PayAmount-tol:
		issue = "underpaid"
	case total > p.PayAmount+tol:
		issue = "overpaid"
	}
	if issue == "" {
		return a.markPaid(p.ID, total, source, from...)
	}
	ok, err := a.store.Transition(p.ID, "attention", map[string]any{"issue": issue, "received": total, "review_at": now(), "reminded": 0}, from...)
	if err != nil || !ok {
		return err
	}
	a.after(p.ID, "payment.attention", "attention", fmt.Sprintf(T("%s: received %s of %s"), issue, fmtMoney(total, p.PayCurrency), fmtMoney(p.PayAmount, p.PayCurrency)), source)
	if p, err = a.store.Payment(p.ID); err == nil {
		a.toAdmin(p.ID, "text", "", a.issueText(p), a.reviewKB(p))
	}
	return nil
}

func (a *App) markPaid(id, received int64, actor string, from ...string) error {
	ok, err := a.store.Transition(id, "paid", map[string]any{"received": received, "issue": "", "paid_at": now()}, from...)
	if err != nil {
		return err
	}
	if !ok {
		return errState
	}
	a.after(id, "payment.paid", "paid", "Paid", actor)
	p, err := a.store.Payment(id)
	if err == nil && a.store.GetBool("ev_paid") && a.projectOf(p).Notify {
		// a decision the admin just made already shows its result under the receipt
		if !strings.HasPrefix(actor, "Admin") {
			a.toAdmin(id, "text", "", a.card(p, T("✅ <b>Paid</b>")), nil)
		}
	}
	return nil
}

// after runs whenever a payment changed: timeline, callback to the project, and
// the buttons of older bot messages.
func (a *App) after(id int64, event, kind, text, actor string) {
	p, err := a.store.Payment(id)
	if err != nil {
		return
	}
	text = T(text)
	a.store.AddEvent(id, p.ProjectID, kind, text, actor)
	if event != "" {
		a.queueCallback(p, event)
	}
	if kind != "review" && kind != "attention" {
		a.closeMessages(p, text, actor)
	}
}

// Approve accepts a payment by hand. cardID (optional) records the card the
// money really arrived on.
func (a *App) Approve(id, cardID int64, actor string) error {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	if p.Status == "paid" || p.Status == "refunded" {
		return errState
	}
	if cardID > 0 && p.Method == "card" {
		c, err := a.store.Card(cardID)
		if err != nil {
			return errors.New("card not found")
		}
		_ = a.store.Update(id, map[string]any{"card_id": c.ID})
		a.store.AddEvent(id, p.ProjectID, "card", "Arrived on card •••• "+last4(c.Number), actor)
	}
	got := p.PayAmount
	if p.Status == "attention" {
		got = p.Received // the real amount stays on record
	}
	return a.markPaid(id, got, actor, "pending", "review", "attention", "expired", "rejected", "cancelled", "failed")
}

// ReviewAmount: the admin saw a different amount on the bank statement.
func (a *App) ReviewAmount(id, got int64, actor string) error {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	if p.Method != "card" || !has([]string{"pending", "review", "expired"}, p.Status) {
		return errState
	}
	if got <= 0 {
		return errors.New("the amount must be above zero")
	}
	return a.arrive(p, got, actor, false, "pending", "review", "expired")
}

func (a *App) Reject(id int64, reason, actor string) error {
	defer a.lockPay(id)()
	ok, err := a.store.Transition(id, "rejected", map[string]any{"note": reason}, "pending", "review", "attention")
	if err != nil {
		return err
	}
	if !ok {
		return errState
	}
	text := "Rejected"
	if reason != "" {
		text += ": " + reason
	}
	a.after(id, "payment.rejected", "rejected", text, actor)
	return nil
}

// AskRest reopens an underpaid payment for the missing part.
func (a *App) AskRest(id int64, actor string) error {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	if p.Status != "attention" || p.Issue != "underpaid" || p.Due() <= 0 {
		return errState
	}
	if lo := a.store.GetInt("atlas_min"); p.Method == "atlas" && p.Due() < lo {
		return fmt.Errorf(T("the rest (%s) is below AtlasPay's minimum of %s, accept or reject instead"), fmtMoney(p.Due(), IRT), fmtMoney(lo, IRT))
	}
	p.Part++
	if err := a.store.Update(id, map[string]any{"part": p.Part}); err != nil {
		return err
	}
	if !(p.Method == "card" && p.Test) {
		if err := a.startGateway(p); err != nil {
			return fmt.Errorf(T("could not open the second payment: %w"), err)
		}
	}
	exp := now() + a.projectOf(p).ExpireMin*60
	ok, err := a.store.Transition(id, "pending", map[string]any{"issue": "", "receipt": "", "receipt_note": "", "expires_at": exp, "reminded": 0, "review_at": 0}, "attention")
	if err != nil {
		return err
	}
	if !ok {
		return errState
	}
	a.after(id, "payment.partial", "partial", "Asked for the rest: "+fmtMoney(p.Due(), p.PayCurrency), actor)
	return nil
}

func (a *App) Expire(id int64, why string) (bool, error) {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return false, err
	}
	// part of the money is already here: that is a decision, not an expiry
	if p.Received > 0 {
		ok, err := a.store.Transition(id, "attention", map[string]any{"issue": "underpaid", "review_at": now(), "reminded": 0}, "pending")
		if ok {
			a.after(id, "payment.attention", "attention", "The rest never arrived", "System")
			if p, err := a.store.Payment(id); err == nil {
				a.toAdmin(id, "text", "", a.issueText(p), a.reviewKB(p))
			}
		}
		return ok, err
	}
	ok, err := a.store.Transition(id, "expired", nil, "pending")
	if ok {
		a.after(id, "payment.expired", "expired", why, "System")
		if a.store.GetBool("ev_expired") {
			if p, err := a.store.Payment(id); err == nil {
				a.toAdmin(id, "text", "", a.card(p, T("⌛️ <b>Expired</b>")), nil)
			}
		}
	}
	return ok, err
}

func (a *App) Cancel(id int64, actor string) error {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	if p.Received > 0 {
		return errors.New("part of the money has already arrived, so this payment cannot be cancelled")
	}
	ok, err := a.store.Transition(id, "cancelled", nil, "pending")
	if err != nil {
		return err
	}
	if !ok {
		return errState
	}
	event := "payment.cancelled"
	if actor == "API" {
		event = "" // the project did it itself
	}
	a.after(id, event, "cancelled", "Cancelled", actor)
	return nil
}

func (a *App) Refund(id, amount int64, note, actor string) error {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	// rejected or cancelled payments can hold money too (underpaid, late)
	if p.Received <= 0 || has([]string{"pending", "review", "attention"}, p.Status) {
		return errors.New("there is no settled money to refund on this payment")
	}
	done := a.refunded(id)
	if amount <= 0 || done+amount > p.Received {
		return fmt.Errorf(T("the refund must be between 1 and %s"), fmtMoney(p.Received-done, p.PayCurrency))
	}
	usd, _ := a.rates.Convert(amount, p.PayCurrency, USD, a.projectOf(p))
	if p.PayAmount > 0 {
		usd = int64(math.Round(float64(p.USD) * float64(amount) / float64(p.PayAmount)))
	}
	if _, err := a.store.db.Exec(`INSERT INTO refunds(payment_id,project_id,currency,amount,usd,note,created_at) VALUES(?,?,?,?,?,?,?)`,
		id, p.ProjectID, p.PayCurrency, amount, usd, note, now()); err != nil {
		return err
	}
	if done+amount == p.Received {
		_, _ = a.store.Transition(id, "refunded", nil, "paid", "rejected", "cancelled", "expired")
	}
	a.after(id, "payment.refunded", "refund", "Refund recorded: "+fmtMoney(amount, p.PayCurrency), actor)
	return nil
}

func (a *App) refunded(id int64) int64 {
	var n int64
	_ = a.store.db.QueryRow(`SELECT COALESCE(SUM(amount),0) FROM refunds WHERE payment_id=?`, id).Scan(&n)
	return n
}

// ---------- receipts ----------

const maxReceipt = 10 << 20

var receiptTypes = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp", "application/pdf": ".pdf"}

func (a *App) AddReceipt(id int64, data []byte, note string) error {
	defer a.lockPay(id)()
	p, err := a.store.Payment(id)
	if err != nil {
		return err
	}
	if p.Method != "card" {
		return bad("receipt_not_needed", "%s payments confirm by themselves", methodName(p.Method))
	}
	fresh := p.Status == "expired" && p.ExpiresAt > now()-86400 // paid in time, sent the receipt late
	if p.Status != "pending" && p.Status != "review" && !fresh {
		return &APIError{409, "wrong_status", "this payment is " + p.Status + " and takes no receipt"}
	}
	if len(data) == 0 && strings.TrimSpace(note) == "" {
		return bad("receipt_missing", "send a file (jpg, png, webp, pdf) or a note")
	}
	if len(note) > 1000 {
		return bad("too_long", "note is longer than 1000 bytes")
	}
	f := map[string]any{"receipt_note": note, "review_at": now(), "reminded": 0}
	kind, name := "text", ""
	if len(data) > 0 {
		ct, _, _ := strings.Cut(http.DetectContentType(data), ";")
		ext := receiptTypes[ct]
		if ext == "" {
			return bad("bad_file", "the receipt must be a jpg, png, webp or pdf file")
		}
		name = fmt.Sprintf("%s-%d-%s%s", p.PID, p.Part, randHex(3), ext)
		if err := os.WriteFile(filepath.Join(a.dir, name), data, 0o600); err != nil {
			log.Printf("receipt: %v", err)
			return &APIError{500, "internal", "the receipt could not be saved"}
		}
		f["receipt"], f["receipt_type"] = name, ct
		kind = "photo"
		if ct != "image/jpeg" && ct != "image/png" {
			kind = "doc"
		}
	}
	ok, err := a.store.Transition(id, "review", f, "pending", "review", "expired")
	if err != nil || !ok {
		return &APIError{409, "wrong_status", "this payment takes no receipt any more"}
	}
	first := p.Status != "review"
	event := ""
	if first {
		event = "payment.review"
	}
	a.after(id, event, "review", "Receipt received", "API")
	if p, err = a.store.Payment(id); err == nil && a.store.GetBool("ev_receipt") {
		a.toAdmin(id, kind, name, a.receiptText(p), a.reviewKB(p))
	}
	return nil
}

// ---------- totals ----------

type Total struct {
	Project, Method string
	Count, USD      int64
	Toman, Cents    int64 // received, by pay currency
}

// Totals sums real money that arrived in [from, to).
func (a *App) Totals(from, to int64) []Total {
	rows, err := a.store.rd.Query(`SELECT pr.name, p.method, COUNT(*), COALESCE(SUM(p.usd),0),
		COALESCE(SUM(CASE WHEN p.pay_currency='IRT' THEN p.received END),0), COALESCE(SUM(CASE WHEN p.pay_currency<>'IRT' THEN p.received END),0)
		FROM payments p JOIN projects pr ON pr.id=p.project_id WHERE p.test=0 AND p.paid_at>=? AND p.paid_at<? AND p.status IN ('paid','refunded')
		GROUP BY pr.id, p.method ORDER BY pr.id, p.method`, from, to)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Total
	for rows.Next() {
		var t Total
		if rows.Scan(&t.Project, &t.Method, &t.Count, &t.USD, &t.Toman, &t.Cents) == nil {
			out = append(out, t)
		}
	}
	return out
}
