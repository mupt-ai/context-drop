package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"contextdrop.dev/context-drop/server/cloudvm"
)

var errCloudGrant = errors.New("cloud credential grant unavailable")

// A server operator explicitly delegates a model and optionally one repository
// to one membership. Leaving and rejoining never revives the old grant.
type cloudGrant struct {
	Org         string         `json:"org"`
	User        string         `json:"user"`
	Since       string         `json:"member_since"`
	Repo        *string        `json:"repo"`
	Expires     time.Time      `json:"expires"`
	App         int64          `json:"repository_app,omitempty"`
	Credentials map[string]any `json:"credentials"`
}

func (s *Server) cloudCredentials(ctx context.Context, org, user, repo string) (map[string]any, error) {
	path, local := os.LookupEnv("CDROP_CLOUD_GRANTS_FILE")
	if !local {
		return cloudvm.Credentials(ctx, org, user, repo)
	}
	if os.Getenv("CDROP_CLOUD_CREDENTIALS_URL") != "" || os.Getenv("CDROP_CLOUD_CREDENTIALS_TOKEN") != "" {
		return nil, errCloudGrant
	}
	_, since, ok, err := (host{s: s}).Member(org, user)
	if err != nil || !ok {
		return nil, errCloudGrant
	}
	grant, err := readCloudGrant(path, org, user, since, repo)
	if err != nil || ctx.Err() != nil {
		return nil, errCloudGrant
	}
	if grant.App != 0 {
		// Only a bundled extension can implement this interface. Never dispatch
		// credential issuance through a remote tool or a caller-selected URL.
		type issuer interface {
			CloudRepositoryToken(context.Context, string, int64, string) (string, error)
		}
		var source issuer
		for _, binding := range s.registry().Global() {
			if ext, ok := binding.InProcess().(issuer); ok {
				if source != nil {
					return nil, errCloudGrant
				}
				source = ext
			}
		}
		if source == nil {
			return nil, errCloudGrant
		}
		token, err := source.CloudRepositoryToken(ctx, org, grant.App, repo)
		if err != nil || token == "" || !time.Now().Before(grant.Expires) {
			return nil, errCloudGrant
		}
		grant.Credentials["github"] = token
	}
	return grant.Credentials, nil
}

func readCloudGrant(path, org, user, since, repo string) (*cloudGrant, error) {
	if !filepath.IsAbs(path) || org == "" || user == "" || since == "" {
		return nil, errCloudGrant
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errCloudGrant
	}
	defer f.Close()
	info, err := f.Stat()
	const limit = 1 << 20
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > limit {
		return nil, errCloudGrant
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	var grants []cloudGrant
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &grants) != nil {
		return nil, errCloudGrant
	}
	var match *cloudGrant
	for i := range grants {
		g := &grants[i]
		if g.Org != org || g.User != user || g.Since != since || g.Repo == nil || *g.Repo != repo {
			continue
		}
		if match != nil || !time.Now().Before(g.Expires) || g.App < 0 || g.App != 0 && repo == "" {
			return nil, errCloudGrant
		}
		models := 0
		for k, v := range g.Credentials {
			obj, ok := v.(map[string]any)
			if !ok {
				return nil, errCloudGrant
			}
			switch k {
			case "extensions":
			case "codex", "opencode", "pi":
				if len(obj) == 0 || k != "codex" && len(obj) != 1 {
					return nil, errCloudGrant
				}
				models++
			default:
				return nil, errCloudGrant
			}
		}
		if models != 1 {
			return nil, errCloudGrant
		}
		match = g
	}
	if match == nil {
		return nil, errCloudGrant
	}
	return match, nil
}
