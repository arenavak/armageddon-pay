package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (a *App) adminID() int64 { return a.store.GetInt("admin_chat_id") }

// configureBot applies the token and proxy from the settings.
func (a *App) configureBot() error {
	return a.tg.Configure(a.store.Get("bot_token"), normalizeProxy(a.store.Get("tg_proxy")))
}

// ---------- messages ----------

func (a *App) customer(p *Payment) string {
	s := esc(p.CustName)
	if p.CustTG > 0 {
		if s == "" {
			s = "Telegram user"
		}
		s = fmt.Sprintf(`<a href="tg://user?id=%d">%s</a> <code>%d</code>`, p.CustTG, s, p.CustTG)
	} else if p.CustID != "" {
		s = strings.TrimSpace(s + " <code>" + esc(p.CustID) + "</code>")
	}
	return s
}

// card is the common body of every message about one payment.
func (a *App) card(p *Payment, title string) string {
	var b strings.Builder
	if p.Test {
		b.WriteString(T("🧪 <b>TEST, no real money</b>\n"))
	}
	fmt.Fprintf(&b, "%s\n<b>%s</b>", title, esc(a.projectOf(p).Name))
	if p.Ref != "" {
		fmt.Fprintf(&b, T(" order <code>%s</code>"), esc(p.Ref))
	}
	fmt.Fprintf(&b, "\n💵 <b>%s</b> by %s", fmtMoney(p.PayAmount, p.PayCurrency), methodName(p.Method))
	if p.Currency != p.PayCurrency {
		fmt.Fprintf(&b, T(" (price %s)"), fmtMoney(p.Amount, p.Currency))
	}
	if p.Received > 0 && p.Received != p.PayAmount {
		fmt.Fprintf(&b, T("\n📥 Received so far: <b>%s</b>"), fmtMoney(p.Received, p.PayCurrency))
	}
	if p.Method == "card" {
		if n := p.InfoStr("card_number"); n != "" {
			fmt.Fprintf(&b, "\n💳 %s (%s)", fmtCard(n), esc(p.InfoStr("card_holder")))
		}
	}
	if c := a.customer(p); c != "" {
		b.WriteString("\n👤 " + c)
	}
	if p.Descr != "" {
		b.WriteString("\n" + esc(cut(p.Descr, 200)))
	}
	if t := p.InfoStr("tx_hash"); t != "" {
		b.WriteString("\n🔗 <code>" + esc(t) + "</code>")
	}
	fmt.Fprintf(&b, "\n<code>%s</code>", p.PID)
	return b.String()
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (a *App) receiptText(p *Payment) string {
	s := a.card(p, T("🧾 <b>Card receipt to check</b>"))
	if p.Received > 0 {
		s += T("\n➕ This receipt is for the rest: <b>") + fmtMoney(p.Due(), p.PayCurrency) + "</b>"
	}
	if p.ReceiptNote != "" {
		s += "\n✍️ " + esc(cut(p.ReceiptNote, 300))
	}
	return s
}

func (a *App) issueText(p *Payment) string {
	switch p.Issue {
	case "underpaid":
		return a.card(p, T("⚠️ <b>Paid too little</b>")) + T("\n❗️ Missing: <b>") + fmtMoney(p.Due(), p.PayCurrency) + "</b>"
	case "overpaid":
		return a.card(p, T("⚠️ <b>Paid too much</b>")) + T("\n❗️ Extra: <b>") + fmtMoney(p.Received-p.PayAmount, p.PayCurrency) + "</b>"
	}
	return a.card(p, T("⚠️ <b>Money arrived after the payment was closed</b>"))
}

func (a *App) reviewKB(p *Payment) *InlineKB {
	id := p.ID
	d := func(k string) string { return fmt.Sprintf("%s:%d", k, id) }
	if p.Status == "attention" {
		rows := [][]Btn{{cbs(T("✅ Accept anyway"), d("ok"), "success")}}
		if p.Issue == "underpaid" && p.Due() > 0 {
			rows = append(rows, []Btn{cb(T("➕ Ask for the rest"), d("rest"))})
		}
		return ikb(append(rows, []Btn{cbs(T("❌ Reject"), d("no"), "danger")})...)
	}
	rows := [][]Btn{{cbs(T("✅ Approve"), d("ok"), "success"), cbs(T("❌ Reject"), d("no"), "danger")}, {cb(T("✏️ Different amount"), d("amt"))}}
	if !p.Test { // one tap when the customer paid to another of our cards
		cards, _ := a.store.Cards(false)
		for _, c := range cards {
			if c.ID != p.CardID {
				rows = append(rows, []Btn{cb(T("✅ Paid to ")+fmtCard(c.Number)+" "+c.Holder, fmt.Sprintf("okc:%d:%d", id, c.ID))})
			}
		}
	}
	return ikb(rows...)
}

// ---------- outbox: nothing for the admin is lost while Telegram is unreachable ----------

func (a *App) toAdmin(payID int64, kind, file, text string, kb *InlineKB) {
	j := ""
	if kb != nil {
		b, _ := json.Marshal(kb)
		j = string(b)
	}
	if _, err := a.store.db.Exec(`INSERT INTO outbox(payment_id,kind,file,text,kb,created_at) VALUES(?,?,?,?,?,?)`, payID, kind, file, text, j, now()); err != nil {
		log.Printf("outbox: %v", err)
	}
	wake(a.wakeO)
}

// problem alerts the admin, at most once per gap for the same thing.
func (a *App) problem(key string, gap time.Duration, payID int64, format string, args ...any) {
	if v, ok := a.warn.Load(key); ok && time.Since(v.(time.Time)) < gap {
		return
	}
	a.warn.Store(key, time.Now())
	text := fmt.Sprintf(T(format), args...)
	a.store.AddEvent(payID, 0, "problem", stripTags(text), "System")
	if a.store.GetBool("ev_problem") {
		a.toAdmin(payID, "text", "", text, nil)
	}
}

func stripTags(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == '<':
			in = true
		case r == '>':
			in = false
		case !in:
			b.WriteRune(r)
		}
	}
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&", "&#39;", "'", "&#34;", `"`).Replace(b.String())
}

type outMsg struct {
	id, payID, attempts int64
	kind, file, text    string
	kb                  string
}

var outGap = 1100 * time.Millisecond // Telegram's limit for one chat

func (a *App) runOutbox(ctx context.Context) {
	for {
		if a.tg.On() && a.adminID() != 0 && a.sendNext() {
			time.Sleep(outGap)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-a.wakeO:
		case <-time.After(3 * time.Second):
		}
	}
}

func (a *App) sendNext() bool {
	var m outMsg
	if a.store.db.QueryRow(`SELECT id,payment_id,attempts,kind,file,text,kb FROM outbox WHERE status='queued' AND next_at<=? ORDER BY id LIMIT 1`, now()).
		Scan(&m.id, &m.payID, &m.attempts, &m.kind, &m.file, &m.text, &m.kb) != nil {
		return false
	}
	defer a.lock("outbox")()
	// the payment may have been decided in the panel meanwhile: read the final text
	if a.store.db.QueryRow(`SELECT text,kb FROM outbox WHERE id=? AND status='queued'`, m.id).Scan(&m.text, &m.kb) != nil {
		return true
	}
	var kb *InlineKB
	if m.kb != "" {
		_ = json.Unmarshal([]byte(m.kb), &kb)
	}
	chat := a.adminID()
	var sent *Message
	var err error
	if m.kind != "text" {
		var data []byte
		if data, err = os.ReadFile(filepath.Join(a.dir, filepath.Base(m.file))); err == nil {
			sent, err = a.tg.SendFile(chat, m.kind, m.file, data, m.text, kb)
			var te *TGError
			if m.kind == "photo" && errors.As(err, &te) && te.Code == 400 { // odd image sizes are refused as photo
				m.kind = "doc"
				_, _ = a.store.db.Exec(`UPDATE outbox SET kind='doc' WHERE id=?`, m.id)
				sent, err = a.tg.SendFile(chat, "doc", m.file, data, m.text, kb)
			}
		}
	} else {
		sent, err = a.tg.Send(chat, m.text, kb)
	}
	if err != nil {
		m.attempts++
		wait := min(m.attempts*m.attempts*3, 300)
		log.Printf("admin message %d: %v", m.id, err)
		_, _ = a.store.db.Exec(`UPDATE outbox SET attempts=?, next_at=?, error=?, status=CASE WHEN ?>2000 THEN 'failed' ELSE 'queued' END WHERE id=?`, m.attempts, now()+wait, err.Error(), m.attempts, m.id)
		return true
	}
	_, _ = a.store.db.Exec(`UPDATE outbox SET status='sent', chat_id=?, msg_id=?, error='' WHERE id=?`, chat, sent.MessageID, m.id)
	return true
}

// closeMessages takes the buttons off older messages about a payment and writes
// the outcome under them, whether it was decided in the bot or in the panel.
func (a *App) closeMessages(p *Payment, outcome, actor string) {
	go func() {
		defer a.lock("outbox")()
		icon := map[string]string{"paid": "✅", "rejected": "❌", "pending": "➕", "cancelled": "🚫", "expired": "⌛️"}[p.Status]
		line := fmt.Sprintf("\n\n%s <b>%s</b> (%s, %s)", icon, esc(outcome), esc(actor), time.Now().In(zone()).Format("15:04"))
		rows, err := a.store.db.Query(`SELECT id,kind,text,status,chat_id,msg_id FROM outbox WHERE payment_id=? AND kb<>'' ORDER BY id`, p.ID)
		if err != nil {
			return
		}
		type row struct {
			id, chat, msg      int64
			kind, text, status string
		}
		var list []row
		for rows.Next() {
			var r row
			if rows.Scan(&r.id, &r.kind, &r.text, &r.status, &r.chat, &r.msg) == nil {
				list = append(list, r)
			}
		}
		rows.Close()
		for _, r := range list {
			_, _ = a.store.db.Exec(`UPDATE outbox SET kb='', text=? WHERE id=?`, r.text+line, r.id)
			if r.status != "sent" || !a.tg.On() {
				continue
			}
			var err error
			if r.kind == "text" {
				err = a.tg.Edit(r.chat, r.msg, r.text+line, nil)
			} else {
				err = a.tg.EditCaption(r.chat, r.msg, r.text+line)
			}
			if err != nil {
				log.Printf("edit message %d: %v", r.id, err)
			}
		}
	}()
}

// ---------- the bot itself ----------

type question struct {
	kind  string // amt | no
	payID int64
	at    time.Time
}

var botCommands = [][2]string{{"pending", "Payments waiting for your decision"}, {"today", "What arrived today"}, {"status", "Gateways, dollar rate and callbacks"}, {"help", "What this bot does"}}

func (a *App) runBot(ctx context.Context) {
	var offset int64
	ready := false
	gen := -1
	for ctx.Err() == nil {
		if !a.tg.On() {
			time.Sleep(3 * time.Second)
			continue
		}
		if g := a.tg.Gen(); g != gen {
			gen, ready, offset = g, false, 0
		}
		if !ready {
			if me, err := a.tg.GetMe(); err == nil {
				log.Printf("bot @%s is connected", me.Username)
				_ = a.store.Set("bot_username", me.Username)
				cmds := make([][2]string, len(botCommands))
				for i, c := range botCommands {
					cmds[i] = [2]string{c[0], T(c[1])}
				}
				_ = a.tg.SetCommands(cmds)
				ready = true
			} else {
				log.Printf("bot: %v", err)
				time.Sleep(5 * time.Second)
				continue
			}
		}
		ups, err := a.tg.GetUpdates(offset, 50)
		if err != nil {
			log.Printf("bot updates: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			a.safeUpdate(u)
		}
	}
}

func (a *App) safeUpdate(u Update) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("bot update: panic: %v", r)
		}
	}()
	a.onUpdate(u)
}

const adminActor = "Admin in Telegram"

// onUpdate: only the admin, only in the private chat. Everyone else gets silence.
func (a *App) onUpdate(u Update) {
	admin := a.adminID()
	switch {
	case u.CallbackQuery != nil:
		q := u.CallbackQuery
		if admin == 0 || q.From.ID != admin {
			return
		}
		a.onButton(q)
	case u.Message != nil:
		m := u.Message
		if admin == 0 || m.From == nil || m.From.ID != admin || m.Chat.ID != admin {
			return
		}
		a.onText(m)
	}
}

func (a *App) say(text string, kb *InlineKB) {
	if _, err := a.tg.Send(a.adminID(), text, kb); err != nil {
		log.Printf("bot reply: %v", err)
	}
}

func (a *App) onButton(q *CallbackQuery) {
	parts := strings.Split(q.Data, ":")
	if len(parts) < 2 {
		return
	}
	id, _ := strconv.ParseInt(parts[1], 10, 64)
	p, err := a.store.Payment(id)
	if err != nil {
		a.tg.Answer(q.ID, T("Payment not found"), true)
		return
	}
	done := ""
	switch parts[0] {
	case "ok":
		done, err = T("Approved"), a.Approve(id, 0, adminActor)
	case "okc":
		var card int64
		if len(parts) == 3 {
			card, _ = strconv.ParseInt(parts[2], 10, 64)
		}
		done, err = T("Approved on the other card"), a.Approve(id, card, adminActor)
	case "rest":
		done, err = T("The project now asks for the rest"), a.AskRest(id, adminActor)
	case "no":
		a.ask.Store(a.adminID(), &question{"no", id, time.Now()})
		a.tg.Answer(q.ID, "", false)
		a.say(fmt.Sprintf(T("Reject <b>%s</b> (<code>%s</code>)?\nType a reason for the customer, or press the button."), fmtMoney(p.PayAmount, p.PayCurrency), p.PID),
			ikb([]Btn{cbs(T("❌ Reject without a reason"), fmt.Sprintf("no2:%d", id), "danger")}, []Btn{cb(T("Back"), fmt.Sprintf("back:%d", id))}))
		return
	case "no2":
		a.ask.Delete(a.adminID())
		done, err = T("Rejected"), a.Reject(id, "", adminActor)
	case "amt":
		a.ask.Store(a.adminID(), &question{"amt", id, time.Now()})
		a.tg.Answer(q.ID, "", false)
		a.say(fmt.Sprintf(T("How much arrived for <code>%s</code>?\nExpected: <b>%s</b>. Type the number in Toman."), p.PID, fmtMoney(p.Due(), p.PayCurrency)),
			ikb([]Btn{cb(T("Back"), fmt.Sprintf("back:%d", id))}))
		return
	case "back":
		a.ask.Delete(a.adminID())
		done = T("Nothing changed")
	default:
		return
	}
	a.answer(q, p, done, err)
	if (parts[0] == "no2" || parts[0] == "back") && q.Message != nil {
		_ = a.tg.Edit(q.Message.Chat.ID, q.Message.MessageID, esc(q.Message.Text)+"\n\n"+done, nil)
	}
}

func (a *App) answer(q *CallbackQuery, p *Payment, done string, err error) {
	if err == nil {
		a.tg.Answer(q.ID, done, false)
		return
	}
	if errors.Is(err, errState) {
		if n, e := a.store.Payment(p.ID); e == nil {
			a.tg.Answer(q.ID, T("Already ")+strings.ToLower(T(statusLabel[n.Status])), true)
			a.closeMessages(n, T(statusLabel[n.Status]), T("earlier"))
			return
		}
	}
	a.tg.Answer(q.ID, cut(T(err.Error()), 180), true)
}

func (a *App) onText(m *Message) {
	text := strings.TrimSpace(m.Text)
	if strings.HasPrefix(text, "/") {
		a.ask.Delete(a.adminID())
		cmd, _, _ := strings.Cut(strings.Fields(text)[0], "@")
		a.onCommand(cmd)
		return
	}
	v, ok := a.ask.Load(a.adminID())
	if !ok || time.Since(v.(*question).at) > 15*time.Minute {
		a.ask.Delete(a.adminID())
		a.onCommand("/help")
		return
	}
	q := v.(*question)
	var err error
	done := T("✅ Done")
	switch q.kind {
	case "amt":
		var n int64
		if n, err = parseDec(text, IRT); err != nil {
			a.say(T("That is not an amount. Type only the number in Toman, for example 150000."), nil)
			return
		}
		if err = a.ReviewAmount(q.payID, n, adminActor); err == nil {
			if p, _ := a.store.Payment(q.payID); p != nil && p.Status == "attention" {
				done = "" // the message with the next buttons follows by itself
				a.closeMessagesExceptLast(p)
			}
		}
	case "no":
		err = a.Reject(q.payID, cut(text, 300), adminActor)
		done = T("❌ Rejected, the project gets your reason")
	}
	a.ask.Delete(a.adminID())
	if err != nil {
		a.say("⚠️ "+esc(T(err.Error())), nil)
	} else if done != "" {
		a.say(done, nil)
	}
}

// closeMessagesExceptLast removes stale receipt buttons once an amount was typed;
// the newest message carries the valid ones.
func (a *App) closeMessagesExceptLast(p *Payment) {
	rows, err := a.store.db.Query(`SELECT id,chat_id,msg_id FROM outbox WHERE payment_id=? AND kb<>'' AND status='sent' AND id<(SELECT MAX(id) FROM outbox WHERE payment_id=?)`, p.ID, p.ID)
	if err != nil {
		return
	}
	var ids [][3]int64
	for rows.Next() {
		var r [3]int64
		if rows.Scan(&r[0], &r[1], &r[2]) == nil {
			ids = append(ids, r)
		}
	}
	rows.Close()
	for _, r := range ids {
		_, _ = a.store.db.Exec(`UPDATE outbox SET kb='' WHERE id=?`, r[0])
		_ = a.tg.EditMarkup(r[1], r[2], nil)
	}
}

func (a *App) onCommand(cmd string) {
	switch cmd {
	case "/pending":
		list, _ := a.store.Payments(`WHERE status IN ('review','attention') ORDER BY review_at LIMIT 15`)
		if len(list) == 0 {
			a.say(T("Nothing is waiting for you."), nil)
			return
		}
		for _, p := range list {
			switch {
			case p.Status == "attention":
				a.toAdmin(p.ID, "text", "", a.issueText(p), a.reviewKB(p))
			case p.Receipt != "":
				kind := "photo"
				if p.ReceiptType != "image/jpeg" && p.ReceiptType != "image/png" {
					kind = "doc"
				}
				a.toAdmin(p.ID, kind, p.Receipt, a.receiptText(p), a.reviewKB(p))
			default:
				a.toAdmin(p.ID, "text", "", a.receiptText(p), a.reviewKB(p))
			}
		}
	case "/balances":
		a.say(a.balanceText(), nil)
	case "/today":
		a.say(a.reportText(dayStart(time.Now()), time.Now()), nil)
	case "/status":
		var b strings.Builder
		b.WriteString(T("⚙️ <b>Status</b>\n"))
		for _, m := range allMethods {
			s := "off"
			if a.store.GetBool("m_" + m) {
				s = "on"
				if !a.configured(m) {
					s = "on, but not set up"
				}
			}
			fmt.Fprintf(&b, "%s: %s\n", methodName(m), s)
		}
		if t, err := a.rates.Toman(nil); err == nil {
			fmt.Fprintf(&b, T("\nDollar: %s (%s)\n"), fmtMoney(t, IRT), a.store.Get("rate_mode"))
		} else {
			fmt.Fprintf(&b, T("\nDollar: %s\n"), err)
		}
		fmt.Fprintf(&b, T("Open payments: %d\nCallbacks waiting: %d"), a.store.count(`SELECT COUNT(*) FROM payments WHERE status='pending'`), a.store.count(`SELECT COUNT(*) FROM deliveries WHERE status='queued'`))
		a.say(b.String(), nil)
	default:
		a.say("<b>"+esc(look().Brand)+"</b>\n"+T("Receipts, payment problems and the daily report arrive here.\n\n/pending  waiting for your decision\n/today  what arrived today\n/balances  what each card and wallet holds\n/status  gateways, rate and callbacks"), nil)
	}
}
