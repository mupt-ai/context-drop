package plans

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"time"
)

const (
	maxState       = 256 << 10
	maxCredentials = 256 << 10
	maxOutput      = 2 << 20
)

type request struct {
	Op          string          `json:"op"`
	Provider    string          `json:"provider,omitempty"`
	State       string          `json:"state,omitempty"`
	Credentials json.RawMessage `json:"credentials,omitempty"`
	Model       string          `json:"model,omitempty"`
	Messages    []Message       `json:"messages,omitempty"`
}

type response struct {
	Providers   []Provider      `json:"providers"`
	State       string          `json:"state"`
	URL         string          `json:"url"`
	Code        string          `json:"code"`
	Interval    int             `json:"interval"`
	Status      string          `json:"status"`
	Credentials json.RawMessage `json:"credentials"`
	Models      []string        `json:"models"`
	Text        string          `json:"text"`
	Error       json.RawMessage `json:"error"`
}

// cappedOutput cancels the process on oversized output, without retaining the
// excess or allowing a noisy subprocess to block until the full timeout.
type cappedOutput struct {
	buffer bytes.Buffer
	cancel context.CancelFunc
}

func (b *cappedOutput) Write(p []byte) (int, error) {
	if len(p) > maxOutput-b.buffer.Len() {
		b.cancel()
		return 0, ErrUnavailable
	}
	return b.buffer.Write(p)
}

func (v *Vault) invoke(ctx context.Context, in request) (response, error) {
	var out response
	if err := ctx.Err(); err != nil {
		return out, err
	}
	data, err := json.Marshal(in)
	if err != nil {
		return out, ErrUnavailable
	}
	timeout := 90 * time.Second
	if in.Op == "complete" {
		timeout = 2 * time.Minute
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(call, v.executable)
	// The operator key, server environment, and ambient SDK credentials must
	// not reach the adapter. No secret is ever placed in argv or diagnostics.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8"}
	cmd.Stdin = bytes.NewReader(data)
	output := &cappedOutput{cancel: cancel}
	cmd.Stdout = output
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, ErrUnavailable
	}
	if call.Err() != nil || json.Unmarshal(output.buffer.Bytes(), &out) != nil || (len(out.Error) != 0 && !bytes.Equal(out.Error, []byte("null"))) {
		return response{}, ErrUnavailable
	}
	return out, nil
}

func (v *Vault) providers(ctx context.Context) ([]Provider, error) {
	out, err := v.invoke(ctx, request{Op: "providers"})
	if err != nil {
		return nil, err
	}
	if len(out.Providers) > 64 {
		return nil, ErrUnavailable
	}
	seen := make(map[string]bool, len(out.Providers))
	for _, p := range out.Providers {
		if !providerPattern.MatchString(p.ID) || !plain(p.Name, 128) || seen[p.ID] {
			return nil, ErrUnavailable
		}
		seen[p.ID] = true
	}
	if out.Providers == nil {
		out.Providers = []Provider{}
	}
	return out.Providers, nil
}

func credentialsExpiry(raw json.RawMessage, provider string) (time.Time, bool) {
	var metadata struct {
		Provider  string `json:"provider"`
		ExpiresAt string `json:"expiresAt"`
	}
	if len(raw) > maxCredentials || json.Unmarshal(raw, &metadata) != nil || metadata.Provider != provider {
		return time.Time{}, false
	}
	expiry, err := time.Parse(time.RFC3339Nano, metadata.ExpiresAt)
	return expiry, err == nil && !expiry.IsZero()
}
