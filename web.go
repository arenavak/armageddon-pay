package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed tpl/*.html
var tplFS embed.FS

//go:embed static/*
var staticFS embed.FS

type Web struct {
	app    *App
	pages  map[string]*template.Template
	limit  *limiter
	failMu sync.Mutex
	fails  map[string][]time.Time
	once   sync.Map // nonce -> a new token, shown exactly once
}

var pageNames = []string{"login", "overview", "payments", "payment", "projects", "project", "cards", "methods", "reports", "callbacks", "log", "settings", "guide", "customize"}

func (a *App) newWeb() *Web {
	w := &Web{app: a, pages: map[string]*template.Template{}, fails: map[string][]time.Time{}, limit: &limiter{hits: map[string]*bucket{}}}
	ver := version
	if _, err := os.Stat(a.custom); err == nil { // own files may change with every start
		ver += "-" + itoa(now())
	}
	funcs := template.FuncMap{
		"cur": fmtMoney, "money": money, "dt": fmtTime, "method": methodName, "cardno": fmtCard, "last4": last4,
		"dec":    decStr,
		"status": func(s string) string { return T(statusLabel[s]) },
		"ago":    ago,
		"usd":    func(c int64) string { return fmtMoney(c, USD) },
		"list":   func(v ...string) []string { return v },
		"net3":   func(c string) string { return map[string]string{"tron": "TRON", "ton": "TON", "bsc": "BNB Chain"}[c] },
		"deref": func(s *string) string {
			if s == nil {
				return ""
			}
			return *s
		},
		"zero": func(n *int64) bool { return n == nil || *n == 0 },
		"when": func(n *int64) int64 {
			if n == nil {
				return 0
			}
			return *n
		},
		"coin": func(w Wallet) string {
			if w.Asset == IRT {
				return fmtMoney(w.toman, IRT)
			}
			return *w.Amount + " " + w.Asset
		},
		"neg": func(n int64) int64 { return -n },
		"net": func(c string) string { return cryptoNets[c] },
		"pct": func(a, b int64) int64 {
			if b <= 0 {
				return 0
			}
			return min(100, a*100/b)
		},
		"ver":   func() string { return ver },
		"look":  look,
		"theme": theme,
		"t":     T,
	}
	for _, p := range pageNames {
		w.pages[p] = a.page(p, funcs)
	}
	if a.store.Get("session_secret") == "" {
		_ = a.store.Set("session_secret", randHex(32))
	}
	return w
}

func ago(t int64) string {
	d := now() - t
	switch {
	case t == 0:
		return ""
	case d < 60:
		return T("just now")
	case d < 3600:
		return fmt.Sprintf(T("%d min ago"), d/60)
	case d < 86400:
		return fmt.Sprintf(T("%d h ago"), d/3600)
	}
	return fmt.Sprintf(T("%d days ago"), d/86400)
}

func (w *Web) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(rw http.ResponseWriter, r *http.Request) {
		if w.app.store.db.Ping() != nil {
			http.Error(rw, "database", 500)
			return
		}
		_, _ = rw.Write([]byte("ok"))
	})
	w.apiRoutes(mux)
	mux.HandleFunc("/login", w.login)
	mux.HandleFunc("POST /logout", w.logout)
	mux.HandleFunc("/static/", w.app.static)
	for path, fn := range map[string]http.HandlerFunc{"/{$}": w.overview, "/payments": w.payments, "/payment": w.payment, "/projects": w.projects, "/project": w.project,
		"/cards": w.cards, "/methods": w.methods, "/reports": w.reports, "/callbacks": w.callbacks, "/log": w.logPage, "/settings": w.settings, "/guide": w.guide, "/customize": w.customize, "/receipt": w.receipt} {
		mux.HandleFunc(path, w.auth(fn))
	}
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		h := rw.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
		h.Set("X-Robots-Tag", "noindex")
		mux.ServeHTTP(rw, r)
	})
}

// ---------- login ----------

func hashPass(p string) string {
	salt := randHex(16)
	k, _ := pbkdf2.Key(sha256.New, p, []byte(salt), 210000, 32)
	return "pbkdf2$210000$" + salt + "$" + hex.EncodeToString(k)
}

func checkPass(stored, p string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 {
		return false
	}
	iter, _ := strconv.Atoi(parts[1])
	k, err := pbkdf2.Key(sha256.New, p, []byte(parts[2]), iter, 32)
	return err == nil && subtle.ConstantTimeCompare([]byte(hex.EncodeToString(k)), []byte(parts[3])) == 1
}

func (w *Web) sign(v string) string {
	m := hmac.New(sha256.New, []byte(w.app.store.Get("session_secret")))
	m.Write([]byte(v + w.app.store.Get("admin_pass"))) // a new password ends every session
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (w *Web) secure(r *http.Request) bool {
	return r.TLS != nil || (w.app.trustProxy && r.Header.Get("X-Forwarded-Proto") == "https")
}

func (w *Web) loggedIn(r *http.Request) bool {
	c, err := r.Cookie("appay")
	if err != nil || w.app.store.Get("admin_pass") == "" {
		return false
	}
	exp, sig, _ := strings.Cut(c.Value, ".")
	n, _ := strconv.ParseInt(exp, 10, 64)
	return n > now() && hmac.Equal([]byte(sig), []byte(w.sign(exp)))
}

func (w *Web) auth(fn http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if !w.loggedIn(r) {
			http.Redirect(rw, r, "/login", http.StatusSeeOther)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Method != http.MethodPost || !sameOrigin(r) {
				http.Error(rw, "bad origin", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(rw, r.Body, 1<<20)
		}
		rw.Header().Set("Cache-Control", "no-store")
		fn(rw, r)
	}
}

func sameOrigin(r *http.Request) bool {
	src := r.Header.Get("Origin")
	if src == "" {
		src = r.Header.Get("Referer")
	}
	u, err := url.Parse(src)
	return src != "" && err == nil && u.Host == r.Host
}

// tooMany: too many wrong passwords (8 by default) in 15 minutes lock that address out.
func (w *Web) tooMany(ip string, fail bool) bool {
	w.failMu.Lock()
	defer w.failMu.Unlock()
	var keep []time.Time
	for _, t := range w.fails[ip] {
		if time.Since(t) < 15*time.Minute {
			keep = append(keep, t)
		}
	}
	if fail {
		keep = append(keep, time.Now())
	}
	if len(keep) == 0 {
		delete(w.fails, ip)
	} else {
		w.fails[ip] = keep
	}
	return int64(len(keep)) >= look().Tries
}

func (w *Web) login(rw http.ResponseWriter, r *http.Request) {
	msg := ""
	if r.Method == http.MethodPost {
		ip := w.clientIP(r)
		r.Body = http.MaxBytesReader(rw, r.Body, 1<<16)
		if w.tooMany(ip, false) {
			msg = "Too many attempts. Wait 15 minutes and try again."
		} else {
			st := w.app.store
			okUser := subtle.ConstantTimeCompare([]byte(strings.ToLower(strings.TrimSpace(r.FormValue("user")))), []byte(strings.ToLower(st.Get("admin_user")))) == 1
			if checkPass(st.Get("admin_pass"), r.FormValue("pass")) && okUser {
				exp := itoa(now() + look().Session*86400)
				http.SetCookie(rw, &http.Cookie{Name: "appay", Value: exp + "." + w.sign(exp), Path: "/", HttpOnly: true, Secure: w.secure(r), SameSite: http.SameSiteStrictMode, MaxAge: int(look().Session * 86400)})
				st.AddEvent(0, 0, "panel", "Signed in from "+ip, "Panel")
				http.Redirect(rw, r, "/", http.StatusSeeOther)
				return
			}
			if w.tooMany(ip, true) {
				st.AddEvent(0, 0, "panel", fmt.Sprintf(T("Sign-in locked for %s after %d wrong passwords"), ip, look().Tries), "Panel")
				w.app.problem("login", 30*time.Minute, 0, "🔐 <b>%d wrong passwords on the panel</b>\nAddress %s is locked for 15 minutes.", look().Tries, esc(ip))
			}
			time.Sleep(700 * time.Millisecond)
			msg = "Wrong username or password."
		}
	}
	w.render(rw, r, "login", "Sign in", map[string]any{"Err": T(msg)})
}

func (w *Web) logout(rw http.ResponseWriter, r *http.Request) {
	http.SetCookie(rw, &http.Cookie{Name: "appay", Path: "/", MaxAge: -1})
	http.Redirect(rw, r, "/login", http.StatusSeeOther)
}

// ---------- rendering ----------

type page struct {
	Page, Title string
	Flash       string
	FlashErr    bool
	Waiting     int64
	D           any
}

func (w *Web) render(rw http.ResponseWriter, r *http.Request, name, title string, d any) {
	p := page{Page: name, Title: T(title), D: d, Waiting: w.app.store.count(`SELECT COUNT(*) FROM payments WHERE status IN ('review','attention')`)}
	if c, err := r.Cookie("flash"); err == nil {
		if b, err := base64.RawURLEncoding.DecodeString(c.Value); err == nil && len(b) > 1 {
			p.Flash, p.FlashErr = string(b[1:]), b[0] == '!'
		}
		http.SetCookie(rw, &http.Cookie{Name: "flash", Path: "/", MaxAge: -1})
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := w.pages[name].ExecuteTemplate(rw, "layout", p); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

// back finishes a form: a message for the next page, then a redirect.
func (w *Web) back(rw http.ResponseWriter, r *http.Request, to, ok string, err error) {
	v := "." + T(ok)
	if err != nil {
		v = "!" + T(err.Error())
	}
	http.SetCookie(rw, &http.Cookie{Name: "flash", Value: base64.RawURLEncoding.EncodeToString([]byte(v)), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 60})
	http.Redirect(rw, r, to, http.StatusSeeOther)
}

func fInt(r *http.Request, k string) int64 {
	n, _ := strconv.ParseInt(strings.NewReplacer(",", "", " ", "").Replace(latinDigits(r.FormValue(k))), 10, 64)
	return n
}
func fFloat(r *http.Request, k string) float64 {
	f, _ := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(latinDigits(r.FormValue(k))), ",", "."), 64)
	if f != f || f > 1000 || f < -1000 {
		return 0
	}
	return f
}
func fStr(r *http.Request, k string) string { return strings.TrimSpace(r.FormValue(k)) }
func fOn(r *http.Request, k string) string {
	if r.FormValue(k) != "" {
		return "1"
	}
	return "0"
}

func (w *Web) projNames() map[int64]string {
	m := map[int64]string{}
	ps, _ := w.app.store.Projects()
	for _, p := range ps {
		m[p.ID] = p.Name
	}
	return m
}

type row struct {
	*Payment
	Project string
}

func (w *Web) rows(list []*Payment) []row {
	names := w.projNames()
	out := make([]row, 0, len(list))
	for _, p := range list {
		out = append(out, row{p, names[p.ProjectID]})
	}
	return out
}

// ---------- overview ----------

type sum struct{ Count, USD int64 }

func (w *Web) sum(from, to int64) sum {
	var s sum
	for _, t := range w.app.Totals(from, to) {
		s.Count += t.Count
		s.USD += t.USD
	}
	return s
}

type gwState struct{ Name, State, Class string }

func (w *Web) overview(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	day := dayStart(time.Now())
	queue, _ := st.Payments(`WHERE status IN ('review','attention') ORDER BY review_at LIMIT 12`)
	recent, _ := st.Payments(`WHERE imported='' ORDER BY id DESC LIMIT 8`)
	var gws []gwState
	for _, m := range allMethods {
		g := gwState{methodName(m), "Off", "off"}
		if st.GetBool("m_" + m) {
			g.State, g.Class = "On", "ok"
			if !w.app.configured(m) {
				g.State, g.Class = "Needs setup", "warn"
			}
		}
		gws = append(gws, g)
	}
	rate, _ := w.app.rates.Toman(nil)
	ps, _ := st.Projects()
	t := now() + 1
	res, bals, err := w.app.Balances(nil, balPeek)
	if err != nil {
		log.Printf("balances: %v", err)
	}
	w.render(rw, r, "overview", "Overview", map[string]any{
		"Bal": bals, "BalSum": res, "Queue": w.rows(queue), "Recent": w.rows(recent), "Gateways": gws, "Rate": rate, "RateAt": st.GetInt("rate_last_at"), "RateMode": st.Get("rate_mode"),
		"Today": w.sum(day.Unix(), t), "Week": w.sum(day.AddDate(0, 0, -6).Unix(), t), "Month": w.sum(day.AddDate(0, 0, -29).Unix(), t),
		"Open": st.count(`SELECT COUNT(*) FROM payments WHERE status='pending'`), "FailedCb": st.count(`SELECT COUNT(*) FROM deliveries WHERE status='failed' OR (status='queued' AND attempts>3)`),
		"Chart": w.chart(day.AddDate(0, 0, -29), 30), "NoProjects": len(ps) == 0, "NoBot": st.Get("bot_token") == "" || w.app.adminID() == 0,
	})
}

// ---------- the one chart: money per day, stacked by method ----------

type seg struct {
	Method     string
	X, Y, W, H float64
	Path       template.HTMLAttr
	USD        int64
}
type column struct {
	Day   string
	Label string
	X, W  float64
	Segs  []seg
	USD   int64
	Count int64
}
type tick struct {
	Y     float64
	Label string
}
type chart struct {
	Cols    []column
	Ticks   []tick
	Methods []string
	Any     bool
}

func niceMax(v float64) float64 {
	step := 1.0
	for {
		for _, m := range []float64{1, 2, 4, 5, 10} {
			if step*m >= v {
				return step * m
			}
		}
		step *= 10
	}
}

func (w *Web) chart(from time.Time, days int) chart {
	const W, H, L, B, T = 960.0, 220.0, 52.0, 24.0, 8.0
	var c chart
	vals := make([]map[string]int64, days)
	counts := make([]int64, days)
	top := int64(0)
	used := map[string]bool{}
	for i := range vals {
		vals[i] = map[string]int64{}
		d := from.AddDate(0, 0, i)
		day := int64(0)
		for _, t := range w.app.Totals(d.Unix(), d.AddDate(0, 0, 1).Unix()) {
			vals[i][t.Method] += t.USD
			counts[i] += t.Count
			day += t.USD
			used[t.Method] = true
		}
		top = max(top, day)
	}
	for _, m := range append(append([]string{}, allMethods...), "legacy") {
		if used[m] {
			c.Methods = append(c.Methods, m)
		}
	}
	c.Any = top > 0
	mx := niceMax(max(float64(top)/100, 1))
	plot := H - B - T
	for i := 0; i <= 4; i++ {
		v := mx * float64(i) / 4
		c.Ticks = append(c.Ticks, tick{T + plot - plot*float64(i)/4, "$" + strings.TrimSuffix(strconv.FormatFloat(v, 'f', -1, 64), ".0")})
	}
	band := (W - L) / float64(days)
	bw := min(24, band*0.62)
	for i := range vals {
		d := from.AddDate(0, 0, i)
		col := column{Day: d.Format("Mon 2 Jan"), X: L + band*float64(i), W: band, Count: counts[i]}
		if (days-1-i)%7 == 0 {
			col.Label = d.Format("2 Jan")
		}
		y := T + plot
		var last int
		for _, m := range c.Methods {
			if v := vals[i][m]; v > 0 {
				col.USD += v
				h := plot * float64(v) / 100 / mx
				y -= h
				vis := max(h-2, 1) // the 2px gap between touching segments
				col.Segs = append(col.Segs, seg{Method: m, X: col.X + (band-bw)/2, Y: y, W: bw, H: vis, USD: v})
				last = len(col.Segs)
			}
		}
		if last > 0 { // only the top end is rounded
			s := &col.Segs[last-1]
			rr := min(4, s.H, s.W/2)
			s.Path = template.HTMLAttr(fmt.Sprintf(`d="M%.1f %.1fV%.1fQ%.1f %.1f %.1f %.1fH%.1fQ%.1f %.1f %.1f %.1fV%.1fZ"`, s.X, s.Y+s.H, s.Y+rr, s.X, s.Y, s.X+rr, s.Y, s.X+s.W-rr, s.X+s.W, s.Y, s.X+s.W, s.Y+rr, s.Y+s.H))
		}
		c.Cols = append(c.Cols, col)
	}
	return c
}

// ---------- payments ----------

func (w *Web) payments(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	where, args := `WHERE 1=1`, []any{}
	add := func(s string, v ...any) { where += " AND " + s; args = append(args, v...) }
	if v := q.Get("status"); v == "waiting" {
		add(`status IN ('review','attention')`)
	} else if v != "" {
		add(`status=?`, v)
	}
	if v := q.Get("method"); v != "" {
		add(`method=?`, v)
	}
	if v, _ := strconv.ParseInt(q.Get("project"), 10, 64); v > 0 {
		add(`project_id=?`, v)
	}
	if v, _ := strconv.ParseInt(q.Get("card"), 10, 64); v > 0 {
		add(`card_id=?`, v)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		like := "%" + v + "%"
		add(`(pid LIKE ? OR ref=? OR cust_id=? OR CAST(cust_tg AS TEXT)=? OR cust_name LIKE ? OR gw_id LIKE ? OR gw_info LIKE ? OR descr LIKE ?)`, like, v, v, v, like, like, like, like)
	}
	if t, err := time.ParseInLocation("2006-01-02", q.Get("from"), zone()); err == nil {
		add(`created_at>=?`, t.Unix())
	}
	if t, err := time.ParseInLocation("2006-01-02", q.Get("to"), zone()); err == nil {
		add(`created_at<?`, t.AddDate(0, 0, 1).Unix())
	}
	total := w.app.store.count(`SELECT COUNT(*) FROM payments `+where, args...)
	if q.Get("csv") != "" {
		list, _ := w.app.store.Payments(where+` ORDER BY created_at DESC, id DESC LIMIT 100000`, args...)
		rw.Header().Set("Content-Type", "text/csv; charset=utf-8")
		rw.Header().Set("Content-Disposition", `attachment; filename="payments.csv"`)
		c := csv.NewWriter(rw)
		_ = c.Write([]string{"id", "project", "order_id", "status", "method", "price", "currency", "pay_amount", "pay_currency", "received", "usd", "customer", "telegram_id", "created", "paid", "test"})
		safe := func(s string) string { // a spreadsheet must not run a customer's name as a formula
			if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
				return "'" + s
			}
			return s
		}
		for _, p := range w.rows(list) {
			_ = c.Write([]string{p.PID, safe(p.Project), safe(p.Ref), p.Status, p.Method, decStr(p.Amount, p.Currency), p.Currency, decStr(p.PayAmount, p.PayCurrency), p.PayCurrency,
				decStr(p.Received, p.PayCurrency), decStr(p.USD, USD), safe(p.CustName), itoa(p.CustTG), fmtTime(p.CreatedAt), fmtTime(p.PaidAt), strconv.FormatBool(p.Test)})
		}
		c.Flush()
		return
	}
	pg, _ := strconv.ParseInt(q.Get("page"), 10, 64)
	pg = max(pg, 1)
	const per = 50
	list, err := w.app.store.Payments(where+fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`, per, (pg-1)*per), args...)
	if err != nil {
		log.Printf("payments: %v", err)
	}
	link := func(n int64) string { q.Set("page", itoa(n)); return "/payments?" + q.Encode() }
	prev, next := "", ""
	if pg > 1 {
		prev = link(pg - 1)
	}
	if pg*per < total {
		next = link(pg + 1)
	}
	q.Del("page")
	q.Set("csv", "1")
	csvLink := "/payments?" + q.Encode()
	f := map[string]string{}
	for _, k := range []string{"status", "method", "project", "q", "from", "to"} {
		f[k] = r.URL.Query().Get(k)
	}
	ps, _ := w.app.store.Projects()
	w.render(rw, r, "payments", "Payments", map[string]any{"List": w.rows(list), "Total": total, "Prev": prev, "Next": next, "CSV": csvLink, "F": f, "Projects": ps, "Methods": allMethods})
}

func (w *Web) payment(rw http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	a := w.app
	p, err := a.store.Payment(id)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	self := "/payment?id=" + itoa(id)
	if r.Method == http.MethodPost {
		const actor = "Admin in panel"
		ok := ""
		switch r.FormValue("do") {
		case "approve":
			ok, err = "Payment approved", a.Approve(id, fInt(r, "card"), actor)
		case "amount":
			var n int64
			if n, err = parseDec(r.FormValue("amount"), p.PayCurrency); err == nil {
				ok, err = "Amount recorded", a.ReviewAmount(id, n, actor)
			}
		case "reject":
			ok, err = "Payment rejected", a.Reject(id, cut(fStr(r, "reason"), 300), actor)
		case "rest":
			ok, err = "The project now asks for the rest", a.AskRest(id, actor)
		case "cancel":
			ok, err = "Payment cancelled", a.Cancel(id, actor)
		case "check":
			ok, err = "Checked at the gateway", a.checkGateway(p)
		case "refund":
			var n int64
			if n, err = parseDec(r.FormValue("amount"), p.PayCurrency); err == nil {
				ok, err = "Refund recorded", a.Refund(id, n, cut(fStr(r, "note"), 300), actor)
			}
		case "resend":
			event := map[string]string{"attention": "payment.attention", "pending": "payment.partial"}[p.Status]
			if event == "" {
				event = "payment." + p.Status
			}
			if a.projectOf(p).CallbackURL == "" {
				err = fmt.Errorf("this project has no callback address")
			} else if p.Status == "pending" && p.Part == 1 {
				err = fmt.Errorf("nothing has happened to this payment yet")
			} else {
				a.queueCallback(p, event)
				ok = "Callback queued"
			}
		default:
			err = fmt.Errorf("unknown action")
		}
		w.back(rw, r, self, ok, err)
		return
	}
	cards, _ := a.store.Cards(false)
	var card *Card
	if p.CardID > 0 {
		card, _ = a.store.Card(p.CardID)
	}
	type refund struct {
		Amount, At int64
		Note       string
	}
	var refunds []refund
	if rs, err := a.store.rd.Query(`SELECT amount,note,created_at FROM refunds WHERE payment_id=? ORDER BY id`, id); err == nil {
		for rs.Next() {
			var x refund
			if rs.Scan(&x.Amount, &x.Note, &x.At) == nil {
				refunds = append(refunds, x)
			}
		}
		rs.Close()
	}
	left := p.Received - a.refunded(id)
	info := p.Info()
	keys := []string{}
	for k := range info {
		if k != "type" && k != "receipt_required" && fmt.Sprint(info[k]) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	type kv struct{ K, V string }
	var kvs []kv
	for _, k := range keys {
		label := strings.ReplaceAll(k, "_", " ")
		kvs = append(kvs, kv{strings.ToUpper(label[:1]) + label[1:], fmt.Sprint(info[k])})
	}
	open := has([]string{"pending", "review", "attention"}, p.Status)
	settled := !open && p.Received > 0
	w.render(rw, r, "payment", "Payment", map[string]any{"P": row{p, a.projectOf(p).Name}, "Card": card, "Cards": cards, "Info": kvs, "Refunds": refunds, "Left": left,
		"Events": a.store.Events(`WHERE payment_id=? ORDER BY id`, id), "Deliveries": a.store.Deliveries(`WHERE payment_id=? ORDER BY id DESC`, id),
		"CanApprove": !has([]string{"paid", "refunded"}, p.Status) && p.Imported == "", "CanReject": open, "CanAmount": p.Method == "card" && has([]string{"pending", "review", "expired"}, p.Status),
		"CanRest": p.Status == "attention" && p.Issue == "underpaid" && p.Due() > 0, "CanRefund": settled && left > 0, "CanCancel": p.Status == "pending" && p.Received == 0,
		"CanCheck": strings.HasPrefix(p.GwID, "atlas:") || strings.HasPrefix(p.GwID, "crypto:"), "IsPDF": p.ReceiptType == "application/pdf"})
}

func (w *Web) receipt(rw http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	p, err := w.app.store.Payment(id)
	if err != nil || p.Receipt == "" {
		http.NotFound(rw, r)
		return
	}
	b, err := os.ReadFile(filepath.Join(w.app.dir, filepath.Base(p.Receipt)))
	if err != nil {
		http.Error(rw, "The receipt file is no longer stored", http.StatusNotFound)
		return
	}
	rw.Header().Set("Content-Type", p.ReceiptType)
	_, _ = rw.Write(b)
}
