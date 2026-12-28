// Armageddon Pay: one payment service for many projects.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
)

var version = "dev"

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// extraCommands lets a file of your own add a command (an importer, for example):
// register its flags in init() and append a function here.
var extraCommands []func(*Store) (done bool, err error)

func main() {
	db := flag.String("db", env("ARMPAY_DB", "/data/armpay.db"), "database file")
	listen := flag.String("listen", env("ARMPAY_LISTEN", ":8095"), "address to listen on")
	crt := flag.String("cert", env("ARMPAY_CERT", ""), "certificate file; with it the service speaks HTTPS itself")
	key := flag.String("key", env("ARMPAY_KEY", ""), "private key of the certificate")
	setPass := flag.Bool("set-password", false, "read the panel password from stdin, save it and exit")
	setKV := flag.Bool("set", false, "read key=value settings from stdin, save them and exit")
	showTexts := flag.Bool("texts", false, "print every text of the panel and the bot as JSON (a start for custom/texts.json) and exit")
	addrs := flag.Bool("add-addresses", false, "read 'network address' lines from stdin, count them in the crypto balance and exit")
	flag.Parse()
	if *showTexts {
		printTexts()
		return
	}

	st, err := openStore(*db)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer st.Close()
	switch {
	case *setPass:
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if len(line) < 8 {
			log.Fatal("the password needs at least 8 characters")
		}
		if err := st.Set("admin_pass", hashPass(line)); err != nil {
			log.Fatal(err)
		}
		fmt.Println("password saved, check:", checkPass(st.Get("admin_pass"), line))
		return
	case *setKV:
		sc := bufio.NewScanner(os.Stdin)
		n := 0
		for sc.Scan() {
			k, v, ok := strings.Cut(sc.Text(), "=")
			if _, known := settingDefaults[k]; !ok || !known {
				log.Fatalf("unknown setting %q", k)
			}
			if err := st.Set(k, v); err != nil {
				log.Fatal(err)
			}
			n++
		}
		fmt.Println("settings saved:", n)
		return
	case *addrs:
		sc := bufio.NewScanner(os.Stdin)
		n := 0
		for sc.Scan() {
			f := strings.Fields(sc.Text())
			if len(f) != 2 {
				log.Fatal("each line must be: network address")
			}
			if err := checkAddr(f[0], f[1]); err != nil {
				log.Fatal(err)
			}
			if err := st.AddAddr(f[0], f[1], 0); err != nil {
				log.Fatal(err)
			}
			n++
		}
		fmt.Println("addresses:", n)
		return
	}
	for _, f := range extraCommands {
		if done, err := f(st); err != nil {
			log.Fatal(err)
		} else if done {
			return
		}
	}

	dir := filepath.Join(filepath.Dir(*db), "receipts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatal(err)
	}
	a := newApp(st, dir)
	a.trustProxy = os.Getenv("ARMPAY_TRUST_PROXY") == "1"
	if err := a.configureBot(); err != nil {
		log.Printf("bot: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a.startJobs(ctx)
	go a.runBot(ctx)
	srv := &http.Server{Addr: *listen, Handler: a.newWeb().routes(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("Armageddon Pay %s on %s, https: %v", version, *listen, *crt != "")
	if err := serve(srv, l, *crt, *key); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
