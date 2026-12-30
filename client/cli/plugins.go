package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/mods"
	"github.com/spf13/cobra"
)

func newPluginCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "plugin", Short: "List, deploy and run org plugins"}
	var raw bool
	list := &cobra.Command{Use: "list", Short: "List visible plugins and actions", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		m, err := orgMembership()
		if err != nil {
			return err
		}
		var catalog struct {
			Plugins []plugin.Manifest `json:"plugins"`
		}
		if err := orgClient(cmd, m).Post(cmd.Context(), "plugins", struct{}{}, &catalog); err != nil {
			return err
		}
		if raw {
			return writeJSON(cmd.OutOrStdout(), catalog.Plugins)
		}
		table := newTable(cmd.OutOrStdout(), "PLUGIN", "TITLE", "ACTIONS", "COMMANDS")
		for _, p := range catalog.Plugins {
			var actions []string
			for _, a := range p.Actions {
				actions = append(actions, a.ID)
			}
			table.row(p.ID, p.Title, strings.Join(actions, ", "), strings.Join(p.Commands, ", "))
		}
		return table.flush()
	}}
	list.Flags().BoolVar(&raw, "json", false, "print JSON")
	deploy := &cobra.Command{Use: "deploy PATH", Short: "Deploy a sandboxed TypeScript file or a directory's index.ts", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		path := args[0]
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if info.IsDir() {
			path = filepath.Join(path, "index.ts")
		}
		return deploySource(cmd, path, true)
	}}
	run := &cobra.Command{Use: "run ID [ARGS...]", Short: "Run mod.NAME or an extension.NAME command", DisableFlagParsing: true, Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if args[0] == "--help" || args[0] == "-h" {
			return cmd.Help()
		}
		if name, ok := strings.CutPrefix(args[0], "extension."); ok && name != "" {
			return newExtensionRunCommand().RunE(cmd, append([]string{name}, args[1:]...))
		}
		name, err := sandboxName(args[0])
		if err != nil {
			return err
		}
		m, err := orgMembership()
		if err != nil {
			return err
		}
		return runSandbox(cmd, orgClient(cmd, m), name, args[1:])
	}}
	revoke := &cobra.Command{Use: "revoke ID", Short: "Disable a sandboxed plugin in this org", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		name, err := sandboxName(args[0])
		if err != nil {
			return err
		}
		m, err := orgMembership()
		if err != nil {
			return err
		}
		if err := orgClient(cmd, m).Post(cmd.Context(), "plugins/"+name+"/revoke", struct{}{}, nil); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Revoked mod.%s.\n", name)
		return nil
	}}
	cmd.AddCommand(list, deploy, run, revoke, newExtensionAddCommand(), newExtensionRemoveCommand())
	return cmd
}

func sandboxName(id string) (string, error) {
	name, ok := strings.CutPrefix(id, "mod.")
	if !ok || !mods.ValidName(name) {
		return "", fmt.Errorf("expected mod.NAME, got %q", id)
	}
	return name, nil
}
