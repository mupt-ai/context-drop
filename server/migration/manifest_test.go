package migration

import (
	"strings"
	"testing"
)

func TestReviewedSnapshot(t *testing.T) {
	const source = `{"org":"fixture","version":2,
 "excluded":{"groups":0,"messages":0,"hires":0,"hire_log_entries":0},
 "domains":{
 "people":[{"org":"fixture","id":"u_00112233445566778899aabb","email":"ada@example.org","name":"Ada","created_at":"2025-01-01T00:00:00Z"}],
 "groups":[{"org":"fixture","id":"group_00112233445566778899aabb","name":"ops","owner":"u_00112233445566778899aabb","members":["u_00112233445566778899aabb"]}],
 "messages":[{"org":"fixture","id":"1111111111111111111111111111111111111111","sender":"u_00112233445566778899aabb","recipient":"u_00112233445566778899aabb","body":"test","at":10,"read_at":11}],
 "hires":[{"org":"fixture","session":"pi-11111111","owner":"u_00112233445566778899aabb","name":"tester","model":"demo","instructions":"test","approve_empty_memory":true,"memory":""}]
 }}`
	validate := func(raw string) error {
		m, err := parse(strings.NewReader(raw), "fixture")
		if err != nil {
			return err
		}
		_, err = m.batches()
		return err
	}
	if err := validate(source); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`{"grant":{}}`, `{"entries":[{"key_sealed":"excluded"}]}`, `{"entries":[{"data":"excluded"}]}`} {
		raw := strings.Replace(source, `"groups":[`, `"journals":[`+field+`],"groups":[`, 1)
		if _, err := parse(strings.NewReader(raw), "fixture"); err == nil {
			t.Fatal("unsupported journal field decoded")
		}
	}
	for _, tc := range []struct{ name, old, new string }{
		{"unreviewed reset", `"approve_empty_memory":true,`, ``},
		{"ambiguous approval", `"memory":""`, `"memory":"reviewed"`},
		{"v1", `"version":2`, `"version":1`},
		{"missing count", `,"hire_log_entries":0`, ``},
		{"unknown field", `"memory":""`, `"key_sealed":"excluded"`},
		{"folded duplicate", `"version":2`, `"version":2,"verſion":2`},
		{"duplicate key", `"memory":""`, `"memory":"","Memory":""`},
		{"oversized memory", `"approve_empty_memory":true,"memory":""`, `"memory":"` + strings.Repeat("x", 65537) + `"`},
		{"foreign hire", `"fixture","session"`, `"other","session"`},
		{"foreign message", `"fixture","id":"111`, `"other","id":"111`},
		{"foreign group", `"fixture","id":"group`, `"other","id":"group`},
		{"unknown recipient", `"recipient":"u_0`, `"recipient":"u_9`},
		{"read before send", `"read_at":11`, `"read_at":9`},
		{"duplicate member", `"members":[`, `"members":["u_00112233445566778899aabb",`},
		{"unknown owner", `"owner":"u_0`, `"owner":"u_9`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validate(strings.Replace(source, tc.old, tc.new, 1)); err == nil {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
}

func TestJournalMapping(t *testing.T) {
	const person = "u_00112233445566778899aabb"
	const session = "pi-11111111"
	m := Manifest{Org: "fixture"}
	m.Domains.Hires = []Hire{{Session: session, SourceName: "ops"}}
	principals := map[string]string{person: "person:" + PersonID(m.Org, person)}
	for name, change := range map[string]func(*Journal){
		"foreign":           func(j *Journal) { j.Org = "other" },
		"unknown":           func(j *Journal) { j.Session = "pi-22222222" },
		"alias":             func(j *Journal) { j.SourceName = "new-name" },
		"unscoped":          func(j *Journal) { j.Scope = "" },
		"invalid scope":     func(j *Journal) { j.Scope = strings.Repeat("z", 64) },
		"missing principal": func(j *Journal) { j.Principal = "" },
		"unknown principal": func(j *Journal) { j.Principal = "ops" },
		"missing entries":   func(j *Journal) { j.Entries = nil },
		"out of order":      func(j *Journal) { j.Entries[1].Seq = 1 },
		"duplicate id":      func(j *Journal) { j.Entries[1].ID = j.Entries[0].ID },
		"empty text":        func(j *Journal) { j.Entries[0].Text = " " },
	} {
		t.Run(name, func(t *testing.T) {
			m.Domains.Journals = []Journal{{Org: m.Org, Session: session, SourceName: "ops", Scope: strings.Repeat("a", 64), Principal: person, Entries: []JournalEntry{
				{2, "12345678-1234-4234-8234-123456789abc", "one"},
				{5, "12345678-1234-4234-8234-123456789abd", "two"},
			}}}
			if _, err := m.journals(principals); err != nil {
				t.Fatal(err)
			}
			change(&m.Domains.Journals[0])
			if _, err := m.journals(principals); err == nil {
				t.Fatal("invalid journal mapping accepted")
			}
		})
	}
}
