package orgserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Offline adapter. Only tests supply a transport. There is deliberately no
// default HTTP client, credential source or registration in Server.provider.
type e2bCloud struct {
	kind      string
	repo      string // one repository already approved by both owner and hire policy
	transport http.RoundTripper
}

var _ cloudProvider = (*e2bCloud)(nil)
var e2bID = regexp.MustCompile(`^[a-z0-9]{1,48}$`)
var errE2B = errors.New("hosted sandbox operation failed")
var errExpiredSandbox = errors.New("sandbox expired")

func (p *e2bCloud) Validate(_ context.Context, a cloudAccount) error {
	if p.transport == nil || a != (cloudAccount{}) || (p.kind != "claude" && p.kind != "codex") || !cloudRepo.MatchString(p.repo) || strings.HasSuffix(p.repo, "/.") || strings.HasSuffix(p.repo, "/..") {
		return errCloudUnsupported
	}
	return nil
}

type e2bSandbox struct {
	ID     string `json:"sandboxID"`
	Access string `json:"envdAccessToken"`
}

func (p *e2bCloud) request(ctx context.Context, method, path string, body any, out *e2bSandbox) error {
	var b bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&b).Encode(body); err != nil {
			return errE2B
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.e2b.app"+path, &b)
	if err != nil {
		return errE2B
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := p.transport.RoundTrip(req)
	if err != nil {
		return errE2B
	}
	defer res.Body.Close()
	if res.StatusCode == 404 && method != "POST" {
		return errExpiredSandbox
	}
	if res.StatusCode/100 != 2 {
		return errE2B
	}
	if out != nil && (json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(out) != nil || !e2bID.MatchString(out.ID) || out.Access == "") {
		return errE2B
	}
	return nil
}

func (p *e2bCloud) Start(ctx context.Context, a cloudAccount, in cloudStart) (cloudSession, error) {
	if p.Validate(ctx, a) != nil || in.Repo != p.repo || in.Environment != "" || in.Ref != "" || !e2bPrompt(in.Prompt) {
		return cloudSession{}, errCloudUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var box e2bSandbox
	err := p.request(ctx, "POST", "/v2/sandboxes", map[string]any{
		"templateID": "cdrop-" + p.kind, "timeout": 900, "autoPause": false,
		"cpuCount": 2, "memoryMB": 2048,
		"network": map[string]any{"allowPublicTraffic": false, "denyOut": []string{"0.0.0.0/0"}, "allowOut": []string{"github.com"}},
	}, &box)
	if err == nil {
		_, err = p.run(ctx, box, "checkout", in.Repo)
	}
	// Remove checkout access before starting any repository-controlled code.
	if err == nil {
		err = p.request(ctx, "PUT", "/sandboxes/"+box.ID+"/network", map[string]any{"allow_internet_access": false}, nil)
	}
	if err == nil {
		_, err = p.run(ctx, box, "start", in.Prompt)
	}
	if err != nil {
		if e2bID.MatchString(box.ID) {
			_ = p.Stop(context.WithoutCancel(ctx), a, box.ID)
		}
		return cloudSession{}, err
	}
	return cloudSession{ID: box.ID, Status: "working"}, nil
}

func e2bPrompt(text string) bool {
	return checkText(text) == nil && len(text) <= 32<<10 && !strings.ContainsRune(text, 0)
}

func (p *e2bCloud) existing(ctx context.Context, a cloudAccount, id, op, text string) (string, error) {
	if p.Validate(ctx, a) != nil || !e2bID.MatchString(id) {
		return "", errCloudUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var box e2bSandbox
	if err := p.request(ctx, "GET", "/sandboxes/"+id, nil, &box); err != nil {
		return "", err
	}
	if box.ID != id {
		return "", errE2B
	}
	return p.run(ctx, box, op, text)
}

func (p *e2bCloud) Read(ctx context.Context, a cloudAccount, id string) (cloudSession, error) {
	out, err := p.existing(ctx, a, id, "read", "")
	if err == errExpiredSandbox {
		return cloudSession{ID: id, Status: "stopped"}, nil
	}
	if err != nil {
		return cloudSession{}, err
	}
	status, transcript, ok := strings.Cut(out, "\n")
	if !ok || (status != "working" && status != "idle" && status != "failed") {
		return cloudSession{}, errE2B
	}
	return cloudSession{ID: id, Status: status, Transcript: transcript}, nil
}

func (p *e2bCloud) Send(ctx context.Context, a cloudAccount, id, text string) error {
	if !e2bPrompt(text) {
		return errCloudUnsupported
	}
	_, err := p.existing(ctx, a, id, "send", text)
	return err
}

func (p *e2bCloud) Stop(ctx context.Context, a cloudAccount, id string) error {
	if p.Validate(ctx, a) != nil || !e2bID.MatchString(id) {
		return errCloudUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := p.request(ctx, "DELETE", "/sandboxes/"+id, nil, nil)
	if err == errExpiredSandbox {
		return nil
	}
	return err
}

// envd process.Process/Start uses Connect's streaming JSON envelopes.
// Pass input as argv, never shell source. The CLI runs as the template user.
func (p *e2bCloud) run(ctx context.Context, box e2bSandbox, op, value string) (string, error) {
	data, err := json.Marshal(map[string]any{"process": map[string]any{"cmd": "/bin/bash", "args": []string{"-c", e2bScript, "cdrop", op, p.kind, value}}})
	if err != nil {
		return "", errE2B
	}
	frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(data)))
	req, err := http.NewRequestWithContext(ctx, "POST", "https://49983-"+box.ID+".e2b.app/process.Process/Start", bytes.NewReader(append(frame, data...)))
	if err != nil {
		return "", errE2B
	}
	req.SetBasicAuth("user", "")
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("X-Access-Token", box.Access)
	res, err := p.transport.RoundTrip(req)
	if err != nil {
		return "", errE2B
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", errE2B
	}
	return e2bOutput(io.LimitReader(res.Body, 128<<10))
}

func e2bOutput(r io.Reader) (string, error) {
	var out strings.Builder
	for {
		var header [5]byte
		if _, err := io.ReadFull(r, header[:]); err != nil || header[0] != 0 {
			return "", errE2B
		}
		n := binary.BigEndian.Uint32(header[1:])
		if n > 128<<10 {
			return "", errE2B
		}
		b := make([]byte, n)
		var msg struct {
			Event struct {
				Data struct{ Stdout []byte }
				End  *struct {
					ExitCode int
					Exited   bool
					Error    string
				}
			}
		}
		if _, err := io.ReadFull(r, b); err != nil || json.Unmarshal(b, &msg) != nil {
			return "", errE2B
		}
		out.Write(msg.Event.Data.Stdout)
		if end := msg.Event.End; end != nil {
			if !end.Exited || end.ExitCode != 0 || end.Error != "" {
				return "", errE2B
			}
			return out.String(), nil
		}
	}
}

const e2bScript = `set -e
umask 077
cd "$HOME"
case "$1" in
 checkout)
   mkdir .cdrop
   GIT_TERMINAL_PROMPT=0 git -c http.followRedirects=false clone --depth=1 --single-branch --no-tags -- "https://github.com/$3.git" repo
   exit ;;
 read)
   if [ -d .cdrop/busy ]; then echo working; else cat .cdrop/status; fi
   tail -c 32768 .cdrop/log
   exit ;;
esac
mkdir .cdrop/busy
trap 'rmdir .cdrop/busy' EXIT
resume=()
if [ "$1" = send ]; then
  test "$(cat .cdrop/status)" = idle
  if [ "$2" = claude ]; then resume=(--continue); else resume=(resume --last); fi
fi
touch .cdrop/log
echo working > .cdrop/next
mv .cdrop/next .cdrop/status
trap - EXIT
(
  trap 'rmdir .cdrop/busy' EXIT
  result=failed
  if (
    cd repo || exit 1
    if [ "$2" = claude ]; then
      printf '%s' "$3" | timeout -k 5 300 claude -p "${resume[@]}"
    else
      printf '%s' "$3" | timeout -k 5 300 codex exec "${resume[@]}" -
    fi
  ) >> .cdrop/log; then result=idle; fi
  echo "$result" > .cdrop/next
  mv .cdrop/next .cdrop/status
) </dev/null >/dev/null 2>&1 &
`
