package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ---------- projects ----------

func checkCallback(u string) error {
	if u == "" {
		return nil
	}
	x, err := url.Parse(u)
	if err != nil || (x.Scheme != "https" && x.Scheme != "http") || x.Host == "" || x.User != nil {
		return errors.New("the callback address must look like https://example.com/payments/callback")
	}
	return nil
}

func (w *Web) projects(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	if r.Method == http.MethodPost {
		name := cut(fStr(r, "name"), 60)
		cb := fStr(r, "callback_url")
		err := checkCallback(cb)
		if name == "" {
			err = errors.New("give the project a name")
		}
		if err != nil {
			w.back(rw, r, "/projects", "", err)
			return
		}
		tok, hash, hint := newToken()
		p := &Project{Name: name, Enabled: true, TestMode: r.FormValue("test_mode") != "", TokenHash: hash, TokenHint: hint, HookSecret: "whs_" + randHex(24), CallbackURL: cb}
		if err := st.AddProject(p); err != nil {
			w.back(rw, r, "/projects", "", err)
			return
		}
		st.AddEvent(0, p.ID, "project", "Project created: "+name, "Panel")
		w.showToken(rw, r, p.ID, tok, "Project created")
		return
	}
	type item struct {
		*Project
		Month sum
		Last  int64
	}
	ps, _ := st.Projects()
	from := dayStart(time.Now()).AddDate(0, 0, -29).Unix()
	var list []item
	for _, p := range ps {
		it := item{Project: p, Last: st.count(`SELECT COALESCE(MAX(created_at),0) FROM payments WHERE project_id=?`, p.ID)}
		it.Month.Count = st.count(`SELECT COUNT(*) FROM payments WHERE project_id=? AND paid_at>=? AND status IN ('paid','refunded')`, p.ID, from)
		it.Month.USD = st.count(`SELECT COALESCE(SUM(usd),0) FROM payments WHERE project_id=? AND paid_at>=? AND status IN ('paid','refunded')`, p.ID, from)
		list = append(list, it)
	}
	w.render(rw, r, "projects", "Projects", map[string]any{"List": list})
}

func (w *Web) showToken(rw http.ResponseWriter, r *http.Request, id int64, tok, msg string) {
	n := randHex(8)
	w.once.Store(n, tok)
	time.AfterFunc(5*time.Minute, func() { w.once.Delete(n) })
	w.back(rw, r, fmt.Sprintf("/project?id=%d&new=%s", id, n), msg, nil)
}

func (w *Web) project(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	p, err := st.Project(id)
	if err != nil {
		http.NotFound(rw, r)
		return
	}
	self := "/project?id=" + itoa(id)
	if r.Method == http.MethodPost {
		ok := "Saved"
		switch r.FormValue("do") {
		case "general":
			np := *p
			np.Name, np.CallbackURL = cut(fStr(r, "name"), 60), fStr(r, "callback_url")
			np.Enabled, np.TestMode, np.CbProxy, np.Notify = r.FormValue("enabled") != "", r.FormValue("test_mode") != "", r.FormValue("cb_proxy") != "", r.FormValue("notify") != ""
			np.Balances = r.FormValue("balances") != ""
			np.ExpireMin, np.Tolerance = fInt(r, "expire_min"), fFloat(r, "tolerance")
			np.RateFixed, np.RateMargin = fInt(r, "rate_fixed"), fFloat(r, "rate_margin")
			np.AllowIPs, np.Note = fStr(r, "allow_ips"), cut(fStr(r, "note"), 500)
			switch {
			case np.Name == "":
				err = errors.New("give the project a name")
			case np.ExpireMin < 5 || np.ExpireMin > 10080:
				err = errors.New("the time to pay must be between 5 and 10080 minutes")
			case np.Tolerance < 0 || np.Tolerance > 20:
				err = errors.New("the accepted difference must be between 0 and 20%")
			case np.RateFixed != 0 && (np.RateFixed < 10000 || np.RateFixed > 100000000):
				err = errors.New("the fixed dollar rate must be in Toman, for example 295000")
			case np.RateMargin < -50 || np.RateMargin > 100:
				err = errors.New("the rate margin must be between -50 and 100%")
			default:
				err = checkCallback(np.CallbackURL)
			}
			for _, x := range strings.FieldsFunc(np.AllowIPs, func(c rune) bool { return strings.ContainsRune(", \r\n", c) }) {
				_, e1 := netip.ParseAddr(x)
				_, e2 := netip.ParsePrefix(x)
				if e1 != nil && e2 != nil && err == nil {
					err = fmt.Errorf("%q is not an IP address", x)
				}
			}
			if err == nil {
				err = st.SaveProject(&np)
			}
		case "methods":
			for _, m := range allMethods {
				cur := payCurrency(m)
				pm := ProjMethod{Method: m, Enabled: r.FormValue("on_"+m) != "", FeePct: fFloat(r, "fee_"+m)}
				if pm.FeePct < 0 || pm.FeePct > 50 {
					err = errors.New("fees must be between 0 and 50%")
				}
				for k, dst := range map[string]*int64{"min_": &pm.Min, "max_": &pm.Max} {
					if v := fStr(r, k+m); v != "" {
						n, e := parseDec(v, cur)
						if e != nil && err == nil {
							err = fmt.Errorf("%s limit: %w", methodName(m), e)
						}
						*dst = n
					}
				}
				if pm.Max > 0 && pm.Max < pm.Min && err == nil {
					err = fmt.Errorf("%s: the highest amount is below the lowest", methodName(m))
				}
				if err == nil {
					err = st.SaveProjMethod(id, pm)
				}
			}
		case "cards":
			_ = r.ParseForm()
			_, err = st.db.Exec(`DELETE FROM project_cards WHERE project_id=?`, id)
			if r.FormValue("which") == "some" {
				if len(r.Form["card"]) == 0 {
					err = errors.New("choose at least one card, or use all cards")
				}
				for _, c := range r.Form["card"] {
					if n, _ := strconv.ParseInt(c, 10, 64); n > 0 && err == nil {
						_, err = st.db.Exec(`INSERT OR IGNORE INTO project_cards(project_id,card_id) VALUES(?,?)`, id, n)
					}
				}
			}
		case "token":
			tok, hash, hint := newToken()
			if _, err = st.db.Exec(`UPDATE projects SET token_hash=?, token_hint=? WHERE id=?`, hash, hint, id); err == nil {
				st.AddEvent(0, id, "project", p.Name+": new API token, the old one stopped working", "Panel")
				w.showToken(rw, r, id, tok, "New token created, the old one no longer works")
				return
			}
		case "secret":
			_, err = st.db.Exec(`UPDATE projects SET hook_secret=? WHERE id=?`, "whs_"+randHex(24), id)
			ok = "New signing secret created"
		case "ping":
			if p.CallbackURL == "" {
				err = errors.New("this project has no callback address")
				break
			}
			d := &Delivery{URL: p.CallbackURL, Event: "ping", ProjectID: id, Body: fmt.Sprintf(`{"id":"evt_%s","event":"ping","created_at":%d}`, randHex(10), now())}
			var code int
			code, err = w.app.post(p, d)
			ok = fmt.Sprintf("The project answered HTTP %d", code)
		case "delete":
			if n := st.count(`SELECT COUNT(*) FROM payments WHERE project_id=?`, id); n > 0 {
				err = fmt.Errorf("this project has %d payments, so it can only be switched off", n)
			} else if _, err = st.db.Exec(`DELETE FROM projects WHERE id=?`, id); err == nil {
				_, _ = st.db.Exec(`DELETE FROM project_methods WHERE project_id=?`, id)
				_, _ = st.db.Exec(`DELETE FROM project_cards WHERE project_id=?`, id)
				st.AddEvent(0, 0, "project", "Project deleted: "+p.Name, "Panel")
				w.back(rw, r, "/projects", "Project deleted", nil)
				return
			}
		default:
			err = errors.New("unknown action")
		}
		if err == nil && r.FormValue("do") != "ping" {
			st.AddEvent(0, id, "project", p.Name+": "+r.FormValue("do")+" changed", "Panel")
		}
		w.back(rw, r, self, ok, err)
		return
	}
	tok := ""
	if v, ok := w.once.LoadAndDelete(r.URL.Query().Get("new")); ok {
		tok = v.(string)
	}
	type pmRow struct {
		ProjMethod
		Cur    string
		Global bool
	}
	var pms []pmRow
	all := st.ProjMethods(id)
	for _, m := range allMethods {
		pms = append(pms, pmRow{all[m], payCurrency(m), st.GetBool("m_"+m) && w.app.configured(m)})
	}
	cards, _ := st.Cards(false)
	w.render(rw, r, "project", p.Name, map[string]any{"P": p, "Token": tok, "Methods": pms, "Cards": cards, "Mine": st.ProjCards(id), "Base": st.Get("public_url"),
		"Payments": st.count(`SELECT COUNT(*) FROM payments WHERE project_id=?`, id)})
}

// ---------- cards ----------

func (w *Web) cards(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	if r.Method == http.MethodPost {
		id := fInt(r, "id")
		var err error
		ok := "Card saved"
		switch r.FormValue("do") {
		case "save":
			c := Card{Number: cleanCard(r.FormValue("number")), Holder: cut(fStr(r, "holder"), 80), Bank: cut(fStr(r, "bank"), 60), DailyLimit: fInt(r, "daily_limit")}
			switch {
			case !luhn(c.Number):
				err = errors.New("that card number is not valid, check its 16 digits")
			case c.Holder == "":
				err = errors.New("enter the name on the card")
			case c.DailyLimit < 0:
				err = errors.New("the daily limit cannot be negative")
			case id > 0:
				_, err = st.db.Exec(`UPDATE cards SET number=?,holder=?,bank=?,daily_limit=?,enabled=? WHERE id=?`, c.Number, c.Holder, c.Bank, c.DailyLimit, r.FormValue("enabled") != "", id)
			default:
				_, err = st.db.Exec(`INSERT INTO cards(number,holder,bank,daily_limit) VALUES(?,?,?,?)`, c.Number, c.Holder, c.Bank, c.DailyLimit)
			}
			if err == nil {
				st.AddEvent(0, 0, "card", "Card •••• "+last4(c.Number)+" saved", "Panel")
			}
		case "delete":
			_, err = st.db.Exec(`UPDATE cards SET deleted=1, enabled=0 WHERE id=?`, id)
			_, _ = st.db.Exec(`DELETE FROM project_cards WHERE card_id=?`, id)
			st.AddEvent(0, 0, "card", "Card #"+itoa(id)+" removed", "Panel")
			ok = "Card removed. Its old payments stay in the reports."
		case "move":
			var n int64
			if n, err = parseDec(fStr(r, "amount"), IRT); err == nil {
				err = w.app.MoveCard(id, r.FormValue("kind"), n, cut(fStr(r, "note"), 200), "Panel")
			}
			ok = "Card balance updated"
		case "mode":
			if v := r.FormValue("card_mode"); v == "random" || v == "rotate" || v == "first" {
				err = st.Set("card_mode", v)
			}
			ok = "Saved"
		}
		w.back(rw, r, "/cards", ok, err)
		return
	}
	cards, _ := st.Cards(false)
	type item struct {
		*Card
		Month int64
		Money CardMoney
		Moves []CardMove
	}
	from := dayStart(time.Now()).AddDate(0, 0, -29).Unix()
	var list []item
	for _, c := range cards {
		mo, err := cardMoney(st.db, c.ID)
		if err != nil {
			http.Error(rw, "database", 500)
			return
		}
		list = append(list, item{c, st.count(`SELECT COALESCE(SUM(received),0) FROM payments WHERE card_id=? AND test=0 AND paid_at>=? AND status IN ('paid','refunded')`, c.ID, from), mo, st.CardMoves(c.ID, 8)})
	}
	w.render(rw, r, "cards", "Cards", map[string]any{"List": list, "Mode": st.Get("card_mode")})
}

// ---------- methods and rates ----------

func (w *Web) saveKeys(r *http.Request, plain, secret, flags []string) error {
	st := w.app.store
	for _, k := range plain {
		if err := st.Set(k, fStr(r, k)); err != nil {
			return err
		}
	}
	for _, k := range secret { // an empty secret field means "keep what is saved"
		if v := fStr(r, k); v != "" {
			if err := st.Set(k, v); err != nil {
				return err
			}
		}
	}
	for _, k := range flags {
		if err := st.Set(k, fOn(r, k)); err != nil {
			return err
		}
	}
	return nil
}

func (w *Web) methods(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	if r.Method == http.MethodPost {
		var err error
		ok := "Saved"
		do := r.FormValue("do")
		switch do {
		case "atlas":
			_ = r.ParseForm()
			r.Form.Set("atlas_min", itoa(max(0, fInt(r, "atlas_min"))))
			r.Form.Set("atlas_max", itoa(max(0, fInt(r, "atlas_max"))))
			err = w.saveKeys(r, []string{"atlas_min", "atlas_max"}, []string{"atlas_key"}, []string{"m_atlas", "atlas_proxy"})
		case "card":
			err = w.saveKeys(r, nil, nil, []string{"m_card"})
		case "crypto":
			_ = r.ParseForm()
			r.Form.Set("crypto_chains", strings.Join(r.Form["chain"], ","))
			err = w.saveKeys(r, []string{"crypto_url", "crypto_chains"}, []string{"crypto_key", "crypto_secret"}, []string{"m_crypto"})
		case "tronado":
			err = w.saveKeys(r, []string{"tronado_base", "tronado_wage"}, []string{"tronado_key", "tronado_ipn_key", "tronado_wallet"}, []string{"m_tronado", "tronado_proxy"})
		case "proxy":
			p := normalizeProxy(fStr(r, "pay_proxy"))
			if r.FormValue("clear") != "" {
				err = st.Set("pay_proxy", "")
			} else if p != "" {
				if err = checkProxy(p); err == nil {
					err = st.Set("pay_proxy", p)
				}
			}
		case "rate":
			mode, man := r.FormValue("rate_mode"), fInt(r, "rate_manual")
			if man != 0 && (man < 10000 || man > 100000000) || (mode == "manual" && man == 0) {
				err = errors.New("enter the rate in Toman per dollar, for example 295000")
			} else if mode == "auto" || mode == "manual" {
				_ = st.Set("rate_manual", itoa(man))
				_ = st.Set("rate_round", itoa(max(1, fInt(r, "rate_round"))))
				err = st.Set("rate_mode", mode)
			}
		case "refresh":
			if err = w.app.rates.Refresh(); err == nil {
				ok = "Rate updated"
				_ = w.app.rates.RefreshFX()
			}
		case "test":
			ok, err = w.app.testMethod(r.FormValue("method"))
		default:
			err = errors.New("unknown action")
		}
		if err == nil && do != "test" && do != "refresh" {
			st.AddEvent(0, 0, "settings", "Methods: "+do+" changed", "Panel")
		}
		w.back(rw, r, "/methods", ok, err)
		return
	}
	s := map[string]string{}
	set := map[string]bool{}
	for k := range settingDefaults {
		if strings.Contains(k, "key") || strings.Contains(k, "secret") || strings.Contains(k, "wallet") || strings.Contains(k, "proxy") && !strings.HasPrefix(k, "atlas") && !strings.HasPrefix(k, "tronado") {
			set[k] = st.Get(k) != ""
			continue
		}
		s[k] = st.Get(k)
	}
	src, rerr := w.app.rates.Info()
	rate, _ := w.app.rates.Toman(nil)
	chains := map[string]bool{}
	for _, c := range w.app.cryptoChains() {
		chains[c] = true
	}
	cards, _ := st.Cards(true)
	w.render(rw, r, "methods", "Methods and rates", map[string]any{"S": s, "Set": set, "Src": src, "RateErr": rerr, "Rate": rate, "RateAt": st.GetInt("rate_last_at"), "Live": st.GetInt("rate_last"),
		"Chains": chains, "AllChains": []string{"tron", "ton", "bsc"}, "CardCount": len(cards), "FXAt": st.GetInt("fx_at")})
}

// ---------- reports ----------

func (w *Web) reports(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	today := dayStart(time.Now())
	from, to := today.AddDate(0, 0, -29), today
	if t, err := time.ParseInLocation("2006-01-02", q.Get("from"), zone()); err == nil {
		from = t
	}
	if t, err := time.ParseInLocation("2006-01-02", q.Get("to"), zone()); err == nil {
		to = t
	}
	if to.Before(from) {
		from, to = to, from
	}
	end := to.AddDate(0, 0, 1)
	list := w.app.Totals(from.Unix(), end.Unix())
	var all sum
	for _, t := range list {
		all.Count += t.Count
		all.USD += t.USD
	}
	type cardRow struct {
		Card
		Count int64
		Sum   int64
	}
	var cards []cardRow
	if rs, err := w.app.store.rd.Query(`SELECT c.number,c.holder,c.bank,COUNT(*),SUM(p.received) FROM payments p JOIN cards c ON c.id=p.card_id
		WHERE p.test=0 AND p.paid_at>=? AND p.paid_at<? AND p.status IN ('paid','refunded') GROUP BY c.id ORDER BY 5 DESC`, from.Unix(), end.Unix()); err == nil {
		for rs.Next() {
			var c cardRow
			if rs.Scan(&c.Number, &c.Holder, &c.Bank, &c.Count, &c.Sum) == nil {
				cards = append(cards, c)
			}
		}
		rs.Close()
	}
	st := w.app.store
	days := int(end.Sub(from).Hours()/24 + 0.5)
	var ch chart
	if days <= 62 {
		ch = w.chart(from, days)
	}
	type outcome struct {
		Status string
		N      int64
	}
	var outs []outcome
	if rs, err := st.rd.Query(`SELECT status,COUNT(*) FROM payments WHERE test=0 AND created_at>=? AND created_at<? GROUP BY status ORDER BY 2 DESC`, from.Unix(), end.Unix()); err == nil {
		for rs.Next() {
			var o outcome
			if rs.Scan(&o.Status, &o.N) == nil {
				outs = append(outs, o)
			}
		}
		rs.Close()
	}
	w.render(rw, r, "reports", "Reports", map[string]any{"From": from.Format("2006-01-02"), "To": to.Format("2006-01-02"), "List": list, "All": all, "Cards": cards, "Chart": ch, "Outcomes": outs,
		"RefundN":   st.count(`SELECT COUNT(*) FROM refunds r JOIN payments p ON p.id=r.payment_id WHERE p.test=0 AND r.created_at>=? AND r.created_at<?`, from.Unix(), end.Unix()),
		"RefundUSD": st.count(`SELECT COALESCE(SUM(r.usd),0) FROM refunds r JOIN payments p ON p.id=r.payment_id WHERE p.test=0 AND r.created_at>=? AND r.created_at<?`, from.Unix(), end.Unix())})
}

// ---------- callbacks, log ----------

func (w *Web) callbacks(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	if r.Method == http.MethodPost {
		_, err := st.db.Exec(`UPDATE deliveries SET status='queued', next_at=0, attempts=0 WHERE id=? AND status<>'ok'`, fInt(r, "id"))
		wake(w.app.wakeD)
		w.back(rw, r, "/callbacks", "Sending it again now", err)
		return
	}
	where := `WHERE 1=1`
	if r.URL.Query().Get("only") == "problems" {
		where = `WHERE status='failed' OR (status='queued' AND attempts>0)`
	}
	type item struct {
		*Delivery
		Project string
	}
	names := w.projNames()
	var list []item
	for _, d := range st.Deliveries(where + ` ORDER BY id DESC LIMIT 100`) {
		list = append(list, item{d, names[d.ProjectID]})
	}
	w.render(rw, r, "callbacks", "Callbacks", map[string]any{"List": list, "Only": r.URL.Query().Get("only")})
}

func (w *Web) logPage(rw http.ResponseWriter, r *http.Request) {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	if before <= 0 {
		before = 1 << 60
	}
	list := w.app.store.Events(`WHERE id<? ORDER BY id DESC LIMIT 100`, before)
	next := int64(0)
	if len(list) == 100 {
		next = list[99].ID
	}
	w.render(rw, r, "log", "Activity log", map[string]any{"List": list, "Next": next, "Names": w.projNames()})
}

// ---------- settings ----------

func (w *Web) settings(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	if r.Method == http.MethodPost {
		var err error
		ok := "Saved"
		do := r.FormValue("do")
		switch do {
		case "bot":
			p := normalizeProxy(fStr(r, "tg_proxy"))
			chat := fInt(r, "admin_chat_id")
			if err = checkProxy(p); err != nil {
				break
			}
			if chat <= 0 {
				err = errors.New("the admin's Telegram ID must be a number")
				break
			}
			if p != "" {
				_ = st.Set("tg_proxy", p)
			}
			if r.FormValue("clear_proxy") != "" {
				_ = st.Set("tg_proxy", "")
			}
			_ = st.Set("admin_chat_id", itoa(chat))
			if err = w.saveKeys(r, nil, []string{"bot_token"}, nil); err == nil {
				err = w.app.configureBot()
			}
		case "notify":
			h := fInt(r, "report_hour")
			m := fInt(r, "remind_min")
			if h < 0 || h > 23 || m < 0 || m > 1440 {
				err = errors.New("the hour must be 0 to 23 and the reminder 0 to 1440 minutes")
				break
			}
			_ = st.Set("report_hour", itoa(h))
			_ = st.Set("remind_min", itoa(m))
			err = w.saveKeys(r, nil, nil, []string{"ev_receipt", "ev_paid", "ev_problem", "ev_created", "ev_expired", "report_on"})
		case "testmsg":
			if !w.app.tg.On() || w.app.adminID() == 0 {
				err = errors.New("set the bot token and the admin's Telegram ID first")
			} else if _, err = w.app.tg.Send(w.app.adminID(), fmt.Sprintf(T("✅ %s can reach you here."), esc(look().Brand)), nil); err == nil {
				ok = "Test message sent"
			}
		case "report":
			w.app.toAdmin(0, "text", "", w.app.reportText(time.Now().Add(-24*time.Hour), time.Now()), nil)
			ok = "Report for the last 24 hours is on its way"
		case "address":
			u := strings.TrimRight(fStr(r, "public_url"), "/")
			if x, e := url.Parse(u); e != nil || x.Scheme != "https" || x.Host == "" {
				err = errors.New("the public address must start with https://")
			} else {
				err = st.Set("public_url", u)
			}
		case "login":
			user, n1, n2 := fStr(r, "user"), r.FormValue("new1"), r.FormValue("new2")
			switch {
			case !checkPass(st.Get("admin_pass"), r.FormValue("current")):
				err = errors.New("the current password is wrong")
			case user == "":
				err = errors.New("enter a username")
			case n1 != "" && (n1 != n2 || len(n1) < 8):
				err = errors.New("the new passwords must match and have at least 8 characters")
			default:
				_ = st.Set("admin_user", user)
				if n1 != "" {
					err = st.Set("admin_pass", hashPass(n1))
					ok = "Password changed, sign in again"
				}
			}
		default:
			err = errors.New("unknown action")
		}
		if err == nil && do != "testmsg" && do != "report" {
			st.AddEvent(0, 0, "settings", "Settings: "+do+" changed", "Panel")
		}
		w.back(rw, r, "/settings", ok, err)
		return
	}
	s := map[string]string{}
	for _, k := range []string{"admin_chat_id", "public_url", "ev_receipt", "ev_paid", "ev_problem", "ev_created", "ev_expired", "remind_min", "report_on", "report_hour", "admin_user", "bot_username"} {
		s[k] = st.Get(k)
	}
	w.render(rw, r, "settings", "Settings", map[string]any{"S": s, "HasToken": st.Get("bot_token") != "", "HasProxy": st.Get("tg_proxy") != "",
		"Queued": st.count(`SELECT COUNT(*) FROM outbox WHERE status='queued'`)})
}

func (w *Web) guide(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, "guide", "API guide", map[string]any{"Base": w.app.store.Get("public_url"), "Currencies": strings.Join(currencies(), ", "), "Hook": look().Hook})
}
