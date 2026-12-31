package cli

import (
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// `hire app` says what each place did with the hire's app, and opens only the links that still need a person.
func TestAppSaysWhatEachPlaceDidAndOpensWhatNeedsApproving(t *testing.T) {
	var opened []string
	oldOpen := openBrowser
	openBrowser = func(link string) error {
		opened = append(opened, link)
		return nil
	}
	t.Cleanup(func() { openBrowser = oldOpen })

	srv := newAgentsServer(t, hireapi.List{})
	srv.hireApps = []hireapi.HireApp{
		{Kind: "chat", Title: "TeamChat", Name: "ops", Made: true, InstallURL: "https://chat.example/approve/ops"},
		{Kind: "desk", Title: "HelpDesk", Name: "ops"},
		{Kind: "pager", Title: "Pager", Setup: "cdrop pager setup"},
		{Kind: "mail", Title: "Mail", Failed: "Mail made no app: its token expired"},
	}
	out, err := srv.run(t, &scripted{}, "app", "ops", "--on", "chat")
	requiretest.NoError(t, err)
	requiretest.That(t, slices.Equal(srv.appAsked, []hireapi.AppRequest{{Name: "ops", On: "chat"}}), "asked %+v", srv.appAsked)
	for _, want := range []string{
		"Made ops on TeamChat.", "Approve ops on TeamChat:\nhttps://chat.example/approve/ops",
		"ops is installed on HelpDesk.",
		"Pager can't make ops an app yet: run `cdrop pager setup` first.",
		"Mail: Mail made no app: its token expired.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !slices.Equal(opened, []string{"https://chat.example/approve/ops"}) {
		t.Fatalf("opened %v, want only the app that needs approving", opened)
	}

	opened = nil
	srv.hireApps = []hireapi.HireApp{{Kind: "chat", Title: "TeamChat", Name: "ops", InstallURL: "https://chat.example/approve/ops"}}
	if out, err = srv.run(t, &scripted{}, "app", "ops", "--no-open"); err != nil || !strings.Contains(out, "Approve ops on TeamChat:") || len(opened) != 0 {
		t.Fatalf("--no-open: %v, opened %v\n%s", err, opened, out)
	}

	srv.hireApps = []hireapi.HireApp{{Kind: "chat", Title: "TeamChat", Name: "ops", Removed: true}}
	if out, err = srv.run(t, &scripted{}, "app", "ops", "--remove"); err != nil || !strings.Contains(out, "Removed ops from TeamChat.") || !srv.appAsked[len(srv.appAsked)-1].Remove {
		t.Fatalf("--remove: %v\n%s", err, out)
	}
	srv.hireApps = nil
	if out, err = srv.run(t, &scripted{}, "app", "ops", "--remove"); err != nil || !strings.Contains(out, "ops has no app to remove.") {
		t.Fatalf("--remove with none: %v\n%s", err, out)
	}
}
