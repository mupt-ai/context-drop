package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"

	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/storage"
	"contextdrop.dev/context-drop/server"
)

type transport struct{}

func (transport) RoundTrip(r *http.Request) (*http.Response, error) {
	var data map[string]any
	switch r.URL.Path {
	case "/token":
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		data = map[string]any{"access_token": r.Form.Get("code")}
	case "/v1/userinfo":
		subject := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subject != "ada" && subject != "bob" {
			return nil, fmt.Errorf("unexpected synthetic identity")
		}
		data = map[string]any{"sub": subject, "name": subject, "email": subject + "@example.test", "email_verified": true}
	default:
		return nil, fmt.Errorf("fixture denies outbound HTTP")
	}
	raw, _ := json.Marshal(data)
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
}

const ada = "11111111-1111-4111-8111-111111111111"
const bob = "22222222-2222-4222-8222-222222222222"

func seed(dsn, tenant string) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		panic(err)
	}
	defer conn.Close(ctx)
	exec := func(mod, stmt string, args ...any) {
		_, err := conn.Exec(ctx, fmt.Sprintf(stmt, storage.SchemaName("org", mod)), args...)
		if err != nil {
			panic(err)
		}
	}
	for i, user := range []string{"ada", "bob"} {
		id := []string{ada, bob}[i]
		exec("people", "INSERT INTO %s.people(id,name,email) VALUES($1,$2,$3)", id, user, user+"@example.test")
		exec("auth", "INSERT INTO %s.accounts(person_id,email,google,owner) VALUES($1,$2,$3,$4)", id, user+"@example.test", user, i == 0)
	}
	for i, name := range []string{"Desk", "Laptop"} {
		id := fmt.Sprintf("%d-3333-4333-8333-%012d", 33333333+11111111*i, i+1)
		exec("machines", "INSERT INTO %s.machines(id,owner_id,name) VALUES($1,$2,$3)", id, ada, name)
		exec("agents", "INSERT INTO %s.agents(person_id,machine_id,kind,name,launch,state,id,updated_at) VALUES($1,$2,'pi',$3,'{}','stopped',$4,'2026-06-01T09:00:00Z')", "person:"+ada, "machine:"+id, tenant+" "+name+" Snapshot", fmt.Sprintf("agent:%08d-fixture", i+1))
	}
}
func main() {
	for _, tenant := range []string{"red", "blue"} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			panic(err)
		}
		origin := "http://" + listener.Addr().String()
		login := auth.GoogleLogin("fixture-id", "fixture-not-a-secret")
		login.AuthURL = origin + "/fixture-provider"
		login.TokenURL = origin + "/token"
		login.UserURL = origin + "/v1/userinfo"
		login.Transport = transport{}
		dsn := "postgres://fixture@/" + tenant + "?host=" + os.Args[1] + "&port=5432&sslmode=disable"
		app, err := server.New(server.Config{PublicURL: origin, DatabaseURL: dsn, OwnerEmail: "ada@example.test", Logins: []*auth.Login{login}})
		if err != nil {
			panic(err)
		}
		seed(dsn, tenant)
		go http.Serve(listener, app)
		fmt.Println(origin)
	}
	select {}
}
