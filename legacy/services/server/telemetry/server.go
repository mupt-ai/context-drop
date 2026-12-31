package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
)

// maxFrames is the most of a stack that is sent.
const maxFrames = 50

// Handler passes every record to next, and reports each at error level or above to Sentry: its
// message, which code wrote, the types of the errors in it, and where it was logged from. Attribute
// values never go, since they are where names, addresses and IDs are.
func (c *Client) Handler(next slog.Handler) slog.Handler {
	if !c.Errors() {
		return next
	}
	return &handler{next: next, c: c}
}

type handler struct {
	next  slog.Handler
	c     *Client
	attrs []slog.Attr
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.report(r)
	}
	return h.next.Handle(ctx, r)
}

func (h *handler) WithAttrs(as []slog.Attr) slog.Handler {
	return &handler{next: h.next.WithAttrs(as), c: h.c, attrs: append(slices.Clone(h.attrs), as...)}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{next: h.next.WithGroup(name), c: h.c, attrs: h.attrs}
}

func (h *handler) report(r slog.Record) {
	var keys []string
	var err error
	visit := func(a slog.Attr) bool {
		keys = append(keys, a.Key)
		if e, ok := a.Value.Resolve().Any().(error); ok && err == nil {
			err = e
		}
		return true
	}
	for _, a := range h.attrs {
		visit(a)
	}
	r.Attrs(visit)
	tags := map[string]string{}
	if len(keys) > 0 {
		tags["attrs"] = strings.Join(keys, ",")
	}
	typ := "log"
	if err != nil {
		chain := errorChain(err)
		typ = chain[len(chain)-1]
		tags["error_chain"] = strings.Join(chain, " > ")
		if cause := knownCause(err); cause != "" {
			tags["cause"] = cause
		}
	}
	h.c.Report(Exception{Platform: "go", Logger: "slog", Type: typ, Value: r.Message, Mechanism: "slog", Handled: true,
		Frames: stack(func(fn string) bool {
			return strings.HasPrefix(fn, "log/slog.") || strings.HasPrefix(fn, "log.") || strings.Contains(fn, "services/server/telemetry.(*")
		}), Tags: tags})
}

// errorChain is the types an error wraps, outermost first: code's names, never its text.
func errorChain(err error) []string {
	var out []string
	for err != nil && len(out) < 8 {
		out = append(out, fmt.Sprintf("%T", err))
		switch u := err.(type) {
		case interface{ Unwrap() error }:
			err = u.Unwrap()
		case interface{ Unwrap() []error }:
			if errs := u.Unwrap(); len(errs) > 0 {
				err = errs[0]
			} else {
				err = nil
			}
		default:
			err = nil
		}
	}
	return out
}

// knownCause names a well-known sentinel an error is, whose text is the standard library's own.
func knownCause(err error) string {
	for _, k := range []struct {
		err  error
		name string
	}{
		{context.Canceled, "context.Canceled"},
		{context.DeadlineExceeded, "context.DeadlineExceeded"},
		{io.EOF, "io.EOF"},
		{io.ErrUnexpectedEOF, "io.ErrUnexpectedEOF"},
		{sql.ErrNoRows, "sql.ErrNoRows"},
		{os.ErrNotExist, "os.ErrNotExist"},
		{os.ErrDeadlineExceeded, "os.ErrDeadlineExceeded"},
		{http.ErrHandlerTimeout, "http.ErrHandlerTimeout"},
	} {
		if errors.Is(err, k.err) {
			return k.name
		}
	}
	return ""
}

// Recover reports a panic in next to Sentry, then panics on, so the server answers as it would have.
func (c *Client) Recover(next http.Handler) http.Handler {
	if !c.Errors() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v != http.ErrAbortHandler {
					c.panicked(v, r)
				}
				panic(v)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (c *Client) panicked(v any, r *http.Request) {
	value := ""
	if e, ok := v.(runtime.Error); ok {
		value = e.Error() // the runtime's own words, such as an index out of range
	}
	tags := map[string]string{"method": r.Method}
	if r.Pattern != "" {
		tags["route"] = r.Pattern // the route as code wrote it, never the address asked for
	}
	frames := stack(nil)
	for i, f := range frames { // the stack from where it panicked
		if f.Function == "runtime.gopanic" {
			frames = frames[i+1:]
			break
		}
	}
	c.Report(Exception{Platform: "go", Logger: "panic", Type: fmt.Sprintf("%T", v), Value: value, Mechanism: "panic", Frames: frames, Tags: tags})
}

// stack is the calling goroutine's stack, innermost first, without its first frames that skip says
// are the logging machinery's.
func stack(skip func(fn string) bool) []Frame {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	var out []Frame
	leading := true
	for {
		f, more := frames.Next()
		fn := f.Function
		if leading && (strings.HasPrefix(fn, "runtime.Callers") || strings.Contains(fn, "services/server/telemetry.stack") || (skip != nil && skip(fn))) {
			if !more {
				break
			}
			continue
		}
		leading = false
		out = append(out, Frame{Function: fn, File: shortFile(f.File), Line: f.Line, InApp: strings.HasPrefix(fn, "contextdrop.dev/")})
		if !more || len(out) == maxFrames {
			break
		}
	}
	return out
}

// shortFile is a source file by its package directory and name, never the path it was built at.
func shortFile(file string) string {
	if file == "" {
		return ""
	}
	return path.Join(path.Base(path.Dir(file)), path.Base(file))
}
