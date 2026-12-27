package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// TailnetWhoami asks server who it sees this device as. ok is false on a server that is not in a
// tailnet, which answers 404.
func TailnetWhoami(ctx context.Context, client *http.Client, server string) (who TailnetWho, ok bool, err error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(server, "/")+"/v1/tailnet/whoami", nil)
	if err != nil {
		return who, false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return who, false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return who, false, nil
	case resp.StatusCode/100 != 2:
		return who, false, fmt.Errorf("%s from %s", resp.Status, server)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&who); err != nil {
		return who, false, err
	}
	return who, true, nil
}

// JoinTailnet adds the machine on this device to an org on a server in a tailnet, which knows the
// device and its person from the connection: no invite, and nobody to approve it.
func JoinTailnet(ctx context.Context, client *http.Client, server string, in TailnetJoin) (Membership, error) {
	server = strings.TrimRight(server, "/")
	var out JoinResponse
	if err := do(ctx, client, server+"/v1/tailnet/join", "", "", in, &out); err != nil {
		return Membership{}, err
	}
	return Membership{Server: server, Org: out.Org, Machine: out.Machine, Credential: out.Credential}, nil
}
