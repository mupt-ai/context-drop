// Thingus Desktop opens a short-lived, local-only control panel for cdrop.
// Discord, the hosted web console and other computers cannot call into it.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"time"
)

//go:embed web/*
var assets embed.FS

type panel struct {
	run     command
	pick    func(context.Context) (string, error)
	install func(context.Context) error
	join    func(context.Context, string, func(approval)) error
	close   context.CancelFunc
	mu      sync.Mutex
	picked  string
	account string
	windows bool
}

func (p *panel) handle(ctx context.Context, op string, change change) (any, error) {
	if !p.mu.TryLock() {
		return nil, errors.New("Another step is still running.")
	}
	defer p.mu.Unlock()
	if p.windows {
		if p.account == "" {
			if op == "state" {
				return map[string]string{"state": "ubuntu", "suggestion": suggestedUser()}, nil
			}
			if op != "ubuntu" || !validAccount(ctx, change.Account) {
				return nil, errUbuntu
			}
			p.account = change.Account
			return "Using Ubuntu as " + p.account + ".", nil
		}
		ctx = context.WithValue(ctx, ubuntuUser{}, p.account)
	}
	switch op {
	case "state":
		return p.run.snapshot(ctx)
	case "folder":
		p.picked = ""
		dir, err := p.pick(ctx)
		if err != nil {
			return nil, err
		}
		p.picked = dir
		return dir, nil
	case "apply":
		result, err := p.run.apply(ctx, change, p.picked)
		if err == nil {
			p.picked = ""
		}
		return result, err
	case "install":
		if _, err := p.run.shares(ctx); !errors.Is(err, errMissing) {
			return nil, errStale
		}
		if err := p.install(ctx); err != nil {
			return nil, err
		}
		return "Installed. Now connect this computer.", nil
	default:
		return nil, errors.New("Unknown action.")
	}
}

func (p *panel) serve(address string) http.Handler {
	web, _ := fs.Sub(assets, "web")
	files := http.FileServer(http.FS(web))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; object-src 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Host != address {
			http.Error(w, "Open the local Thingus window.", 403)
			return
		}
		if r.Method == "GET" {
			files.ServeHTTP(w, r)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/action" || r.Header.Get("Origin") != "http://"+address || r.Header.Get("X-Thingus") != "local" {
			http.Error(w, "Use the local Thingus window.", 403)
			return
		}
		var req struct {
			Action string `json:"action"`
			Change change `json:"change"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req) != nil {
			http.Error(w, "Invalid request.", 400)
			return
		}
		if req.Action == "quit" {
			w.WriteHeader(204)
			p.close()
			return
		}
		timeout := 25 * time.Second
		if req.Action == "join" {
			p.connect(w, r, req.Change.Accept)
			return
		}
		if req.Action == "folder" {
			timeout = 3 * time.Minute
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		value, err := p.handle(ctx, req.Action, req.Change)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"value": value, "platform": runtime.GOOS})
	})
}

func main() {
	headless := flag.Bool("no-open", false, "print the local address without opening a browser")
	flag.Parse()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	p := panel{windows: runtime.GOOS == "windows", run: runCLI, pick: pickFolder, install: installCLI, join: joinWorkspace, close: cancel}
	addr := l.Addr().String()
	s := http.Server{Handler: p.serve(addr), BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
		case <-time.After(time.Hour):
			cancel()
		}
		end, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		s.Shutdown(end)
	}()
	target := "http://" + addr + "/"
	fmt.Println(target)
	if !*headless {
		go func() {
			if err := openWindow(target); err != nil {
				fmt.Fprintln(os.Stderr, "Open the address above in your browser.")
			}
		}()
	}
	if err := s.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	// Serve returns as soon as Shutdown closes the listener. Keep the
	// process alive until the browser has received the Quit response.
	<-stopped
}
