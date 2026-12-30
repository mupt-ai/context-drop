package cloudvm

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/coder/websocket"
)

type instance struct {
	p     *incus
	path  string
	fresh bool
}

func (v *instance) Fresh() bool { return v.fresh }

// Exec uses separate binary pipes. In particular the bootstrap JSON never
// enters the Incus command, environment, recorded output, or instance config.
func (v *instance) Exec(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var op operation
	_, err := v.p.request(ctx, "POST", v.path+"/exec", object{"command": argv, "interactive": false, "wait-for-websocket": true}, &op, "")
	if err != nil {
		return nil, err
	}
	if op.ID == "" {
		return nil, errors.New("missing exec operation")
	}
	pipes := map[string]*websocket.Conn{}
	for _, fd := range []string{"control", "0", "1", "2"} {
		key := op.Metadata.Fds[fd]
		if key == "" {
			return nil, errors.New("missing exec pipe")
		}
		endpoint := v.p.endpoint("/operations/" + url.PathEscape(op.ID) + "/websocket?secret=" + url.QueryEscape(key))
		c, _, e := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPClient: v.p.client})
		if e != nil {
			return nil, errors.New("cannot connect Incus exec pipe")
		}
		defer c.CloseNow()
		pipes[fd] = c
	}
	pipes["control"].CloseRead(ctx)
	pipes["0"].CloseRead(ctx)
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 2)
	for _, fd := range []string{"1", "2"} {
		go func() {
			var data []byte
			for {
				kind, b, e := pipes[fd].Read(ctx)
				if websocket.CloseStatus(e) == websocket.StatusNormalClosure {
					e = nil
					kind = websocket.MessageText
				}
				if e != nil || kind == websocket.MessageText {
					done <- result{data, e}
					return
				}
				if fd == "1" {
					if len(data)+len(b) > 2<<20 {
						done <- result{nil, errors.New("exec output too large")}
						return
					}
					data = append(data, b...)
				}
			}
		}()
	}
	for len(stdin) > 0 {
		n := min(len(stdin), 16384)
		if err = pipes["0"].Write(ctx, websocket.MessageBinary, stdin[:n]); err != nil {
			return nil, err
		}
		stdin = stdin[n:]
	}
	// Incus uses an empty text frame as the EOF barrier.
	if err = pipes["0"].Write(ctx, websocket.MessageText, nil); err != nil {
		return nil, err
	}
	var stdout []byte
	for range 2 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-done:
			if r.err != nil {
				return nil, r.err
			}
			if r.data != nil {
				stdout = r.data
			}
		}
	}
	if err = v.p.wait(ctx, &op); err != nil {
		return nil, err
	}
	if op.Metadata.Return == nil {
		return nil, errors.New("no guest exit status")
	}
	if code := *op.Metadata.Return; code != 0 {
		return nil, fmt.Errorf("guest exited with status %d", code)
	}
	return stdout, nil
}
