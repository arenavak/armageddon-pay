package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Amounts are int64 minor units: whole Toman / Rial, cents for the rest.
const (
	USD = "USD"
	IRT = "IRT" // Toman
	IRR = "IRR" // Rial
)

// currencies a project may price in. USDT is treated as 1 USD.
func currencies() []string { return orList(look().Currencies, words(settingDefaults["currencies"])) }

func validCurrency(c string) bool {
	for _, x := range currencies() {
		if x == c {
			return true
		}
	}
	return false
}

func decimals(c string) int {
	if c == IRT || c == IRR {
		return 0
	}
	return 2
}

func money(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

// decStr is the exact machine form used in the API ("12.50", "150000").
func decStr(n int64, c string) string {
	if decimals(c) == 0 {
		return strconv.FormatInt(n, 10)
	}
	sign := ""
	if n < 0 {
		sign, n = "-", -n
	}
	return fmt.Sprintf("%s%d.%02d", sign, n/100, n%100)
}

func fmtMoney(n int64, c string) string {
	switch c {
	case IRT:
		return fmt.Sprintf(T("%s Toman"), money(n))
	case IRR:
		return fmt.Sprintf(T("%s Rial"), money(n))
	}
	sign := ""
	if n < 0 {
		sign, n = "-", -n
	}
	v := fmt.Sprintf("%s.%02d", money(n/100), n%100)
	if c == USD {
		return sign + "$" + v
	}
	return sign + v + " " + c
}

func latinDigits(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '۰' && r <= '۹':
			return '0' + (r - '۰')
		case r >= '٠' && r <= '٩':
			return '0' + (r - '٠')
		}
		return r
	}, s)
}

const maxAmount = int64(1e15)

// parseDec reads "12.5" exactly, without floating point. More decimals than the
// currency has are refused, so a rounding surprise can never change a price.
func parseDec(s, c string) (int64, error) {
	s = strings.TrimSpace(latinDigits(s))
	s = strings.NewReplacer(",", "", "٬", "", "٫", ".", " ", "", "$", "").Replace(s)
	whole, frac, _ := strings.Cut(s, ".")
	frac = strings.TrimRight(frac, "0")
	d := decimals(c)
	if whole == "" && frac == "" {
		return 0, errors.New("empty amount")
	}
	if len(frac) > d {
		return 0, fmt.Errorf("%s has at most %d decimals", c, d)
	}
	frac += strings.Repeat("0", d-len(frac))
	for _, r := range whole + frac {
		if r < '0' || r > '9' {
			return 0, errors.New("not a number")
		}
	}
	n, err := strconv.ParseInt("0"+whole+frac, 10, 64)
	if err != nil || n > maxAmount {
		return 0, errors.New("amount is too large")
	}
	return n, nil
}

// ---------- rates ----------

var (
	wallexURL  = "https://api.wallex.ir/v1/markets"
	nobitexURL = "https://apiv2.nobitex.ir/market/stats?srcCurrency=usdt&dstCurrency=rls"
	bitpinURL  = "https://api.bitpin.ir/api/v1/mkt/tickers/"
	fxURL      = "https://open.er-api.com/v6/latest/USD"
)

// Rates keeps the free-market Toman price of one dollar (median of three Iranian
// exchanges) and the world rates of the other currencies.
type Rates struct {
	st  *Store
	mu  sync.Mutex
	err string
	src map[string]int64
}

func getJSON(u string, out any) error {
	hc := &http.Client{Timeout: 12 * time.Second}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
}

func fetchWallex() (int64, error) {
	var j struct {
		Result struct {
			Symbols map[string]struct {
				Stats struct {
					Ask any `json:"askPrice"` // a number, a string or "-"
				} `json:"stats"`
			} `json:"symbols"`
		} `json:"result"`
	}
	if err := getJSON(wallexURL, &j); err != nil {
		return 0, err
	}
	f, err := strconv.ParseFloat(fmt.Sprint(j.Result.Symbols["USDTTMN"].Stats.Ask), 64)
	return int64(f), err
}

func fetchNobitex() (int64, error) {
	var j struct {
		Stats map[string]struct {
			Sell string `json:"bestSell"`
		} `json:"stats"`
	}
	if err := getJSON(nobitexURL, &j); err != nil {
		return 0, err
	}
	f, err := strconv.ParseFloat(j.Stats["usdt-rls"].Sell, 64)
	return int64(f / 10), err
}

func fetchBitpin() (int64, error) {
	var j []struct {
		Symbol string `json:"symbol"`
		Price  string `json:"price"`
	}
	if err := getJSON(bitpinURL, &j); err != nil {
		return 0, err
	}
	for _, x := range j {
		if x.Symbol == "USDT_IRT" {
			f, err := strconv.ParseFloat(x.Price, 64)
			return int64(f), err
		}
	}
	return 0, errors.New("USDT_IRT missing")
}

var rateSources = map[string]func() (int64, error){"wallex": fetchWallex, "nobitex": fetchNobitex, "bitpin": fetchBitpin}

// Refresh runs in the background, so no customer ever waits for an exchange.
func (r *Rates) Refresh() error {
	type res struct {
		name string
		v    int64
		err  error
	}
	from := map[string]func() (int64, error){}
	for _, n := range look().RateSrc {
		if f := rateSources[n]; f != nil {
			from[n] = f
		}
	}
	if look().RateURL != "" {
		from["own source"] = fetchCustom
	}
	if len(from) == 0 {
		return errors.New("no source for the dollar rate is switched on")
	}
	ch := make(chan res, len(from))
	for n, f := range from {
		go func() {
			v, err := f()
			if err == nil && (v < 10000 || v > 100000000) {
				err = fmt.Errorf("implausible price %d", v)
			}
			ch <- res{n, v, err}
		}()
	}
	var vals []int64
	var errs []string
	src := map[string]int64{}
	for range len(from) {
		x := <-ch
		if x.err != nil {
			errs = append(errs, x.name+": "+x.err.Error())
			continue
		}
		vals = append(vals, x.v)
		src[x.name] = x.v
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = strings.Join(errs, "; ")
	if len(vals) == 0 {
		log.Printf("rate: %s", r.err)
		return errors.New(r.err)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	v := vals[len(vals)/2]
	if len(vals) == 2 {
		v = (vals[0] + vals[1]) / 2
	}
	r.src = src
	_ = r.st.Set("rate_last", strconv.FormatInt(v, 10))
	return r.st.Set("rate_last_at", strconv.FormatInt(now(), 10))
}

func (r *Rates) RefreshFX() error {
	var j struct {
		Result string             `json:"result"`
		Rates  map[string]float64 `json:"rates"`
	}
	if err := getJSON(fxURL, &j); err != nil {
		return err
	}
	keep := map[string]float64{}
	for _, c := range currencies() {
		if v := j.Rates[c]; v > 0 && c != IRR && c != USD {
			keep[c] = v
		}
	}
	if len(j.Rates) < 5 {
		return errors.New("world rates incomplete")
	}
	b, _ := json.Marshal(keep)
	_ = r.st.Set("fx_json", string(b))
	return r.st.Set("fx_at", strconv.FormatInt(now(), 10))
}

func (r *Rates) Info() (src map[string]int64, err string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.src, r.err
}

// Toman returns the Toman price of one USD for a project.
func (r *Rates) Toman(p *Project) (int64, error) {
	if p != nil && p.RateFixed > 0 {
		return p.RateFixed, nil
	}
	v := int64(0)
	if r.st.Get("rate_mode") == "manual" {
		v = r.st.GetInt("rate_manual")
	} else if now()-r.st.GetInt("rate_last_at") < 6*3600 {
		v = r.st.GetInt("rate_last")
	} else {
		v = r.st.GetInt("rate_manual") // fallback when every exchange is unreachable for 6 h
	}
	if v <= 0 {
		return 0, errors.New("no dollar rate available")
	}
	if p != nil && p.RateMargin != 0 {
		v = int64(math.Round(float64(v) * (1 + p.RateMargin/100)))
	}
	return v, nil
}

// perUSD: how many minor units of c make one US dollar.
func (r *Rates) perUSD(c string, p *Project) (float64, error) {
	switch c {
	case USD, "USDT":
		return 100, nil
	case IRT, IRR:
		t, err := r.Toman(p)
		if c == IRR {
			t *= 10
		}
		return float64(t), err
	}
	var fx map[string]float64
	_ = json.Unmarshal([]byte(r.st.Get("fx_json")), &fx)
	if fx[c] <= 0 || now()-r.st.GetInt("fx_at") > 7*86400 {
		return 0, fmt.Errorf("no exchange rate for %s", c)
	}
	return fx[c] * 100, nil
}

func (r *Rates) Convert(n int64, from, to string, p *Project) (int64, error) {
	switch {
	case from == to:
		return n, nil
	case from == IRR && to == IRT:
		return (n + 9) / 10, nil
	case from == IRT && to == IRR:
		return n * 10, nil
	}
	a, err := r.perUSD(from, p)
	if err != nil {
		return 0, err
	}
	b, err := r.perUSD(to, p)
	if err != nil {
		return 0, err
	}
	return int64(math.Ceil(float64(n)/a*b - 1e-6)), nil
}

func roundUp(n, step int64) int64 {
	if step <= 1 {
		return n
	}
	return (n + step - 1) / step * step
}

// ---------- small helpers ----------

func cleanCard(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, latinDigits(s))
}

func fmtCard(s string) string {
	s = cleanCard(s)
	var parts []string
	for len(s) > 4 {
		parts = append(parts, s[:4])
		s = s[4:]
	}
	return strings.Join(append(parts, s), " ")
}

func last4(n string) string {
	n = cleanCard(n)
	if len(n) > 4 {
		return n[len(n)-4:]
	}
	return n
}

// luhn catches typing mistakes in card numbers.
func luhn(n string) bool {
	if len(n) != 16 {
		return false
	}
	sum := 0
	for i, r := range n {
		d := int(r - '0')
		if i%2 == 0 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func normalizeProxy(v string) string {
	v = strings.TrimSpace(v)
	if v != "" && !strings.Contains(v, "://") {
		v = "socks5://" + v
	}
	return v
}

func checkProxy(v string) error {
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || u.Port() == "" {
		return errors.New("bad proxy address (example: socks5://user:pass@1.2.3.4:1080)")
	}
	switch u.Scheme {
	case "socks5", "socks5h", "http", "https":
		return nil
	}
	return errors.New("proxy type must be socks5 or http")
}

func proxyClient(proxy string, timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, errors.New("bad proxy address")
		}
		tr.Proxy = http.ProxyURL(u)
	}
	tr.MaxIdleConns = 4
	tr.IdleConnTimeout = 60 * time.Second
	return &http.Client{Timeout: timeout, Transport: tr}, nil
}

func dayStart(t time.Time) time.Time {
	t = t.In(zone())
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, zone())
}

func fmtTime(t int64) string {
	if t <= 0 {
		return ""
	}
	return time.Unix(t, 0).In(zone()).Format("2006-01-02 15:04")
}

func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
