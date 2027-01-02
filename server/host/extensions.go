package host

import (
	"encoding/base64"
	"errors"
	"os"
	"strings"

	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/github"
	"contextdrop.dev/context-drop/extensions/linear"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/server"
)

func configureExtensions(c *server.Config, get func(string) string) error {
	for _, name := range []string{"github", "slack", "linear"} {
		prefix := "EXT_" + strings.ToUpper(name) + "_"
		value := func(k string) string { return get(prefix + k) }
		if value("CLIENT_ID") == "" {
			continue
		}
		key, err := base64.StdEncoding.DecodeString(value("KEY"))
		if err != nil || len(key) != 32 {
			return errors.New(prefix + "KEY requires a base64 encoded 32-byte key")
		}
		cfg := extensions.Config{ClientID: value("CLIENT_ID"), ClientSecret: value("CLIENT_SECRET"), WebhookSecret: value("WEBHOOK_SECRET"), AuthorizeURL: value("AUTHORIZE_URL"), TokenURL: value("TOKEN_URL"), APIURL: value("API_URL"), RedirectURL: c.PublicURL + "/" + name + "/oauth", Key: key}
		var b server.Bundle
		switch name {
		case "slack":
			cfg.SlackReactions = value("REACTIONS") == "true"
			b = server.Bundle{Definition: slack.Mod(cfg), Migrations: slack.Migrations(), Statements: slack.Statements()}
		case "linear":
			makeMod := linear.Mod
			switch value("ISSUE_UPDATES") {
			case "true":
				makeMod = linear.ModWithIssueUpdates
			case "", "false":
			default:
				return errors.New("EXT_LINEAR_ISSUE_UPDATES must be true or false")
			}
			b = server.Bundle{Definition: makeMod(cfg), Migrations: linear.Migrations(), Statements: linear.Statements()}
		case "github":
			data, err := os.ReadFile(value("PRIVATE_KEY_FILE"))
			if err != nil {
				return errors.New("cannot load GitHub App key")
			}
			sign, err := github.Signer(cfg.ClientID, data)
			if err != nil {
				return err
			}
			b = server.Bundle{Definition: github.Mod(cfg, sign), Migrations: github.Migrations(), Statements: github.Statements()}
		}
		c.Bundles = append(c.Bundles, b)
	}
	return nil
}
