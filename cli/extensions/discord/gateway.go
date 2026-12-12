package discord

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	randv2 "math/rand/v2"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const gatewayTTL = 30 * time.Second

var errHeld = errors.New("another server holds the Discord Gateway")

// Use one Gateway connection across managed replicas. The empty org is reserved
// for this app-wide lease. A crashed holder loses it after three missed ticks.
// Once still deduplicates dispatches during failover and session resumption.
func (e *Ext) renew(ctx context.Context, owner string) error {
	if e.agent != "" {
		st, err := e.get(e.org)
		if err != nil {
			return err
		}
		b := st.byApp(e.app)
		if b == nil || !b.Active {
			return errHeld
		}
		ok, err := e.checkBinding(b)
		if err != nil {
			return err
		}
		if !ok {
			return errHeld
		}
	}
	var lease struct {
		Owner string
		Until time.Time
	}
	return e.host.Update(ctx, Name+"/gateway/"+e.app, "", &lease, func() error {
		if lease.Owner != owner && time.Now().Before(lease.Until) {
			return errHeld
		}
		lease.Owner, lease.Until = owner, time.Now().Add(gatewayTTL)
		return nil
	})
}

func (e *Ext) Run(ctx context.Context) {
	if e.gateway == "" {
		return
	}
	var wg sync.WaitGroup
	for _, bot := range e.bots {
		wg.Go(func() { bot.runGateway(ctx) })
	}
	e.runGateway(ctx)
	wg.Wait()
}

// A failed read or write cannot extend a lease. Keep a live connection
// only for the time already leased. A confirmed loss stops it immediately.
func (e *Ext) gatewayUntil(ctx context.Context, owner string, until time.Time) time.Time {
	start := time.Now()
	err := e.renew(ctx, owner)
	if err == nil {
		return start.Add(gatewayTTL)
	}
	if errors.Is(err, errHeld) || ctx.Err() != nil {
		return time.Time{}
	}
	e.host.Log().Warn("Discord Gateway lease renewal failed")
	return until
}

func (e *Ext) runGateway(ctx context.Context) {
	owner := rand.Text()
	maintainGateway(ctx, func(until time.Time) time.Time {
		return e.gatewayUntil(ctx, owner, until)
	}, e.listen)
}

// Let the timer cancel the listener directly. A slow lease store can block
// renew beyond the deadline. It must not also block expiry of the old socket.
func maintainGateway(ctx context.Context, renew func(time.Time) time.Time, listen func(context.Context)) {
	tick := time.NewTicker(gatewayTTL / 3)
	defer tick.Stop()
	var stop context.CancelFunc
	var deadline *time.Timer
	var finished chan struct{}
	var until time.Time
	for {
		until = renew(until)
		live := time.Now().Before(until) && ctx.Err() == nil
		if stop != nil && (!deadline.Stop() || !live) {
			// An expired timer owns the old context even if renewal succeeded
			// in the meantime. Never reuse that listener or its cancel func.
			stop()
			<-finished
			stop, finished = nil, nil
		}
		if live {
			if stop == nil {
				var run context.Context
				run, stop = context.WithCancel(ctx)
				finished = make(chan struct{})
				go func() {
					defer close(finished)
					listen(run)
				}()
			}
			deadline = time.AfterFunc(time.Until(until), stop)
		}
		select {
		case <-ctx.Done():
			if stop != nil {
				deadline.Stop()
				stop()
				<-finished
			}
			return
		case <-finished:
			stop()
			if deadline.Stop() {
				// The listener stopped before expiry on a fatal configuration error.
				return
			}
			stop, finished = nil, nil
		case <-tick.C:
		}
	}
}

type session struct {
	ID   string `json:"session_id"`
	URL  string `json:"resume_gateway_url"`
	User user
	Seq  *int64 `json:"-"`
}

func (e *Ext) listen(ctx context.Context) {
	// Never block heartbeats on a machine coming online or a slow database.
	inbox := make(chan message, 128)
	var workers sync.WaitGroup
	defer workers.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for range 4 {
		workers.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case m := <-inbox:
					delivery, cancel := context.WithTimeout(ctx, time.Minute)
					e.deliver(delivery, m)
					cancel()
				}
			}
		})
	}
	var s session
	delay := 5 * time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := e.connect(ctx, &s, inbox)
		if ctx.Err() != nil {
			return
		}
		code := websocket.CloseStatus(err)
		switch code {
		case 4004, 4010, 4011, 4012, 4013, 4014:
			e.host.Log().Error("Discord rejected the Gateway configuration", "code", code)
			return
		case 4007, 4009:
			s = session{}
		}
		if time.Since(start) > time.Minute {
			delay = 5 * time.Second
		}
		e.host.Log().Warn("Discord Gateway reconnecting", "code", code, "delay", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, 2*time.Minute)
	}
}

type packet struct {
	Op   int             `json:"op"`
	Type string          `json:"t"`
	Seq  *int64          `json:"s"`
	Data json.RawMessage `json:"d"`
}

// connect runs one Gateway session until the next reconnect. Sequence numbers
// advance on every dispatch, including events this extension ignores.
func (e *Ext) connect(ctx context.Context, s *session, inbox chan<- message) error {
	base := e.gateway
	if s.ID != "" {
		base = s.URL
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	open, done := context.WithTimeout(ctx, 15*time.Second)
	defer done()
	conn, _, err := websocket.Dial(open, base+"/?v=10&encoding=json", nil)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)
	var hello packet
	if err := wsjson.Read(open, conn, &hello); err != nil {
		return err
	}
	var h struct {
		Interval int `json:"heartbeat_interval"`
	}
	if hello.Op != 10 || json.Unmarshal(hello.Data, &h) != nil || h.Interval <= 0 || h.Interval > 120000 {
		return errors.New("invalid Discord Gateway Hello")
	}
	send := func(op int, data any) error {
		write, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		return wsjson.Write(write, conn, map[string]any{"op": op, "d": data})
	}
	if s.ID != "" {
		err = send(6, map[string]any{"token": e.token, "session_id": s.ID, "seq": s.Seq})
	} else {
		intents := 1 << 9 // GUILD_MESSAGES
		if e.agent != "" {
			intents |= 1 << 12
		} // DIRECT_MESSAGES
		err = send(2, map[string]any{
			"token": e.token, "intents": intents,
			"properties": map[string]string{"os": runtime.GOOS, "browser": "cdrop", "device": "cdrop"},
		})
	}
	if err != nil {
		return err
	}
	in := make(chan packet)
	readErr := make(chan error, 1)
	go func() {
		for {
			var p packet
			if err := wsjson.Read(ctx, conn, &p); err != nil {
				readErr <- err
				return
			}
			select {
			case <-ctx.Done():
				return
			case in <- p:
			}
		}
	}()
	interval := time.Duration(h.Interval) * time.Millisecond
	beat := time.NewTimer(randv2.N(interval))
	defer beat.Stop()
	pending := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-readErr:
			return err
		case <-beat.C:
			if pending {
				return errors.New("Discord heartbeat not acknowledged")
			}
			if err := send(1, s.Seq); err != nil {
				return err
			}
			pending = true
			beat.Reset(interval)
		case p := <-in:
			switch p.Op {
			case 0:
				switch p.Type {
				case "READY":
					var ready session
					if json.Unmarshal(p.Data, &ready) != nil || ready.ID == "" || ready.User.ID != e.app {
						return errors.New("unexpected Discord bot identity")
					}
					u, err := url.Parse(ready.URL)
					if err != nil || (ready.URL != e.gateway && (u.Scheme != "wss" || !strings.HasSuffix(u.Hostname(), ".discord.gg"))) {
						return errors.New("invalid Discord resume URL")
					}
					*s = ready
				case "MESSAGE_CREATE":
					var m message
					if s.ID != "" && json.Unmarshal(p.Data, &m) == nil && e.addressed(m) {
						select {
						case inbox <- m:
						default:
							e.host.Log().Warn("Discord delivery queue full")
						}
					}
				}
				s.Seq = p.Seq
			case 1: // Heartbeat requested outside the regular interval.
				if err := send(1, s.Seq); err != nil {
					return err
				}
			case 7:
				return errors.New("Discord requested reconnect")
			case 9:
				if string(p.Data) != "true" {
					*s = session{}
				}
				return errors.New("invalid Discord session")
			case 11:
				pending = false
			}
		}
	}
}
