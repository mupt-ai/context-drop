package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	profiles "contextdrop.dev/context-drop/client"
	relaycli "contextdrop.dev/context-drop/core/cli"
)

func openBrowser(page string) {
	tool := "xdg-open"
	if runtime.GOOS == "darwin" {
		tool = "open"
	}
	cmd := exec.Command(tool, page)
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

func machineName() string {
	host, _ := os.Hostname()
	host = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r) {
			return r
		}
		return '-'
	}, host)
	host = strings.Trim(host, "._-")
	if host == "" {
		return "cdrop"
	}
	return host[:min(len(host), 128)]
}

func localRelay(cmd client, store profiles.Store, v profiles.Profile) (*profiles.Local, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return store.Ensure(cmd.Context, v, exe)
}

func profileCommand(cmd client, args []string) error {
	store, err := profiles.Open(os.Getenv("CDROP_HOME"))
	if err != nil {
		return err
	}
	arg := ""
	if len(args) > 1 {
		arg = args[1]
	}
	switch args[0] {
	case "setup":
		return setupCommand(cmd, store, args[1:])
	case "whoami":
		return whoamiCommand(cmd, store, args[1:])
	case "login":
		if arg == "" || len(args) > 3 || len(args) == 3 && args[2] != "--no-browser" {
			return errors.New("usage: cdrop login SERVER [--no-browser]")
		}
		v, err := store.Login(cmd.Context, arg, machineName(), func(page, code string) {
			fmt.Fprintf(cmd.Writer, "Open %s and enter code %s\n", page, code)
			if len(args) == 2 {
				openBrowser(page)
			}
		})
		if err != nil {
			return err
		}
		if _, err = localRelay(cmd, store, v); err != nil {
			return fmt.Errorf("login saved, daemon startup failed: %w", err)
		}
		fmt.Fprintln(cmd.Writer, "Signed in to", v.Server, "as", v.Machine)
	case "servers":
		if len(args) > 2 || len(args) == 2 && arg != "--json" {
			return errors.New("usage: cdrop servers [--json]")
		}
		list, err := store.Servers()
		if err != nil {
			return err
		}
		if arg == "--json" {
			return relaycli.WriteJSON(cmd.Writer, list)
		}
		for _, v := range list {
			mark := " "
			if v.Active {
				mark = "*"
			}
			fmt.Fprintln(cmd.Writer, mark, v.Server, v.Machine)
		}
	case "use":
		if len(args) != 2 || arg == "" {
			return errors.New("usage: cdrop use SERVER")
		}
		v, err := store.Use(arg)
		if err != nil {
			return err
		}
		if _, err = localRelay(cmd, store, v); err != nil {
			return fmt.Errorf("server selected, daemon startup failed: %w", err)
		}
		fmt.Fprintln(cmd.Writer, "Using", v.Server)
	case "logout":
		if len(args) > 2 {
			return errors.New("usage: cdrop logout [SERVER]")
		}
		v, err := store.Logout(arg)
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.Writer, "Removed local login for", v.Server)
	case "daemon":
		if len(args) > 2 {
			return errors.New("usage: cdrop daemon [SERVER]")
		}
		if arg != "" {
			arg, err = profiles.Server(arg)
			if err != nil {
				return err
			}
		}
		return store.Serve(cmd.Context, arg)
	}
	return nil
}

func selectedRelay(cmd client) (relay, error) {
	if endpoint := os.Getenv("CDROP_RELAY_URL"); endpoint != "" {
		return relaycli.Direct(cmd.Context, endpoint), nil
	}
	store, err := profiles.Open(os.Getenv("CDROP_HOME"))
	if err != nil {
		return nil, err
	}
	v, err := store.Current()
	if err != nil {
		return nil, err
	}
	return localRelay(cmd, store, v)
}

type client struct {
	context.Context
	io.Writer
}
type relay = relaycli.Relay
