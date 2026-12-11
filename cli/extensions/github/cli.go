package github

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/extensions"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func Command(env extensions.CLI) *cobra.Command {
	root := &cobra.Command{Use: "github", Short: "Connect the org to GitHub for repository reads"}
	var usePAT bool
	setup := &cobra.Command{Use: "install", Short: "Install the GitHub App or connect with a fine-grained token", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, _, err := env.Client(cmd)
		if err != nil {
			return err
		}
		var status struct {
			extension.Summary
			AppAvailable bool `json:"app_available"`
		}
		if err = c.Post(cmd.Context(), "github/status", struct{}{}, &status); err != nil {
			return err
		}
		var pat string
		if usePAT || !status.AppAvailable {
			pat = strings.TrimSpace(os.Getenv("CDROP_GITHUB_PAT"))
			if pat == "" {
				fmt.Fprint(cmd.ErrOrStderr(), "Fine-grained GitHub token: ")
				if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
					b, e := term.ReadPassword(int(f.Fd()))
					fmt.Fprintln(cmd.ErrOrStderr())
					pat, err = string(b), e
				} else {
					pat, err = bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
					if err == io.EOF && len(pat) > 0 {
						err = nil
					}
				}
			}
			pat = strings.TrimSpace(pat)
			if err != nil {
				return err
			}
			if pat == "" {
				return fmt.Errorf("give a fine-grained token")
			}
		}
		var out struct{ URL string }
		if err = c.Post(cmd.Context(), "github/install", map[string]string{"token": pat}, &out); err != nil {
			return err
		}
		if out.URL != "" {
			fmt.Fprintln(cmd.OutOrStdout(), out.URL)
			_ = extensions.OpenBrowser(out.URL)
			fmt.Fprintln(cmd.ErrOrStderr(), "Complete the GitHub App installation in your browser.")
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Minute)
			defer cancel()
			tick := time.NewTicker(2 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return fmt.Errorf("waiting for GitHub approval: %w", ctx.Err())
				case <-tick.C:
					var now extension.Summary
					if err := c.Post(ctx, "github/status", struct{}{}, &now); err != nil {
						return err
					}
					if now.Connected && !now.Since.Equal(status.Since) {
						fmt.Fprintln(cmd.OutOrStdout(), "GitHub connected.")
						return nil
					}
				}
			}
		}
		fmt.Fprintln(cmd.OutOrStdout(), "GitHub connected.")
		return nil
	}}
	setup.Flags().BoolVar(&usePAT, "token", false, "use a fine-grained PAT from CDROP_GITHUB_PAT, stdin, or a hidden prompt")
	root.AddCommand(setup)
	for _, action := range []string{"status", "uninstall"} {
		root.AddCommand(&cobra.Command{Use: action, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var out any
			if err = c.Post(cmd.Context(), "github/"+action, struct{}{}, &out); err != nil {
				return err
			}
			return env.JSON(cmd.OutOrStdout(), out)
		}})
	}
	return root
}
