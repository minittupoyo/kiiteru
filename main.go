package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
		log.Fatalf("%s must be a non-negative integer, got %q", k, v)
	}
	return def
}

func main() {
	dbPath := env("KIITERU_DB", "kiiteru.db")
	addr := flag.String("addr", env("KIITERU_ADDR", ":8080"), "listen address")
	flag.Parse()

	store, err := OpenStore(dbPath)
	if err != nil {
		log.Fatal(err)
	}

	// Subcommand: kiiteru adduser NAME  -> prints the user's token.
	if args := flag.Args(); len(args) == 2 && args[0] == "adduser" {
		tok := newToken()
		if err := store.CreateUser(args[1], tok, time.Now().Unix()); err != nil {
			log.Fatal(err)
		}
		fmt.Println(tok)
		return
	}

	// Subcommand: kiiteru rename OLD NEW -> rename a local user (e.g. to match a MusicBrainz username).
	if args := flag.Args(); len(args) == 3 && args[0] == "rename" {
		if err := store.RenameUser(args[1], args[2]); err != nil {
			log.Fatal(err)
		}
		fmt.Println("ok")
		return
	}

	ua := env("KIITERU_MB_UA", "kiiteru/0.1 ( set KIITERU_MB_UA to your contact URL or email )")
	mb := NewMBResolver(store, env("KIITERU_MB_URL", "https://musicbrainz.org"), ua)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mb.lbToken = os.Getenv("LB_TOKEN")
	if mb.lbToken != "" {
		log.Println("ListenBrainz metadata lookup: on")
	} else {
		log.Println("ListenBrainz metadata lookup: off (set LB_TOKEN to enable)")
	}
	mb.art = newArtworkFinder(os.Getenv("KIITERU_ITUNES") != "off", env("KIITERU_ITUNES_COUNTRY", "JP"))
	go mb.Run(ctx)
	go mb.RunArtwork(ctx)

	api := NewAPI(store, mb)
	login, err := NewLogin(store, os.Getenv("MB_OAUTH_CLIENT_ID"), os.Getenv("MB_OAUTH_CLIENT_SECRET"),
		os.Getenv("KIITERU_BASE_URL"), os.Getenv("KIITERU_SIGNUP") == "open")
	if err != nil {
		log.Fatal(err)
	}
	if sc := os.Getenv("KIITERU_OAUTH_SCOPE"); sc != "" {
		login.scope = sc
	}
	api.login = login
	api.dataDir = filepath.Dir(dbPath)
	if old, _ := filepath.Glob(filepath.Join(api.dataDir, "import-*.part")); len(old) > 0 {
		for _, f := range old {
			os.Remove(f)
		}
	}
	api.maxImportBytes = int64(envInt("KIITERU_IMPORT_MAX_MB", 100)) << 20
	api.lim.DailyListens = envInt("KIITERU_DAILY_LIMIT", api.lim.DailyListens)
	api.lim.MBQueuePerUser = envInt("KIITERU_MB_QUEUE_PER_USER", api.lim.MBQueuePerUser)
	login.maxUsers = envInt("KIITERU_MAX_USERS", 0)
	if !login.enabled() {
		log.Println("MusicBrainz login disabled: set MB_OAUTH_CLIENT_ID, MB_OAUTH_CLIENT_SECRET and KIITERU_BASE_URL")
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           api.Routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sc, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		srv.Shutdown(sc)
	}()
	log.Println("listening on", *addr)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
