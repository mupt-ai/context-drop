package cloudvm_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"contextdrop.dev/context-drop/cloud"
	"contextdrop.dev/context-drop/cloud/vm"
	"contextdrop.dev/context-drop/services/server/db"
)

func TestE2BReplicas(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	ctx := t.Context()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "org.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err = d.Migrate(cloud.Schema); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "fake.mjs")
	err = os.WriteFile(script, []byte(`
 import {text} from "node:stream/consumers";
 const {action,key,id,input} = JSON.parse(await text(process.stdin));
 if(key!=="test"||process.env.CONTEXT_DROP_E2B_KEY)process.exit(1);
 if(action!=="wake"&&id!=="bound")process.exit(1);
 if(action==="bootstrap"&&input!=="grant")process.exit(1);
 console.log(JSON.stringify({id:"bound",resumed:!id,output:action}));
 `), 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTEXT_DROP_E2B_KEY", "test")
	t.Setenv("CDROP_CLOUD_E2B_SCRIPT", script)
	t.Setenv("CDROP_CLOUD_E2B_TEMPLATE", "")
	if m, err := cloudvm.FromEnv(d); err != nil || m != nil {
		t.Fatal("hire key enabled cloud")
	}
	t.Setenv("CDROP_CLOUD_E2B_TEMPLATE", "pi")
	replica := func() *cloudvm.Manager {
		m, err := cloudvm.FromEnv(d)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	a, b := replica(), replica()
	const id = "cloud-machine"
	boot := func(ctx context.Context, v cloudvm.VM) error {
		if !v.Fresh() {
			return errors.New("expected fresh boot")
		}
		_, err := v.Exec(ctx, []string{"/usr/local/bin/cdrop-guest"}, []byte("grant"))
		return err
	}
	if err = a.Run(ctx, id, boot); err != nil {
		t.Fatal(err)
	}
	inspect := func(ctx context.Context, v cloudvm.VM) error {
		out, err := v.Exec(ctx, []string{"/usr/sbin/runuser", "-u", "pi", "--", "/usr/local/bin/cdrop-inspect"}, nil)
		if string(out) != "inspect" {
			return errors.New("missing output")
		}
		return err
	}
	if err = b.Inspect(ctx, id, inspect); err != nil {
		t.Fatal(err)
	}
	if err = b.Sweep(ctx, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err = a.Inspect(ctx, id, inspect); !errors.Is(err, cloudvm.ErrAsleep) {
		t.Fatal(err)
	}
	if err = a.Run(ctx, id, boot); err != nil {
		t.Fatal(err)
	}
	if err = b.Kill(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err = a.Run(ctx, id, boot); !errors.Is(err, cloudvm.ErrKilled) {
		t.Fatal(err)
	}
}
