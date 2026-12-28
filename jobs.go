package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func every(ctx context.Context, d time.Duration, name string, f func()) {
	run := func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("job %s: panic: %v", name, r)
			}
		}()
		f()
	}
	run()
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

func (a *App) startJobs(ctx context.Context) {
	go every(ctx, 5*time.Minute, "rate", func() {
		if a.store.Get("rate_mode") == "manual" {
			return
		}
		if a.rates.Refresh() != nil && now()-a.store.GetInt("rate_last_at") > 6*3600 {
			a.problem("rate", 12*time.Hour, 0, "📉 <b>No live dollar rate for 6 hours</b>\nPrices in dollars now use the fallback rate from the panel.")
		}
	})
	go every(ctx, 6*time.Hour, "fx", func() {
		if err := a.rates.RefreshFX(); err != nil {
			log.Printf("world rates: %v", err)
		}
	})
	go every(ctx, 10*time.Minute, "balances", func() {
		a.live("atlas", balMaxAge)
		a.live("tronado", balMaxAge)
		a.refreshCrypto(true)
	})
	go every(ctx, pollEvery, "poll", a.pollGateways)
	go every(ctx, 30*time.Second, "expire", a.expireOld)
	go every(ctx, 30*time.Second, "remind", a.remind)
	go every(ctx, time.Minute, "report", func() { a.maybeReport(time.Now()) })
	go every(ctx, time.Hour, "clean", a.clean)
	go a.runCallbacks(ctx)
	go a.runOutbox(ctx)
}

var pollEvery = 15 * time.Second

// pollGateways asks about open payments, and more rarely about ones that ended
// in the last day: a customer may still pay after the deadline.
func (a *App) pollGateways() {
	list, err := a.store.Payments(`WHERE imported='' AND (gw_id LIKE 'atlas:%' OR gw_id LIKE 'crypto:%') AND
		((status='pending' AND gw_checked<?) OR (status IN ('expired','cancelled','rejected') AND received=0 AND created_at>? AND gw_checked<?)) ORDER BY gw_checked LIMIT 40`,
		now()-int64(pollEvery.Seconds())+1, now()-2*86400, now()-600)
	if err != nil {
		log.Printf("poll: %v", err)
		return
	}
	for _, p := range list {
		if err := a.checkGateway(p); err != nil {
			log.Printf("check %s: %v", p.PID, err)
			if p.Status == "pending" {
				a.problem("check"+p.Method, time.Hour, 0, "⚠️ <b>%s cannot be checked right now</b>\nOpen payments confirm once it answers again.\n<code>%s</code>", methodName(p.Method), esc(err.Error()))
			}
		}
	}
}

func (a *App) expireOld() {
	list, _ := a.store.Payments(`WHERE status='pending' AND expires_at>0 AND expires_at<? AND gw_state<>'seen' LIMIT 200`, now())
	for _, p := range list {
		if strings.HasPrefix(p.GwID, "atlas:") || strings.HasPrefix(p.GwID, "crypto:") {
			if err := a.checkGateway(p); err != nil && p.ExpiresAt > now()-3600 {
				continue // do not give up on a payment only because its gateway is silent
			}
		}
		if _, err := a.Expire(p.ID, "Not paid in time"); err != nil {
			log.Printf("expire %s: %v", p.PID, err)
		}
	}
}

func (a *App) remind() {
	m := a.store.GetInt("remind_min")
	if m <= 0 {
		return
	}
	list, _ := a.store.Payments(`WHERE status IN ('review','attention') AND reminded=0 AND review_at>0 AND review_at<? LIMIT 20`, now()-m*60)
	for _, p := range list {
		_ = a.store.Update(p.ID, map[string]any{"reminded": 1})
		a.toAdmin(p.ID, "text", "", a.card(p, fmt.Sprintf(T("⏰ <b>Still waiting for you</b> (%d min)"), (now()-p.ReviewAt)/60)), a.reviewKB(p))
	}
}

// maybeReport sends the daily summary once, at the chosen hour. The day
// runs from report hour to report hour.
func (a *App) maybeReport(t time.Time) {
	if !a.store.GetBool("report_on") {
		return
	}
	end := dayStart(t).Add(time.Duration(a.store.GetInt("report_hour")) * time.Hour)
	day := end.Format("2006-01-02")
	if t.Before(end) || t.Sub(end) > 3*time.Hour || a.store.Get("report_last") >= day {
		return
	}
	if a.store.Set("report_last", day) == nil {
		a.toAdmin(0, "text", "", a.reportText(end.AddDate(0, 0, -1), end), nil)
	}
}

func (a *App) reportText(from, to time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, T("📊 <b>Payments %s – %s</b>\n"), from.In(zone()).Format("2 Jan 15:04"), to.In(zone()).Format("2 Jan 15:04"))
	list := a.Totals(from.Unix(), to.Unix())
	last := ""
	var n, usd int64
	for _, t := range list {
		if t.Project != last {
			fmt.Fprintf(&b, "\n<b>%s</b>\n", esc(t.Project))
			last = t.Project
		}
		amt := fmtMoney(t.Toman, IRT)
		if t.Toman == 0 {
			amt = fmtMoney(t.Cents, USD)
		}
		fmt.Fprintf(&b, T("%s: %d paid, %s\n"), methodName(t.Method), t.Count, amt)
		n += t.Count
		usd += t.USD
	}
	if n == 0 {
		b.WriteString(T("\nNo payments arrived.\n"))
	} else {
		fmt.Fprintf(&b, T("\n<b>Total: %d payments, about %s</b>\n"), n, fmtMoney(usd, USD))
	}
	if r := a.store.count(`SELECT COUNT(*) FROM refunds WHERE created_at>=? AND created_at<?`, from.Unix(), to.Unix()); r > 0 {
		fmt.Fprintf(&b, T("Refunds recorded: %d\n"), r)
	}
	if w := a.store.count(`SELECT COUNT(*) FROM payments WHERE status IN ('review','attention')`); w > 0 {
		fmt.Fprintf(&b, T("⏳ Waiting for your decision: %d (/pending)\n"), w)
	}
	if f := a.store.count(`SELECT COUNT(*) FROM deliveries WHERE status='failed' AND created_at>=?`, from.Unix()); f > 0 {
		fmt.Fprintf(&b, T("⚠️ Callbacks that never arrived: %d\n"), f)
	}
	return b.String()
}

// clean drops old technical rows and receipts nobody needs any more.
func (a *App) clean() {
	_, _ = a.store.db.Exec(`DELETE FROM outbox WHERE created_at<?`, now()-60*86400)
	_, _ = a.store.db.Exec(`DELETE FROM deliveries WHERE status='ok' AND created_at<?`, now()-90*86400)
	old, _ := filepath.Glob(filepath.Join(a.dir, "pay_*"))
	for _, f := range old {
		if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) > time.Duration(look().KeepDays)*24*time.Hour {
			_ = os.Remove(f)
		}
	}
}

// ---------- callbacks to the projects ----------

// retry waits after attempt n; about three days in total.
var retryAfter = []int64{10, 30, 120, 600, 1800, 3600, 3 * 3600, 6 * 3600, 12 * 3600, 24 * 3600, 24 * 3600}

func (a *App) queueCallback(p *Payment, event string) {
	pr := a.projectOf(p)
	u := p.CallbackURL
	if u == "" {
		u = pr.CallbackURL
	}
	if u == "" || p.Imported != "" {
		return
	}
	body, _ := json.Marshal(map[string]any{"id": "evt_" + randHex(10), "event": event, "created_at": now(), "payment": a.payJSON(p, pr)})
	if _, err := a.store.db.Exec(`INSERT INTO deliveries(payment_id,project_id,event,url,body,next_at,created_at) VALUES(?,?,?,?,?,?,?)`,
		p.ID, p.ProjectID, event, u, string(body), now(), now()); err != nil {
		log.Printf("queue callback: %v", err)
		return
	}
	wake(a.wakeD)
}

func signCallback(secret, ts, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "." + body))
	return hex.EncodeToString(m.Sum(nil))
}

type Delivery struct {
	ID, PaymentID, ProjectID int64
	Event, URL, Body, Status string
	Attempts, NextAt, Code   int64
	Error                    string
	CreatedAt, DoneAt        int64
}

const delCols = `id,payment_id,project_id,event,url,body,status,attempts,next_at,code,error,created_at,done_at`

func (s *Store) Deliveries(where string, args ...any) []*Delivery {
	rows, err := s.db.Query(`SELECT `+delCols+` FROM deliveries `+where, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Delivery
	for rows.Next() {
		var d Delivery
		if rows.Scan(&d.ID, &d.PaymentID, &d.ProjectID, &d.Event, &d.URL, &d.Body, &d.Status, &d.Attempts, &d.NextAt, &d.Code, &d.Error, &d.CreatedAt, &d.DoneAt) == nil {
			out = append(out, &d)
		}
	}
	return out
}

func (a *App) runCallbacks(ctx context.Context) {
	for {
		// one slow project must not hold up the others
		done := make(chan struct{}, 20)
		list := a.store.Deliveries(`WHERE status='queued' AND next_at<=? ORDER BY next_at LIMIT 20`, now())
		for _, d := range list {
			go func() { a.deliver(d); done <- struct{}{} }()
		}
		for range list {
			<-done
		}
		if len(list) == 20 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-a.wakeD:
		case <-time.After(3 * time.Second):
		}
	}
}

func (a *App) deliver(d *Delivery) {
	pr, err := a.store.Project(d.ProjectID)
	if err != nil {
		_, _ = a.store.db.Exec(`UPDATE deliveries SET status='failed', error='project deleted' WHERE id=?`, d.ID)
		return
	}
	code, err := a.post(pr, d)
	d.Attempts++
	if err == nil {
		_, _ = a.store.db.Exec(`UPDATE deliveries SET status='ok', attempts=?, code=?, error='', done_at=? WHERE id=?`, d.Attempts, code, now(), d.ID)
		return
	}
	status, next := "queued", int64(0)
	if int(d.Attempts) > len(retryAfter) {
		status = "failed"
	} else {
		next = now() + retryAfter[d.Attempts-1]
	}
	_, _ = a.store.db.Exec(`UPDATE deliveries SET status=?, attempts=?, code=?, error=?, next_at=? WHERE id=?`, status, d.Attempts, code, err.Error(), next, d.ID)
	if d.Attempts == 4 || status == "failed" {
		word := "keeps failing, still retrying"
		if status == "failed" {
			word = "gave up"
		}
		a.problem(fmt.Sprintf("cb%d%s", pr.ID, status), time.Hour, 0, "🔌 <b>%s does not answer its callback</b> (%s)\n%s\n<code>%s</code>", esc(pr.Name), word, esc(d.Event), esc(err.Error()))
	}
}

func (a *App) post(pr *Project, d *Delivery) (int, error) {
	proxy := ""
	if pr.CbProxy {
		proxy = a.store.Get("pay_proxy")
	}
	hc, err := proxyClient(proxy, 15*time.Second)
	if err != nil {
		return 0, err
	}
	defer hc.CloseIdleConnections()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequest("POST", d.URL, bytes.NewReader([]byte(d.Body)))
	if err != nil {
		return 0, err
	}
	ts := itoa(now())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ArmPay/1")
	req.Header.Set(look().Hook+"-Event", d.Event)
	req.Header.Set(look().Hook+"-Delivery", itoa(d.ID))
	req.Header.Set(look().Hook+"-Timestamp", ts)
	req.Header.Set(look().Hook+"-Signature", signCallback(pr.HookSecret, ts, d.Body))
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("answered HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}
