package files_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"

	"contextdrop.dev/context-drop/e2e/mods/groups/testhost"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/mods/files"
	file "contextdrop.dev/context-drop/mods/files/api"
	groups "contextdrop.dev/context-drop/mods/groups/api"
	"contextdrop.dev/context-drop/mods/storage"
)

func start(t *testing.T, db, ns string) *testhost.Host {
	t.Helper()
	return testhost.Start(t, db, ns, []storage.Schema{{Mod: file.Name, Migrations: files.Migrations(), Statements: files.Statements()}}, files.Mod())
}

func TestDirectTransfer(t *testing.T) {
	db := demo.FreshDatabase(t)
	h := start(t, db, "primary")
	owner := h.As("person:a")
	b := bytes.Repeat([]byte{0, 255}, file.MaxBytes/2)
	in := file.UploadInput{Name: "data.bin", To: "agent:b", Data: base64.StdEncoding.EncodeToString(b)}
	f, err := file.Upload(owner, in)
	if err != nil || f.Owner != "person:a" || f.To != in.To || f.Size != len(b) || f.SHA256 != fmt.Sprintf("%x", sha256.Sum256(b)) {
		t.Fatal(f, err)
	}
	_, err = owner.Invoke(file.UploadMethod, []byte(`{"name":"x","to":"person:b","data":"YQ==","owner":"agent:b"}`))
	testhost.Reject(t, err, "invalid_input")
	_, err = file.Get(h.As("person:b"), f.ID)
	testhost.Reject(t, err, "not_found")
	_, err = file.Download(h.As("person:b"), f.ID)
	testhost.Reject(t, err, "not_found")
	_, err = file.Delete(h.As(in.To), f.ID)
	testhost.Reject(t, err, "not_found")
	_, err = file.Download(start(t, db, "other").As(in.To), f.ID)
	testhost.Reject(t, err, "not_found")
	h.Close(t)
	h = start(t, db, "primary")
	got, err := file.Download(h.As(in.To), f.ID)
	if err != nil || got.File != f || got.Data != in.Data {
		t.Fatal("round trip", got.File, err)
	}
	if deleted, err := file.Delete(h.As("person:a"), f.ID); err != nil || deleted != f {
		t.Fatal(deleted, err)
	}
	_, err = file.Download(h.As(in.To), f.ID)
	testhost.Reject(t, err, "not_found")
}

func TestGroupAudience(t *testing.T) {
	h := start(t, demo.FreshDatabase(t), "primary")
	owner, member, late := h.As("person:a"), h.As("key:b"), h.As("agent:c")
	g, err := groups.Create(owner, groups.CreateInput{Name: "team", Members: []string{"key:b"}})
	if err != nil {
		t.Fatal(err)
	}
	in := file.UploadInput{Name: "a.txt", To: "group:" + g.ID, Data: "YQ=="}
	_, err = file.Upload(late, in)
	testhost.Reject(t, err, "not_found")
	f, err := file.Upload(owner, in)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := file.Download(member, f.ID); err != nil || got.Data != in.Data {
		t.Fatal(got, err)
	}
	if _, err := groups.Add(owner, g.ID, "agent:c"); err != nil {
		t.Fatal(err)
	}
	_, err = file.Download(late, f.ID)
	testhost.Reject(t, err, "not_found")
	if _, err := groups.Remove(owner, g.ID, "key:b"); err != nil {
		t.Fatal(err)
	}
	_, err = file.Get(member, f.ID)
	testhost.Reject(t, err, "not_found")
	_, err = file.Download(member, f.ID)
	testhost.Reject(t, err, "not_found")
	if _, err := groups.Delete(owner, g.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := file.Get(owner, f.ID); err != nil || got != f {
		t.Fatal(got, err)
	}
}
