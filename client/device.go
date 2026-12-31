package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func devicePost(ctx context.Context, endpoint string, in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	h := http.Client{CheckRedirect: noRedirect, Timeout: 15 * time.Second}
	resp, err := h.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("device login returned HTTP %d", resp.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out) != nil {
		return errors.New("invalid device response")
	}
	return nil
}

// Login prompts once with the public verification URL and code. The poll
// secret stays in process and only the approved machine credential is saved.
func (s Store) Login(ctx context.Context, raw, name string, prompt func(string, string)) (Profile, error) {
	server, err := Server(raw)
	if err != nil {
		return Profile{}, err
	}
	if !identifier.MatchString(name) || prompt == nil {
		return Profile{}, errors.New("device login requires a machine identifier and prompt")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var start struct {
		Code, Poll      string
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
	}
	if err = devicePost(ctx, server+"/auth/device/start", map[string]string{"machine": name}, &start); err != nil {
		return Profile{}, err
	}
	if !identifier.MatchString(start.Code) || start.Poll == "" {
		return Profile{}, errors.New("invalid device challenge")
	}
	// Only open the public approval page on the selected origin.
	page := server + "/auth/device"
	if start.VerificationURI != "" && start.VerificationURI != page {
		return Profile{}, errors.New("unexpected device verification URL")
	}
	if start.ExpiresIn > 0 && start.ExpiresIn < 600 {
		var expire context.CancelFunc
		ctx, expire = context.WithTimeout(ctx, time.Duration(start.ExpiresIn)*time.Second)
		defer expire()
	}
	prompt(page, start.Code)
	for {
		var result struct {
			Approved   *bool  `json:"approved"`
			Credential string `json:"credential"`
			MachineID  string `json:"machine_id"`
		}
		if err = devicePost(ctx, server+"/auth/device/poll", map[string]string{"poll": start.Poll}, &result); err != nil {
			return Profile{}, err
		}
		if result.Approved == nil {
			return Profile{}, errors.New("invalid device poll response")
		}
		if *result.Approved {
			id := strings.TrimPrefix(result.MachineID, "machine:")
			if !identifier.MatchString(id) || result.Credential == "" || strings.ContainsFunc(result.Credential, func(r rune) bool { return r < 33 || r > 126 }) {
				return Profile{}, errors.New("incomplete device approval")
			}
			return s.save(server, name, "machine:"+id, result.Credential)
		}
		select {
		case <-ctx.Done():
			return Profile{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
