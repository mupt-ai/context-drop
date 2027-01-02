package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/storage"
	"contextdrop.dev/context-drop/server"
)

func listen() (net.Listener, string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	return l, "http://" + l.Addr().String()
}

func main() {
	org, origin := listen()
	issuer, issuerURL := listen()
	identities := map[string]string{"owner": "Alex Owner", "member": "Sam Member", "canceled": "Taylor Canceled"}
	oauth := http.NewServeMux()
	oauth.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		redirect := query.Get("redirect_uri")
		if redirect != origin+"/auth/google/callback" || query.Get("code_challenge_method") != "S256" {
			http.Error(w, "invalid fixture login", 400)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		for _, id := range []string{"owner", "member", "canceled"} {
			fmt.Fprintf(w, "<p><a href=%q>%s@example.invalid</a></p>", redirect+"?"+url.Values{"state": {query.Get("state")}, "code": {id}}.Encode(), id)
		}
	})
	oauth.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		id := r.FormValue("code")
		if identities[id] == "" {
			http.Error(w, "unknown fixture", 403)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"access_token": id})
	})
	oauth.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		for id, name := range identities {
			if r.Header.Get("Authorization") == "Bearer "+id {
				json.NewEncoder(w).Encode(map[string]any{"sub": "fixture-" + id, "email": id + "@example.invalid", "email_verified": true, "name": name})
				return
			}
		}
		http.Error(w, "unknown fixture", 403)
	})
	p := auth.GoogleLogin("fixture-client", "fixture-only")
	p.AuthURL, p.TokenURL, p.UserURL = issuerURL+"/authorize", issuerURL+"/token", issuerURL+"/userinfo"
	app, err := server.New(server.Config{PublicURL: origin, DatabaseURL: os.Args[1], OwnerEmail: "owner@example.invalid", Logins: []*auth.Login{p}})
	if err != nil {
		log.Fatal(err)
	}
	defer app.Close()
	orgHTTP, oauthHTTP := &http.Server{Handler: app}, &http.Server{Handler: oauth}
	defer orgHTTP.Close()
	defer oauthHTTP.Close()
	go orgHTTP.Serve(org)
	go oauthHTTP.Serve(issuer)
	json.NewEncoder(os.Stdout).Encode(map[string]string{"org": origin, "issuer": issuerURL, "agentsSchema": storage.SchemaName("org", "agents"), "machinesSchema": storage.SchemaName("org", "machines")})
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	<-signals
}
