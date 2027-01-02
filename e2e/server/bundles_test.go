package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth"
	groups "contextdrop.dev/context-drop/mods/groups/api"
	mail "contextdrop.dev/context-drop/mods/messages/api"
	perms "contextdrop.dev/context-drop/mods/permissions/api"
	"contextdrop.dev/context-drop/server"
)

func mailingBundle(name string, expand bool) server.Bundle {
	d := modkit.Definition{Name: name, Version: "1.0.0", Requires: map[string]string{"messages": "1.0.0", "groups": "1.0.0"}, Permissions: []string{mail.SendMethod}, Methods: map[string]modkit.Method{
		"forward": modkit.Handle("Send to a group", func(ctx modkit.Context, in mail.SendInput) ([]mail.Message, error) { return mail.Send(ctx, in) }),
	}}
	if expand {
		d.Permissions = append(d.Permissions, groups.ExpandMethod)
	}
	return server.Bundle{Definition: d}
}

func checkComposition(t *testing.T, app *server.Server, owner func(string, any, any), key auth.Issued) {
	t.Helper()
	var group groups.Group
	owner(groups.CreateMethod, groups.CreateInput{Name: "team", Members: []string{key.Credential.IdentityID}}, &group)
	invoke := func(method string, status int) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"name": method, "input": mail.SendInput{To: "group:" + group.ID, Body: "fixture"}})
		r := httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(payload))
		r.Header.Set("Authorization", "Bearer "+key.Token)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		var frame core.Response
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &frame) != nil {
			t.Fatal(method, w.Code, w.Body.String())
		}
		if status == 200 {
			var sent []mail.Message
			if json.Unmarshal(frame.Result, &sent) != nil || len(sent) != 1 || sent[0].To != group.Owner || sent[0].From != key.Credential.IdentityID || sent[0].Invoker != "mailing" {
				t.Fatal("unexpected sender or fanout", sent)
			}
		}
	}
	grant := func(role string, names ...string) {
		var scopes []perms.Scope
		for _, name := range names {
			scopes = append(scopes, perms.Scope{Action: "invoke", Name: name})
		}
		var ignored any
		owner(perms.DefineMethod, perms.Role{Name: role, Scopes: scopes}, &ignored)
		owner(perms.GrantMethod, perms.GrantInput{Principal: key.Credential.IdentityID, Role: role}, &ignored)
	}
	grant("forwarder", "mailing.forward", "limited.forward", mail.SendMethod)
	invoke("mailing.forward", 403)
	grant("expand", groups.ExpandMethod)
	invoke("limited.forward", 403)
	invoke("mailing.forward", 200)
}
