package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const current = `{"machine":"edit-pc","org":"hilltop","folders":["/studio/Old"]}`
const local = `[
{"id":"cx-ab","agent":"codex","app":"codex-desktop","cwd":"/studio/Edit","name":"sensitive","network":""},
{"id":"cc-22","agent":"claude","cwd":"/studio","network":"added"},
{"id":"cc-44","agent":"claude","cwd":"/studio/Old","network":"folder"},
{"id":"cc-66","agent":"claude","network":"all"},
{"id":"--all","agent":"agy","network":""}
]`
const persistent = `{"agents":[{"name":"editor","agent":"agent-editor/p1","tools":["start_agent"],"prompt":"sensitive"},{"name":"other","agent":"agent-other/p2","tools":[]} ]}`

func stub(calls *[][]string) command {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if calls != nil {
			*calls = append(*calls, slices.Clone(args))
		}
		switch strings.Join(args, " ") {
		case "share --json":
			return []byte(current), nil
		case "list --local --all --top-level --json":
			return []byte(local), nil
		case "machines --json":
			return []byte(`[{"name":"edit-pc","online":true,"accept":"mine"}]`), nil
		case "agent list --json":
			return []byte(persistent), nil
		default:
			return []byte("saved\n"), nil
		}
	}
}

func TestChangesUseReviewedIdentifiers(t *testing.T) {
	for _, tt := range []struct {
		kind, target, folder string
		want                 []string
	}{
		{"share-session", "cx-ab", "/studio/Edit", []string{"share", "cx-ab"}},
		{"unshare-session", "cc-22", "/studio", []string{"unshare", "cc-22"}},
		{"share-folder", "", "/studio/New folder", []string{"share", "/studio/New folder"}},
		{"unshare-folder", "", "/studio/Old", []string{"unshare", "/studio/Old"}},
		{"allow-start", "agent-editor/p1", "/studio/New folder", []string{"agent", "start-here", "editor", "/studio/New folder", "--no-args"}},
		{"revoke-start", "agent-other/p2", "", []string{"agent", "start-here", "other", "--off"}},
		{"allow-start", "agent-other/p2", "/studio/New folder", nil},
		{"allow-start", "agent-editor/replacement", "/studio/New folder", nil},
		{"allow-start", "agent-editor/p1", "/studio/Elsewhere", nil},
		{"unshare-session", "cc-44", "/studio/Old", nil},
		{"unshare-session", "cc-66", "", nil},
		{"share-session", "--all", "", nil},
		{"share-session", "cx-ab", "/studio/Changed", nil},
		{"share-folder", "", "/studio/Old", nil},
		{"unshare-folder", "", "/studio/Unknown", nil},
		{"share-folder", "", "", nil},
		{"reset", "*", "/", nil},
	} {
		t.Run(tt.kind+"/"+tt.target, func(t *testing.T) {
			var calls [][]string
			ch := change{identity: identity{"hilltop", "edit-pc"}, Kind: tt.kind, Target: tt.target, Folder: tt.folder}
			got, err := stub(&calls).apply(t.Context(), ch, "/studio/New folder")
			if tt.want == nil {
				if !errors.Is(err, errStale) {
					t.Fatalf("expected stale, got %q %v", got, err)
				}
				for _, call := range calls {
					if !slices.Contains(call, "--json") {
						t.Fatalf("unexpected mutation %q", call)
					}
				}
				return
			}
			if err != nil || got != "saved" || !reflect.DeepEqual(calls[len(calls)-1], tt.want) {
				t.Fatalf("received %q %v, calls %q", got, err, calls)
			}
		})
	}
}

func TestRejectChangeAfterAccountSwitch(t *testing.T) {
	for _, where := range []identity{{"elsewhere", "edit-pc"}, {"hilltop", "other"}} {
		var calls [][]string
		_, err := stub(&calls).apply(t.Context(), change{identity: where, Kind: "unshare-folder", Folder: "/studio/Old"}, "")
		if !errors.Is(err, errStale) || len(calls) != 1 {
			t.Fatalf("err %v, calls %q", err, calls)
		}
	}
}
func TestProjectFolder(t *testing.T) {
	for _, s := range []string{"", "/", "../parent", "~/pick", "/home/a/..", "/a//b", "/x\ny", "/x ", "/x\x00y"} {
		if usableFolder(s) {
			t.Errorf("accepted %q", s)
		}
	}
	if !usableFolder("/mnt/c/Work & Art/つき") {
		t.Fatal("rejected Windows project")
	}
}
func TestDisconnectedAndNewComputer(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{{errJoin, "join"}, {errMissing, "install"}} {
		cmd := command(func(context.Context, ...string) ([]byte, error) { return nil, tt.err })
		w, err := cmd.snapshot(t.Context())
		if err != nil || w.State != tt.want {
			t.Fatalf("%+v %v", w, err)
		}
	}
	offline := command(func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "machines" {
			return nil, context.DeadlineExceeded
		}
		return stub(nil)(ctx, args...)
	})
	w, err := offline.snapshot(t.Context())
	if err != nil || w.State != "ready" || w.Online || len(w.Sessions) != 5 || len(w.Agents) != 0 {
		t.Fatalf("%+v %v", w, err)
	}
	if _, err := offline.apply(t.Context(), change{identity: w.identity, Kind: "unshare-folder", Folder: w.Folders[0]}, ""); err != nil {
		t.Fatal(err)
	}
}

func TestOnlySelectedAppGetsTools(t *testing.T) {
	var setup []string
	cmd := command(func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] != "setup" {
			return stub(nil)(ctx, args...)
		}
		setup = slices.Clone(args)
		return []byte(`{"agents":[{"harness":"codex","status":"added"}]}`), nil
	})
	ch := change{identity: identity{"hilltop", "edit-pc"}, Kind: "connect-app", Target: "all"}
	if _, err := cmd.apply(t.Context(), ch, ""); !errors.Is(err, errStale) || setup != nil {
		t.Fatalf("unexpected setup: %q", setup)
	}
	ch.Target = "codex"
	if _, err := cmd.apply(t.Context(), ch, ""); err != nil || !slices.Equal(setup, []string{"setup", "agents", "--agents", "codex", "--yes", "--json"}) {
		t.Fatalf("%q %v", setup, err)
	}
	ch.Target = "agy"
	if _, err := cmd.apply(t.Context(), ch, ""); err == nil {
		t.Fatal("expected no matching plan")
	}
}
