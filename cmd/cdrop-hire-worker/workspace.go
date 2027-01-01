package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/mods/hires/api"
)

const workspaceMethod = "workspace.exec"
const workspaceContract = `
For workspace.exec, target sh, supply up to 8192 bytes of POSIX shell in text. Commands run remotely for up to five seconds in a persistent private workspace, without internet. Do not include secrets or start background jobs. Only successful stdout (8192 bytes maximum) is returned. workspace_failed gives no result; changes may have occurred. Do not retry blindly.`

type workspace struct {
	id, key, binding string
	client           *http.Client
}

func newWorkspace(hire, sender, id, key string) (*workspace, error) {
	if hire == "" || !regexp.MustCompile(`^[a-z0-9]{1,56}$`).MatchString(id) || !regexp.MustCompile(`^[!-~]{1,512}$`).MatchString(key) {
		return nil, errors.New("invalid HIRE_E2B configuration")
	}
	binding := sha256.Sum256([]byte(hire + "\n" + sender))
	return &workspace{id: id, key: key, binding: hex.EncodeToString(binding[:]), client: &http.Client{
		Transport:     &http.Transport{MaxResponseHeaderBytes: 32 << 10, IdleConnTimeout: 30 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// GET only: connecting via the lifecycle API can resume or extend a paid VM.
// Recheck the dedicated sandbox and obtain its scoped envd token on every call.
func (w *workspace) token(ctx context.Context) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.e2b.app/sandboxes/"+w.id, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("X-API-Key", w.key)
	resp, err := w.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var info struct {
		SandboxID, State, Domain, EnvdAccessToken string
		Metadata                                  map[string]string
		AllowInternetAccess                       *bool
		Network                                   struct {
			AllowPublicTraffic *bool
			AllowOut           []string
		}
		Lifecycle    struct{ AutoResume *bool }
		VolumeMounts []json.RawMessage
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || json.Unmarshal(data, &info) != nil ||
		info.SandboxID != w.id || info.State != "running" || (info.Domain != "" && info.Domain != "e2b.app") ||
		info.Metadata["cdrop_workspace"] != w.binding || len(info.VolumeMounts) != 0 ||
		info.AllowInternetAccess == nil || *info.AllowInternetAccess || len(info.Network.AllowOut) != 0 ||
		info.Network.AllowPublicTraffic == nil || *info.Network.AllowPublicTraffic ||
		info.Lifecycle.AutoResume == nil || *info.Lifecycle.AutoResume {
		return ""
	}
	return info.EnvdAccessToken
}

func (w *workspace) execute(ctx context.Context, script string) (api.Observation, error) {
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	token := w.token(call)
	if token != "" {
		out, ok := w.start(call, token, script)
		if ok && call.Err() == nil && !strings.Contains(out, token) && !strings.Contains(out, w.key) {
			return api.Observation{Status: "ok", Text: out}, nil
		}
	}
	if ctx.Err() != nil {
		return api.Observation{}, ctx.Err()
	}
	return api.Observation{Status: "workspace_failed"}, nil
}

// E2B envd process.Process/Start, Connect server streaming with JSON codec.
// Set a guest-side process deadline too: disconnect alone need not stop a job.
func (w *workspace) start(ctx context.Context, token, script string) (string, bool) {
	payload, err := json.Marshal(map[string]any{"process": map[string]any{
		"cmd": "/usr/bin/timeout", "args": []string{"-s", "KILL", "5", "/bin/sh", "-c", script},
		"cwd": "/home/user/workspace",
	}})
	if err != nil {
		return "", false
	}
	frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(payload)))
	url := "https://49983-" + w.id + ".e2b.app/process.Process/Start"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(append(frame, payload...)))
	if err != nil {
		return "", false
	}
	req.SetBasicAuth("user", "")
	req.Header.Set("X-Access-Token", token)
	req.Header.Set("E2b-Sandbox-Id", w.id)
	req.Header.Set("E2b-Sandbox-Port", "49983")
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Connect-Timeout-Ms", "6000")
	resp, err := w.client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	return readProcess(resp.Body)
}

// Each Connect envelope carries one protobuf JSON event, except the final
// EndStream envelope which can still report failure after process exit.
func readProcess(body io.Reader) (string, bool) {
	r := io.LimitReader(body, 128<<10)
	var out bytes.Buffer
	var started, ended bool
	var total int
	for {
		var header [5]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return "", false
		}
		size := binary.BigEndian.Uint32(header[1:])
		if size > 16<<10 {
			return "", false
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return "", false
		}
		if header[0] == 2 {
			var trailer map[string]json.RawMessage
			if !ended || json.Unmarshal(data, &trailer) != nil || trailer == nil || trailer["error"] != nil || !utf8.Valid(out.Bytes()) || bytes.IndexByte(out.Bytes(), 0) >= 0 {
				return "", false
			}
			return out.String(), true
		}
		var msg struct {
			Event struct {
				Start *struct{ PID uint32 }
				Data  *struct{ Stdout, Stderr, Pty []byte }
				End   *struct {
					ExitCode      int `json:"exitCode"`
					ProtoExitCode int `json:"exit_code"`
					Exited        bool
					Error         string
				}
				Keepalive *struct{}
			}
		}
		if header[0] != 0 || ended || json.Unmarshal(data, &msg) != nil {
			return "", false
		}
		e := msg.Event
		switch {
		case !started && e.Start != nil && e.Start.PID != 0 && e.Data == nil && e.End == nil && e.Keepalive == nil:
			started = true
		case started && e.Start == nil && e.Data != nil && e.End == nil && e.Keepalive == nil:
			total += len(e.Data.Stdout) + len(e.Data.Stderr)
			if total > 8192 || len(e.Data.Pty) != 0 {
				return "", false
			}
			out.Write(e.Data.Stdout)
		case started && e.Start == nil && e.Data == nil && e.End != nil && e.Keepalive == nil:
			if !e.End.Exited || e.End.ExitCode != 0 || e.End.ProtoExitCode != 0 || e.End.Error != "" {
				return "", false
			}
			ended = true
		case started && e.Start == nil && e.Data == nil && e.End == nil && e.Keepalive != nil:
		default:
			return "", false
		}
	}
}
