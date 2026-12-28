package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS settings (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS projects (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  test_mode INTEGER NOT NULL DEFAULT 0,       -- simulated gateways, no real money
  token_hash TEXT NOT NULL DEFAULT '',        -- sha256 of the API token
  token_hint TEXT NOT NULL DEFAULT '',
  hook_secret TEXT NOT NULL DEFAULT '',       -- signs the callbacks we send
  callback_url TEXT NOT NULL DEFAULT '',
  cb_proxy INTEGER NOT NULL DEFAULT 0,
  allow_ips TEXT NOT NULL DEFAULT '',
  expire_min INTEGER NOT NULL DEFAULT 60,
  tolerance REAL NOT NULL DEFAULT 0,          -- % short or over that is accepted without asking
  rate_fixed INTEGER NOT NULL DEFAULT 0,      -- Toman per USD, 0 = automatic
  rate_margin REAL NOT NULL DEFAULT 0,        -- % added to the automatic rate
  notify INTEGER NOT NULL DEFAULT 1,          -- "paid" messages in the bot
  note TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS projects_token ON projects(token_hash) WHERE token_hash<>'';
CREATE TABLE IF NOT EXISTS project_methods (
  project_id INTEGER NOT NULL, method TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  fee_pct REAL NOT NULL DEFAULT 0,            -- added to what the customer pays
  min_amt INTEGER NOT NULL DEFAULT 0,         -- in the method's own currency, 0 = none
  max_amt INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(project_id, method)
);
CREATE TABLE IF NOT EXISTS project_cards (project_id INTEGER NOT NULL, card_id INTEGER NOT NULL, PRIMARY KEY(project_id, card_id));
CREATE TABLE IF NOT EXISTS cards (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  number TEXT NOT NULL, holder TEXT NOT NULL, bank TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1,
  daily_limit INTEGER NOT NULL DEFAULT 0,     -- Toman per day, 0 = no limit
  deleted INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS payments (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  pid TEXT NOT NULL UNIQUE,
  project_id INTEGER NOT NULL,
  ref TEXT NOT NULL DEFAULT '',               -- the project's own order id
  idem TEXT NOT NULL DEFAULT '',
  method TEXT NOT NULL,
  network TEXT NOT NULL DEFAULT '',
  currency TEXT NOT NULL,                     -- the price as the project asked it
  amount INTEGER NOT NULL,
  pay_currency TEXT NOT NULL,                 -- what the customer sends
  pay_amount INTEGER NOT NULL,
  received INTEGER NOT NULL DEFAULT 0,
  fee INTEGER NOT NULL DEFAULT 0,
  rate INTEGER NOT NULL DEFAULT 0,
  usd INTEGER NOT NULL DEFAULT 0,             -- price in USD cents, for reports
  status TEXT NOT NULL,                       -- pending review attention paid rejected expired cancelled failed refunded
  issue TEXT NOT NULL DEFAULT '',             -- attention: underpaid overpaid late
  card_id INTEGER NOT NULL DEFAULT 0,
  cust_id TEXT NOT NULL DEFAULT '', cust_name TEXT NOT NULL DEFAULT '', cust_tg INTEGER NOT NULL DEFAULT 0,
  descr TEXT NOT NULL DEFAULT '',
  metadata TEXT NOT NULL DEFAULT '',
  callback_url TEXT NOT NULL DEFAULT '',
  part INTEGER NOT NULL DEFAULT 1,            -- 2+ after "ask for the rest"
  gw_id TEXT NOT NULL DEFAULT '', gw_state TEXT NOT NULL DEFAULT '', gw_info TEXT NOT NULL DEFAULT '{}',
  gw_checked INTEGER NOT NULL DEFAULT 0,
  receipt TEXT NOT NULL DEFAULT '', receipt_type TEXT NOT NULL DEFAULT '', receipt_note TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  test INTEGER NOT NULL DEFAULT 0,
  imported TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL DEFAULT 0,
  review_at INTEGER NOT NULL DEFAULT 0, reminded INTEGER NOT NULL DEFAULT 0,
  paid_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS pay_idem ON payments(project_id, idem) WHERE idem<>'';
CREATE UNIQUE INDEX IF NOT EXISTS pay_imported ON payments(imported) WHERE imported<>'';
CREATE INDEX IF NOT EXISTS pay_status ON payments(status);
CREATE INDEX IF NOT EXISTS pay_gw ON payments(gw_id);
CREATE INDEX IF NOT EXISTS pay_proj ON payments(project_id, created_at);
CREATE INDEX IF NOT EXISTS pay_ref ON payments(project_id, ref);
CREATE INDEX IF NOT EXISTS pay_paid ON payments(paid_at);
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT, payment_id INTEGER NOT NULL DEFAULT 0, project_id INTEGER NOT NULL DEFAULT 0,
  kind TEXT NOT NULL, text TEXT NOT NULL, actor TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS ev_pay ON events(payment_id);
CREATE TABLE IF NOT EXISTS refunds (
  id INTEGER PRIMARY KEY AUTOINCREMENT, payment_id INTEGER NOT NULL, project_id INTEGER NOT NULL,
  currency TEXT NOT NULL, amount INTEGER NOT NULL, usd INTEGER NOT NULL DEFAULT 0, note TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS deliveries (
  id INTEGER PRIMARY KEY AUTOINCREMENT, payment_id INTEGER NOT NULL, project_id INTEGER NOT NULL,
  event TEXT NOT NULL, url TEXT NOT NULL, body TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'queued',      -- queued ok failed
  attempts INTEGER NOT NULL DEFAULT 0, next_at INTEGER NOT NULL DEFAULT 0,
  code INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, done_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS del_due ON deliveries(status, next_at);
CREATE TABLE IF NOT EXISTS outbox (          -- messages to the admin; kept until Telegram accepted them
  id INTEGER PRIMARY KEY AUTOINCREMENT, payment_id INTEGER NOT NULL DEFAULT 0,
  kind TEXT NOT NULL DEFAULT 'text', file TEXT NOT NULL DEFAULT '', text TEXT NOT NULL, kb TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'queued', attempts INTEGER NOT NULL DEFAULT 0, next_at INTEGER NOT NULL DEFAULT 0,
  chat_id INTEGER NOT NULL DEFAULT 0, msg_id INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS out_due ON outbox(status, next_at);
CREATE INDEX IF NOT EXISTS out_pay ON outbox(payment_id);
CREATE TABLE IF NOT EXISTS card_moves (      -- what changed on a card besides payments and refunds
  id INTEGER PRIMARY KEY AUTOINCREMENT, card_id INTEGER NOT NULL,
  kind TEXT NOT NULL,                        -- set | in | out | import
  amount INTEGER NOT NULL,                   -- Toman, signed
  note TEXT NOT NULL DEFAULT '', actor TEXT NOT NULL DEFAULT '', imported TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS moves_card ON card_moves(card_id);
CREATE UNIQUE INDEX IF NOT EXISTS moves_imported ON card_moves(imported) WHERE imported<>'';
CREATE INDEX IF NOT EXISTS pay_card ON payments(card_id);
CREATE TABLE IF NOT EXISTS chain_addrs (     -- deposit addresses of the crypto gateway and what they hold (raw units)
  chain TEXT NOT NULL, address TEXT NOT NULL, seen_at INTEGER NOT NULL DEFAULT 0, checked_at INTEGER NOT NULL DEFAULT 0,
  usdt TEXT NOT NULL DEFAULT '0', native TEXT NOT NULL DEFAULT '0', PRIMARY KEY(chain, address)
);
`

// settingDefaults documents every runtime setting the panel manages.
var settingDefaults = map[string]string{
	"admin_user": "admin", "admin_pass": "", "session_secret": "",
	"brand": "Armageddon Pay", "lang": "en", "dir": "ltr", "color": "#0b5a63", "color_dark": "#5fc3c9", "timezone": "UTC",
	"currencies": "IRT IRR USD USDT EUR GBP RUB TRY AED AMD", "name_atlas": "", "name_card": "", "name_crypto": "", "name_tronado": "",
	"atlas_base": "", "nodes_tron": "", "nodes_bsc": "", "nodes_ton": "", "rate_sources": "wallex,nobitex,bitpin", "rate_url": "", "rate_path": "",
	"keep_receipts": "365", "session_days": "7", "login_tries": "8", "hook_header": "X-ArmPay",
	"public_url": "https://localhost:8095", // where projects and gateways reach the service
	"bot_token":  "", "admin_chat_id": "", "tg_proxy": "",
	"ev_receipt": "1", "ev_paid": "1", "ev_problem": "1", "ev_created": "0", "ev_expired": "0",
	"remind_min": "15", "report_on": "1", "report_hour": "12", "report_last": "",
	"rate_mode": "auto", "rate_manual": "0", "rate_round": "1000", "rate_last": "0", "rate_last_at": "0",
	"fx_json": "", "fx_at": "0",
	"pay_proxy": "",
	"m_atlas":   "0", "m_card": "1", "m_crypto": "0", "m_tronado": "0",
	"atlas_key": "", "atlas_proxy": "0", "atlas_min": "35000", "atlas_max": "3500000",
	"crypto_url": "", "crypto_key": "", "crypto_secret": "", "crypto_chains": "tron,ton,bsc",
	"tronado_key": "", "tronado_ipn_key": "", "tronado_wallet": "", "tronado_base": "https://bot.tronado.cloud", "tronado_wage": "100", "tronado_proxy": "0",
	"card_mode": "random", "card_rotate_idx": "0",
}

type Store struct {
	db, rd *sql.DB // db: the single writer; rd: read-only pool
	mu     sync.RWMutex
	kv     map[string]string
}

func openStore(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(8000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	if n := 0; db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('projects') WHERE name='balances'`).Scan(&n) == nil && n == 0 {
		if _, err := db.Exec(`ALTER TABLE projects ADD COLUMN balances INTEGER NOT NULL DEFAULT 0`); err != nil { // may this token read balances
			return nil, err
		}
	}
	rd, err := sql.Open("sqlite", dsn+"&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	rd.SetMaxOpenConns(4)
	s := &Store{db: db, rd: rd, kv: map[string]string{}}
	rows, err := db.Query(`SELECT k, v FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		s.kv[k] = v
	}
	return s, rows.Err()
}

func (s *Store) Close() { s.rd.Close(); s.db.Close() }

func now() int64 { return time.Now().Unix() }

func (s *Store) Get(k string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v, ok := s.kv[k]; ok {
		return v
	}
	return settingDefaults[k]
}
func (s *Store) GetInt(k string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s.Get(k)), 10, 64)
	return n
}
func (s *Store) GetBool(k string) bool { return s.Get(k) == "1" }
func (s *Store) Set(k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`INSERT INTO settings(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v); err != nil {
		return err
	}
	s.kv[k] = v
	return nil
}

// ---------- projects ----------

type Project struct {
	ID          int64
	Name        string
	Enabled     bool
	TestMode    bool
	TokenHash   string
	TokenHint   string
	HookSecret  string
	CallbackURL string
	CbProxy     bool
	AllowIPs    string
	ExpireMin   int64
	Tolerance   float64
	RateFixed   int64
	RateMargin  float64
	Notify      bool
	Note        string
	CreatedAt   int64
	Balances    bool // may read the balances of all methods
}

const projCols = `id,name,enabled,test_mode,token_hash,token_hint,hook_secret,callback_url,cb_proxy,allow_ips,expire_min,tolerance,rate_fixed,rate_margin,notify,note,created_at,balances`

type scanner interface{ Scan(...any) error }

func scanProject(r scanner) (*Project, error) {
	var p Project
	err := r.Scan(&p.ID, &p.Name, &p.Enabled, &p.TestMode, &p.TokenHash, &p.TokenHint, &p.HookSecret, &p.CallbackURL, &p.CbProxy, &p.AllowIPs,
		&p.ExpireMin, &p.Tolerance, &p.RateFixed, &p.RateMargin, &p.Notify, &p.Note, &p.CreatedAt, &p.Balances)
	return &p, err
}

func (s *Store) Project(id int64) (*Project, error) {
	return scanProject(s.db.QueryRow(`SELECT `+projCols+` FROM projects WHERE id=?`, id))
}
func (s *Store) ProjectByToken(hash string) (*Project, error) {
	return scanProject(s.rd.QueryRow(`SELECT `+projCols+` FROM projects WHERE token_hash=?`, hash))
}
func (s *Store) Projects() ([]*Project, error) {
	rows, err := s.rd.Query(`SELECT ` + projCols + ` FROM projects ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) AddProject(p *Project) error {
	r, err := s.db.Exec(`INSERT INTO projects(name,enabled,test_mode,token_hash,token_hint,hook_secret,callback_url,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		p.Name, p.Enabled, p.TestMode, p.TokenHash, p.TokenHint, p.HookSecret, p.CallbackURL, now())
	if err != nil {
		return err
	}
	p.ID, _ = r.LastInsertId()
	return nil
}

func (s *Store) SaveProject(p *Project) error {
	_, err := s.db.Exec(`UPDATE projects SET name=?,enabled=?,test_mode=?,callback_url=?,cb_proxy=?,allow_ips=?,expire_min=?,tolerance=?,rate_fixed=?,rate_margin=?,notify=?,note=?,balances=? WHERE id=?`,
		p.Name, p.Enabled, p.TestMode, p.CallbackURL, p.CbProxy, p.AllowIPs, p.ExpireMin, p.Tolerance, p.RateFixed, p.RateMargin, p.Notify, p.Note, p.Balances, p.ID)
	return err
}

type ProjMethod struct {
	Method  string
	Enabled bool
	FeePct  float64
	Min     int64
	Max     int64
}

// ProjMethods returns the options of every method; without a stored row a
// method is on, free and unlimited (the global switch still applies).
func (s *Store) ProjMethods(pid int64) map[string]ProjMethod {
	out := map[string]ProjMethod{}
	for _, m := range allMethods {
		out[m] = ProjMethod{Method: m, Enabled: true}
	}
	rows, err := s.db.Query(`SELECT method,enabled,fee_pct,min_amt,max_amt FROM project_methods WHERE project_id=?`, pid)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var m ProjMethod
		if rows.Scan(&m.Method, &m.Enabled, &m.FeePct, &m.Min, &m.Max) == nil {
			out[m.Method] = m
		}
	}
	return out
}

func (s *Store) SaveProjMethod(pid int64, m ProjMethod) error {
	_, err := s.db.Exec(`INSERT INTO project_methods(project_id,method,enabled,fee_pct,min_amt,max_amt) VALUES(?,?,?,?,?,?)
		ON CONFLICT(project_id,method) DO UPDATE SET enabled=excluded.enabled,fee_pct=excluded.fee_pct,min_amt=excluded.min_amt,max_amt=excluded.max_amt`,
		pid, m.Method, m.Enabled, m.FeePct, m.Min, m.Max)
	return err
}

// ---------- cards ----------

type Card struct {
	ID         int64
	Number     string
	Holder     string
	Bank       string
	Enabled    bool
	DailyLimit int64
	Used       int64 // Toman taken or promised today
}

func (s *Store) Cards(onlyEnabled bool) ([]*Card, error) {
	q := `SELECT id,number,holder,bank,enabled,daily_limit FROM cards WHERE deleted=0`
	if onlyEnabled {
		q += ` AND enabled=1`
	}
	rows, err := s.db.Query(q + ` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var out []*Card
	for rows.Next() {
		var c Card
		if err := rows.Scan(&c.ID, &c.Number, &c.Holder, &c.Bank, &c.Enabled, &c.DailyLimit); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, &c)
	}
	rows.Close()
	for _, c := range out {
		c.Used = s.CardUsed(c.ID)
	}
	return out, nil
}

func (s *Store) Card(id int64) (*Card, error) {
	var c Card
	err := s.db.QueryRow(`SELECT id,number,holder,bank,enabled,daily_limit FROM cards WHERE id=?`, id).Scan(&c.ID, &c.Number, &c.Holder, &c.Bank, &c.Enabled, &c.DailyLimit)
	return &c, err
}

// CardUsed: money that arrived on the card today plus what open payments may still bring.
func (s *Store) CardUsed(id int64) int64 {
	var n int64
	day := dayStart(time.Now()).Unix()
	_ = s.db.QueryRow(`SELECT COALESCE(SUM(CASE WHEN status='paid' THEN MAX(received,0) ELSE pay_amount END),0) FROM payments
		WHERE card_id=? AND test=0 AND ((status='paid' AND paid_at>=?) OR status IN ('pending','review','attention'))`, id, day).Scan(&n)
	return n
}

func (s *Store) ProjCards(pid int64) map[int64]bool {
	out := map[int64]bool{}
	rows, err := s.db.Query(`SELECT card_id FROM project_cards WHERE project_id=?`, pid)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// ---------- payments ----------

type Payment struct {
	ID, ProjectID                       int64
	PID, Ref, Idem, Method, Network     string
	Currency                            string
	Amount                              int64
	PayCurrency                         string
	PayAmount, Received, Fee, Rate, USD int64
	Status, Issue                       string
	CardID                              int64
	CustID, CustName                    string
	CustTG                              int64
	Descr, Metadata, CallbackURL        string
	Part                                int64
	GwID, GwState, GwInfo               string
	GwChecked                           int64
	Receipt, ReceiptType, ReceiptNote   string
	Note                                string
	Test                                bool
	Imported                            string
	CreatedAt, ExpiresAt, ReviewAt      int64
	Reminded                            bool
	PaidAt                              int64
}

const payCols = `id,project_id,pid,ref,idem,method,network,currency,amount,pay_currency,pay_amount,received,fee,rate,usd,status,issue,card_id,cust_id,cust_name,cust_tg,descr,metadata,callback_url,part,gw_id,gw_state,gw_info,gw_checked,receipt,receipt_type,receipt_note,note,test,imported,created_at,expires_at,review_at,reminded,paid_at`

func scanPayment(r scanner) (*Payment, error) {
	var p Payment
	err := r.Scan(&p.ID, &p.ProjectID, &p.PID, &p.Ref, &p.Idem, &p.Method, &p.Network, &p.Currency, &p.Amount, &p.PayCurrency, &p.PayAmount, &p.Received,
		&p.Fee, &p.Rate, &p.USD, &p.Status, &p.Issue, &p.CardID, &p.CustID, &p.CustName, &p.CustTG, &p.Descr, &p.Metadata, &p.CallbackURL, &p.Part,
		&p.GwID, &p.GwState, &p.GwInfo, &p.GwChecked, &p.Receipt, &p.ReceiptType, &p.ReceiptNote, &p.Note, &p.Test, &p.Imported, &p.CreatedAt,
		&p.ExpiresAt, &p.ReviewAt, &p.Reminded, &p.PaidAt)
	return &p, err
}

// Due is what the customer still has to send.
func (p *Payment) Due() int64 {
	if d := p.PayAmount - p.Received; d > 0 {
		return d
	}
	return 0
}

// Info is the method-specific part (addresses, links) the project shows the customer.
func (p *Payment) Info() map[string]any {
	m := map[string]any{}
	_ = json.Unmarshal([]byte(p.GwInfo), &m)
	return m
}
func (p *Payment) InfoStr(k string) string {
	if v, ok := p.Info()[k]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

func (s *Store) payOne(where string, args ...any) (*Payment, error) {
	return scanPayment(s.db.QueryRow(`SELECT `+payCols+` FROM payments `+where, args...))
}
func (s *Store) Payment(id int64) (*Payment, error) { return s.payOne(`WHERE id=?`, id) }

func (s *Store) Payments(where string, args ...any) ([]*Payment, error) {
	rows, err := s.rd.Query(`SELECT `+payCols+` FROM payments `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) AddPayment(p *Payment) error {
	if p.GwInfo == "" {
		p.GwInfo = "{}"
	}
	if p.Part == 0 {
		p.Part = 1
	}
	r, err := s.db.Exec(`INSERT INTO payments(project_id,pid,ref,idem,method,network,currency,amount,pay_currency,pay_amount,received,fee,rate,usd,status,issue,card_id,cust_id,cust_name,cust_tg,descr,metadata,callback_url,part,gw_id,gw_info,note,test,imported,created_at,expires_at,paid_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ProjectID, p.PID, p.Ref, p.Idem, p.Method, p.Network, p.Currency, p.Amount, p.PayCurrency, p.PayAmount, p.Received, p.Fee, p.Rate, p.USD, p.Status, p.Issue,
		p.CardID, p.CustID, p.CustName, p.CustTG, p.Descr, p.Metadata, p.CallbackURL, p.Part, p.GwID, p.GwInfo, p.Note, p.Test, p.Imported, p.CreatedAt, p.ExpiresAt, p.PaidAt)
	if err != nil {
		return err
	}
	p.ID, _ = r.LastInsertId()
	return nil
}

// Update writes columns of one payment. Keys come from the code only.
func (s *Store) Update(id int64, f map[string]any) error {
	set, args := fields(f)
	_, err := s.db.Exec(`UPDATE payments SET `+set+` WHERE id=?`, append(args, id)...)
	return err
}

func fields(f map[string]any) (string, []any) {
	var set []string
	var args []any
	for k, v := range f {
		set = append(set, k+"=?")
		args = append(args, v)
	}
	return strings.Join(set, ","), args
}

// Transition moves a payment to a new status only if it is in one of `from`;
// exactly one caller wins, whatever arrives at the same moment.
func (s *Store) Transition(id int64, to string, extra map[string]any, from ...string) (bool, error) {
	if extra == nil {
		extra = map[string]any{}
	}
	extra["status"] = to
	set, args := fields(extra)
	args = append(args, id)
	for _, f := range from {
		args = append(args, f)
	}
	r, err := s.db.Exec(`UPDATE payments SET `+set+` WHERE id=? AND status IN (?`+strings.Repeat(",?", len(from)-1)+`)`, args...)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n == 1, nil
}

type Event struct {
	ID, PaymentID, ProjectID int64
	Kind, Text, Actor        string
	CreatedAt                int64
}

func (s *Store) AddEvent(payID, projID int64, kind, text, actor string) {
	_, _ = s.db.Exec(`INSERT INTO events(payment_id,project_id,kind,text,actor,created_at) VALUES(?,?,?,?,?,?)`, payID, projID, kind, text, actor, now())
}

func (s *Store) Events(where string, args ...any) []*Event {
	rows, err := s.rd.Query(`SELECT id,payment_id,project_id,kind,text,actor,created_at FROM events `+where, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		var e Event
		if rows.Scan(&e.ID, &e.PaymentID, &e.ProjectID, &e.Kind, &e.Text, &e.Actor, &e.CreatedAt) == nil {
			out = append(out, &e)
		}
	}
	return out
}

func (s *Store) count(q string, args ...any) int64 {
	var n int64
	_ = s.rd.QueryRow(q, args...).Scan(&n)
	return n
}
