package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func (w *world) custom(f url.Values) string {
	r := httptest.NewRequest("POST", "/customize", strings.NewReader(f.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rw := httptest.NewRecorder()
	w.a.newWeb().customize(rw, r)
	for _, c := range rw.Result().Cookies() {
		if c.Name == "flash" {
			b, _ := base64.RawURLEncoding.DecodeString(c.Value)
			return string(b)
		}
	}
	return ""
}

func pageBody(h http.HandlerFunc, path string) string {
	rw := httptest.NewRecorder()
	h(rw, httptest.NewRequest("GET", path, nil))
	return rw.Body.String()
}

func TestCustomize(t *testing.T) {
	w := newWorld(t)
	t.Cleanup(func() { lookNow.Store(nil) })
	if m := w.custom(url.Values{"brand": {"<b>Shop & Co"}, "color": {"#ffd400"}, "color_dark": {"#112233"}, "lang": {"fa"}, "dir": {"rtl"}, "timezone": {"Asia/Tokyo"}}); m != ".Saved" {
		t.Fatal(m)
	}
	s := pageBody(w.a.newWeb().overview, "/")
	for _, x := range []string{`<html lang="fa" dir="rtl">`, "&lt;b&gt;Shop &amp; Co", "--petrol:#ffd400;--petrol-ink:#0b1416", "--petrol:#112233;--petrol-ink:#fff"} {
		if !strings.Contains(s, x) {
			t.Errorf("missing %s", x)
		}
	}
	if fmtTime(1700000000) != "2023-11-15 07:13" || dayStart(time.Unix(1700000000, 0)).Unix() != 1699974000 {
		t.Error("time zone: " + fmtTime(1700000000))
	}
	w.custom(url.Values{"name_card": {"Bank card"}, "currencies": {"usd jpy"}, "hook_header": {"X-Shop"}, "login_tries": {"3"}})
	if methodName("card") != "Bank card" || methodName("atlas") != "AtlasPay" || !validCurrency("JPY") || validCurrency("EUR") || look().Tries != 3 {
		t.Errorf("%+v", look())
	}
	w.typed("/help")
	w.waitTG("sendMessage", `\u0026lt;b\u0026gt;Shop \u0026amp; Co`)
	// a bad value changes nothing at all
	for k, v := range map[string]string{"color": "red;}", "timezone": "Mars/One", "dir": "up", "lang": "\"><", "currencies": "US", "hook_header": "X Y", "atlas_base": "ftp://x", "nodes_tron": "https://ok.example nope",
		"keep_receipts": "0", "session_days": "x", "login_tries": "1", "rate_url": "javascript:1"} {
		if m := w.custom(url.Values{"brand": {"Changed"}, k: {v}}); !strings.HasPrefix(m, "!") {
			t.Errorf("%s=%s was accepted", k, v)
		}
	}
	if look().Brand != "<b>Shop & Co" {
		t.Error("half a form was saved")
	}
	// a setting that is not on this page cannot be written through it
	w.custom(url.Values{"admin_pass": {"x"}, "bot_token": {"x"}})
	if w.a.store.Get("bot_token") != "1:T" {
		t.Error("foreign setting changed")
	}
	w.custom(url.Values{"do": {"reset"}})
	if look().Brand != "Armageddon Pay" || look().Zone.String() != "UTC" || look().Hook != "X-ArmPay" || w.a.store.Get("atlas_key") != "k" {
		t.Errorf("reset: %+v", look())
	}
}

func TestCustomCallbackHeader(t *testing.T) {
	got := make(chan http.Header, 9)
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Header }))
	defer s.Close()
	w := newWorld(t)
	w.custom(url.Values{"hook_header": {"X-Shop"}})
	w.pr.CallbackURL = s.URL
	_ = w.a.store.SaveProject(w.pr)
	p := w.pay("card", "100000", "IRT")
	_ = w.a.Approve(w.db(p["id"]).ID, 0, "x")
	select {
	case h := <-got:
		if h.Get("X-Shop-Signature") == "" || h.Get("X-ArmPay-Signature") != "" {
			t.Error(h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no callback")
	}
}

func TestOwnRateSource(t *testing.T) {
	w := newWorld(t)
	body := `{"data":[{"usd":{"price":"41,250.7"}}]}`
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { _, _ = rw.Write([]byte(body)) }))
	defer s.Close()
	if m := w.custom(url.Values{"rate_url": {s.URL}, "rate_path": {"data.0.usd.price"}}); m != ".Saved" {
		t.Fatal(m)
	}
	if err := w.a.rates.Refresh(); err != nil || w.a.store.Get("rate_last") != "41250" {
		t.Errorf("%v %s", err, w.a.store.Get("rate_last"))
	}
	for _, b := range []string{`{}`, `[]`, `{"data":[]}`, `{"data":[{"usd":{"price":"-"}}]}`, `x`, `{"data":[{"usd":{"price":5}}]}`} {
		body = b
		if w.a.rates.Refresh() == nil || w.a.store.Get("rate_last") != "41250" {
			t.Errorf("%s changed the rate", b)
		}
	}
}

func TestOwnFiles(t *testing.T) {
	w := newWorld(t)
	t.Cleanup(func() { textsNow.Store(nil) })
	put := func(f, s string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(w.a.custom, f)), 0o755)
		_ = os.WriteFile(filepath.Join(w.a.custom, f), []byte(s), 0o644)
	}
	put("static/app.css", "body{}")
	put("secret.txt", "secret")
	put("tpl/guide.html", `{{define "content"}}My own guide{{end}}`)
	put("tpl/log.html", `{{define "content"}}{{.Broken`)
	put("texts.json", `{"Settings":"Einstellungen","⏰ <b>Still waiting for you</b> (%d min)":"%s?","Nothing is waiting for you.":"Nichts offen","Sign out":"{{.X}}"}`)
	loadTexts(filepath.Join(w.a.custom, "texts.json"))
	if len(texts()) != 2 {
		t.Errorf("a text with other marks or code got in: %v", texts())
	}
	web := w.a.newWeb()
	if s := pageBody(web.guide, "/guide"); !strings.Contains(s, "My own guide") || !strings.Contains(s, "Einstellungen</a>") {
		t.Error("own page or text is not used")
	}
	if s := pageBody(web.logPage, "/log"); !strings.Contains(s, "Activity log") || !strings.Contains(s, "</html>") {
		t.Error("a broken own page must fall back to the built-in one")
	}
	h := web.routes()
	get := func(p string) string {
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, httptest.NewRequest("GET", p, nil))
		return rw.Body.String()
	}
	if get("/static/app.css") != "body{}" || !strings.Contains(get("/static/app.js"), "confirm") {
		t.Error("own static file")
	}
	for _, p := range []string{"/static/../secret.txt", "/static/..%2fsecret.txt", "/static/%2e%2e/secret.txt", "/static/..%5csecret.txt"} {
		if strings.Contains(get(p), "secret") && !strings.Contains(get(p), "href") {
			t.Errorf("%s leaked a file", p)
		}
	}
	w.typed("/pending")
	w.waitTG("sendMessage", "Nichts offen")
}

// Every listed text is replaced by «…»: all pages must still work, and what
// remains in English must be data, codes or the API guide.
func TestFullTranslation(t *testing.T) {
	w := newWorld(t)
	t.Cleanup(func() { textsNow.Store(nil) })
	p := w.pay("card", "150000", "IRT")
	w.receipt(p["id"], png, 200)
	m := map[string]string{}
	for _, s := range allTexts() {
		m[s] = "«" + s + "»"
	}
	if len(m) < 300 {
		t.Fatalf("only %d texts found", len(m))
	}
	for _, s := range []string{"Settings", "Waiting", "Approved", "Payments waiting for your decision", "✅ Approve", "📊 <b>Payments %s – %s</b>\n", "%s Toman", "just now"} {
		if m[s] == "" {
			t.Errorf("%q cannot be translated", s)
		}
	}
	b, _ := json.Marshal(m)
	f := filepath.Join(t.TempDir(), "texts.json")
	_ = os.WriteFile(f, b, 0o600)
	loadTexts(f)
	web := w.a.newWeb()
	for name, h := range map[string]http.HandlerFunc{"overview": web.overview, "payments": web.payments, "projects": web.projects, "cards": web.cards, "methods": web.methods, "reports": web.reports, "callbacks": web.callbacks,
		"log": web.logPage, "settings": web.settings, "customize": web.customize, "guide": web.guide, "login": web.login} {
		s := pageBody(h, "/"+name)
		if !strings.Contains(s, "</html>") || !strings.Contains(s, "«") {
			t.Errorf("%s is broken in another language", name)
		}
		if name == "guide" {
			continue
		}
		plain := regexp.MustCompile(`(?s)<(script|style|code|pre).*?</(script|style|code|pre)>|«[^»]*»|<[^>]*>`).ReplaceAllString(s, "|")
		for _, x := range regexp.MustCompile(`[A-Z][a-z]+ [a-z]+ [a-z]+[^|]*`).FindAllString(plain, -1) {
			t.Logf("%s: still English: %q", name, x)
		}
	}
	w.typed("/status")
	w.waitTG("sendMessage", "«⚙️ ")
}
