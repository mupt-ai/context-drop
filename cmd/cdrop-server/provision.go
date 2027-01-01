package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"contextdrop.dev/context-drop/mods/organizations"
	"contextdrop.dev/context-drop/server"
)

// The provisioner is a fixed operator executable, never a command from an
// organization. Pass the durable request on stdin, not in process arguments.
func configureProvisioning(c *server.Config, get func(string) string) error {
	switch get("ORG_DIRECTORY_ONLY") {
	case "true":
		c.DirectoryOnly = true
	case "false", "":
	default:
		return errors.New("ORG_DIRECTORY_ONLY must be true or false")
	}
	domain, path := get("ORG_DOMAIN"), get("ORG_PROVISIONER")
	if domain == "" && path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if domain == "" || !filepath.IsAbs(path) || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || info.Mode().Perm()&0022 != 0 {
		return errors.New("set ORG_DOMAIN and a trusted absolute ORG_PROVISIONER executable")
	}
	c.OrganizationDomain = domain
	c.Provision = func(ctx context.Context, j organizations.Job) error {
		in, err := json.Marshal(j)
		if err != nil {
			return err
		}
		limited, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(limited, path)
		cmd.Dir = "/"
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		cmd.Stdin = bytes.NewReader(in)
		cmd.WaitDelay = time.Second
		if err := cmd.Run(); err != nil {
			return errors.New("organization provisioning failed")
		}
		return nil
	}
	return nil
}
