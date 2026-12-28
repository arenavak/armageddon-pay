package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	_ "time/tzdata"
)

// Everything an owner can change without touching the code:
//   - the Customize page of the panel (settings, applied at once)
//   - the folder "custom" next to the database (read at start):
//     texts.json      other words or another language for pages and bot messages
//     tpl/*.html      own versions of single pages
//     static/*        own app.css, icon.svg, font …

// ---------- settings of the Customize page ----------

type Look struct {
	Brand, Lang, Dir, Hook   string
	Light, Dark              string
	Zone                     *time.Location
	Names                    map[string]string
	Currencies               []string
	Atlas, Ton               string
	Tron, Bsc                []string
	RateSrc                  []string
	RateURL, RatePath        string
	KeepDays, Session, Tries int64
}

var lookNow atomic.Pointer[Look]

func look() *Look {
	if l := lookNow.Load(); l != nil {
		return l
	}
	return &Look{Brand: "Armageddon Pay", Zone: time.UTC, Hook: "X-ArmPay", KeepDays: 365, Session: 7, Tries: 8}
}

func words(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func orList(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

func (a *App) applyLook() {
	g := a.store.Get
	l := &Look{Brand: g("brand"), Lang: g("lang"), Dir: g("dir"), Hook: g("hook_header"), Light: g("color"), Dark: g("color_dark"), Names: map[string]string{}, Currencies: words(g("currencies")),
		Atlas: g("atlas_base"), Ton: g("nodes_ton"), Tron: words(g("nodes_tron")), Bsc: words(g("nodes_bsc")), RateSrc: words(g("rate_sources")), RateURL: g("rate_url"), RatePath: g("rate_path"),
		KeepDays: a.store.GetInt("keep_receipts"), Session: a.store.GetInt("session_days"), Tries: a.store.GetInt("login_tries")}
	var err error
	if l.Zone, err = time.LoadLocation(g("timezone")); err != nil {
		log.Printf("time zone: %v", err)
		l.Zone = time.UTC
	}
	for _, m := range allMethods {
		l.Names[m] = g("name_" + m)
	}
	lookNow.Store(l)
}

func zone() *time.Location { return look().Zone }

var (
	hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	curCode  = regexp.MustCompile(`^[A-Z]{3,5}$`)
	hookName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{1,30}$`)
	langCode = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8})?$`)
)

// theme turns the two main colours into the variables of app.css.
func theme() template.CSS {
	l := look()
	one := func(c string) string {
		if !hexColor.MatchString(c) {
			return ""
		}
		n, _ := strconv.ParseUint(c[1:], 16, 32)
		lin := func(v uint64) float64 { return math.Pow(float64(v&255)/255, 2.2) }
		ink := "#fff"
		if 0.2126*lin(n>>16)+0.7152*lin(n>>8)+0.0722*lin(n) > 0.18 {
			ink = "#0b1416"
		}
		return ":root{--petrol:" + c + ";--petrol-ink:" + ink + ";--wash:color-mix(in srgb," + c + " 15%,var(--sheet))}"
	}
	s := one(l.Light)
	if d := one(l.Dark); d != "" {
		s += "@media (prefers-color-scheme:dark){" + d + "}"
	}
	return template.CSS(s)
}

var customKeys = []string{"brand", "lang", "dir", "color", "color_dark", "timezone", "currencies", "name_atlas", "name_card", "name_crypto", "name_tronado",
	"atlas_base", "nodes_tron", "nodes_bsc", "nodes_ton", "rate_sources", "rate_url", "rate_path", "keep_receipts", "session_days", "login_tries", "hook_header"}

func checkCustom(k, v string) error {
	num := func(lo, hi int64) error {
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n < lo || n > hi {
			return fmt.Errorf("%s must be a number from %d to %d", strings.ReplaceAll(k, "_", " "), lo, hi)
		}
		return nil
	}
	isURL := func(s string) bool {
		u, err := url.Parse(s)
		return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
	}
	switch k {
	case "brand":
		if v == "" || len([]rune(v)) > 40 {
			return errors.New("the name needs 1 to 40 characters")
		}
	case "lang":
		if !langCode.MatchString(v) {
			return errors.New("the language is a code such as en, fa or ru")
		}
	case "dir":
		if v != "ltr" && v != "rtl" {
			return errors.New("the writing direction is ltr or rtl")
		}
	case "color", "color_dark":
		if !hexColor.MatchString(v) {
			return errors.New("a colour looks like #0b5a63")
		}
	case "timezone":
		if _, err := time.LoadLocation(v); err != nil || v == "" || v == "Local" {
			return errors.New("unknown time zone, use a name such as Europe/Berlin or UTC")
		}
	case "currencies":
		if len(words(v)) == 0 {
			return errors.New("keep at least one currency")
		}
		for _, c := range words(v) {
			if !curCode.MatchString(c) {
				return fmt.Errorf("%q is not a currency code", c)
			}
		}
	case "hook_header":
		if !hookName.MatchString(v) {
			return errors.New("the header start may have only letters, digits and dashes")
		}
	case "rate_sources":
		for _, s := range words(v) {
			if _, ok := rateSources[s]; !ok {
				return fmt.Errorf("unknown rate source %q", s)
			}
		}
	case "atlas_base", "nodes_tron", "nodes_bsc", "nodes_ton", "rate_url":
		for _, u := range words(v) {
			if !isURL(u) {
				return fmt.Errorf("%q is not a web address", u)
			}
		}
	case "keep_receipts":
		return num(1, 36500)
	case "session_days":
		return num(1, 365)
	case "login_tries":
		return num(3, 100)
	}
	return nil
}

func (w *Web) customize(rw http.ResponseWriter, r *http.Request) {
	st := w.app.store
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		vals := map[string]string{}
		var err error
		for _, k := range customKeys {
			if _, sent := r.Form[k]; !sent && !(k == "rate_sources" && r.Form.Has("rate_url")) {
				continue
			}
			v := strings.TrimSpace(strings.Join(r.Form[k], ","))
			if k == "currencies" {
				v = strings.ToUpper(v)
			}
			if k == "atlas_base" || k == "nodes_ton" {
				v = strings.TrimRight(v, "/")
			}
			if err = checkCustom(k, v); err != nil {
				break
			}
			vals[k] = v
		}
		if r.FormValue("do") == "reset" {
			err, vals = nil, map[string]string{}
			for _, k := range customKeys {
				vals[k] = settingDefaults[k]
			}
		}
		if err == nil { // all or nothing
			for k, v := range vals {
				if err = st.Set(k, v); err != nil {
					break
				}
			}
			w.app.applyLook()
			st.AddEvent(0, 0, "settings", "Customize: saved", "Panel")
		}
		w.back(rw, r, "/customize", "Saved", err)
		return
	}
	s, src := map[string]string{}, map[string]bool{}
	for _, k := range customKeys {
		s[k] = st.Get(k)
	}
	for _, x := range words(s["rate_sources"]) {
		src[x] = true
	}
	w.render(rw, r, "customize", "Customize", map[string]any{"S": s, "Src": src, "Sources": []string{"wallex", "nobitex", "bitpin"},
		"Def":     map[string]string{"atlas_base": atlasBase, "nodes_tron": strings.Join(tronRPC, " "), "nodes_bsc": strings.Join(bscRPC, " "), "nodes_ton": tonAPI},
		"Methods": allMethods, "Std": stdNames, "Folder": w.app.custom, "Texts": len(texts())})
}

// ---------- own dollar rate source ----------

// fetchCustom reads a number out of any JSON answer: "data.usd.price" or "0.price".
func fetchCustom() (int64, error) {
	var j any
	if err := getJSON(look().RateURL, &j); err != nil {
		return 0, err
	}
	for _, k := range strings.Split(look().RatePath, ".") {
		switch x := j.(type) {
		case map[string]any:
			j = x[k]
		case []any:
			i, err := strconv.Atoi(k)
			if err != nil || i < 0 || i >= len(x) {
				return 0, fmt.Errorf("nothing at %q", k)
			}
			j = x[i]
		default:
			if k != "" {
				return 0, fmt.Errorf("nothing at %q", k)
			}
		}
	}
	switch x := j.(type) {
	case float64:
		return int64(x), nil
	case string:
		f, err := strconv.ParseFloat(strings.ReplaceAll(x, ",", ""), 64)
		return int64(f), err
	}
	return 0, errors.New("no number there")
}

// ---------- texts.json ----------

var textsNow atomic.Pointer[map[string]string]

func texts() map[string]string {
	if m := textsNow.Load(); m != nil {
		return *m
	}
	return nil
}

// T gives the owner's version of a text, or the text itself.
func T(s string) string {
	if v := texts()[s]; v != "" {
		return v
	}
	return s
}

var verbs = regexp.MustCompile(`%[-+0-9.]*[a-zA-Z%]`)

// loadTexts drops entries that would break a message: other %-marks than the
// original, or template code.
func loadTexts(file string) {
	m := map[string]string{}
	defer func() { textsNow.Store(&m) }()
	b, err := os.ReadFile(file)
	if err != nil {
		return
	}
	var in map[string]string
	if err := json.Unmarshal(b, &in); err != nil {
		log.Printf("texts.json: %v", err)
		return
	}
	for k, v := range in {
		if v == "" || v == k {
			continue
		}
		if fmt.Sprint(verbs.FindAllString(k, -1)) != fmt.Sprint(verbs.FindAllString(v, -1)) || strings.Contains(v, "{{") {
			log.Printf("texts.json: %.60q is left out, its %%-marks must stay the same and in the same order", k)
			continue
		}
		m[k] = v
	}
}

var (
	pieces  = regexp.MustCompile(`(?s)<script.*?</script>|<style.*?</style>|<(?:pre|code)\b.*?</(?:pre|code)>|\{\{.*?\}\}|<(?:\{\{.*?\}\}|"(?:\{\{.*?\}\}|[^"{])*"|[^>"{])*>`)
	letters = regexp.MustCompile(`[A-Za-z]{2}`)
)

// eachText calls fn for every readable piece of a page and puts in its answer.
func eachText(src string, fn func(string) string) string {
	var b strings.Builder
	put := func(s string) {
		if t := strings.TrimSpace(s); letters.MatchString(t) {
			s = strings.Replace(s, t, fn(t), 1)
		}
		b.WriteString(s)
	}
	at := 0
	for _, m := range pieces.FindAllStringIndex(src, -1) {
		put(src[at:m[0]])
		b.WriteString(src[m[0]:m[1]])
		at = m[1]
	}
	put(src[at:])
	return b.String()
}

func translatePage(src string) string {
	if len(texts()) == 0 {
		return src
	}
	return eachText(src, func(t string) string {
		if v := texts()[html.UnescapeString(t)]; v != "" {
			return html.EscapeString(v)
		}
		return t
	})
}

//go:embed api.go atlas.go balances.go bot.go core.go custom.go gateways.go jobs.go money.go pages.go web.go
var source embed.FS

var (
	literal = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	notText = regexp.MustCompile(`log\.|apiFail|APIError|Exec\(|Query|Header|json:|regexp|HandleFunc|^\s*//|^import|SELECT|UPDATE|INSERT|WHERE`)
	oneWord = regexp.MustCompile(`^[A-Z][a-z]+$`)
)

// allTexts lists what texts.json can change: "armpay -texts" prints it.
func allTexts() []string {
	set := map[string]bool{}
	for _, p := range append([]string{"layout"}, pageNames...) {
		b, _ := tplFS.ReadFile("tpl/" + p + ".html")
		eachText(string(b), func(t string) string { set[html.UnescapeString(t)] = true; return t })
	}
	files, _ := source.ReadDir(".")
	for _, f := range files {
		b, _ := source.ReadFile(f.Name())
		for _, line := range strings.Split(string(b), "\n") {
			if notText.MatchString(line) {
				continue
			}
			for _, q := range literal.FindAllString(line, -1) {
				s, err := strconv.Unquote(q)
				plain := strings.TrimSpace(verbs.ReplaceAllString(stripTags(s), ""))
				if err == nil && (oneWord.MatchString(s) || strings.Contains(strings.TrimSpace(s), " ") && letters.MatchString(plain)) {
					set[s] = true
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func printTexts() {
	m := map[string]string{}
	for _, s := range allTexts() {
		m[s] = ""
	}
	e := json.NewEncoder(os.Stdout)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	_ = e.Encode(m)
}

// ---------- own pages and files ----------

// page builds one page: the owner's file when there is a good one, else ours.
func (a *App) page(name string, funcs template.FuncMap) *template.Template {
	build := func(own bool) (*template.Template, error) {
		t := template.New("").Funcs(funcs)
		for _, f := range []string{"layout.html", name + ".html"} {
			b, err := tplFS.ReadFile("tpl/" + f)
			if own {
				if c, e := os.ReadFile(filepath.Join(a.custom, "tpl", f)); e == nil {
					b = c
				}
			}
			if err != nil {
				return nil, err
			}
			if _, err := t.Parse(translatePage(string(b))); err != nil {
				return nil, err
			}
		}
		return t, nil
	}
	t, err := build(true)
	if err != nil {
		log.Printf("own page %s: %v, using the built-in one", name, err)
		t = template.Must(build(false))
	}
	return t
}

func (a *App) static(rw http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Path)
	f := filepath.Join(a.custom, "static", name)
	if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() && r.URL.Path == "/static/"+name {
		rw.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(rw, r, f)
		return
	}
	rw.Header().Set("Cache-Control", "public, max-age=604800")
	http.FileServer(http.FS(staticFS)).ServeHTTP(rw, r)
}
