package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/mods/auth"
)

// Only trusted native servers share this private runtime tree. Each tenant
// owns its socket directory, never its siblings or the parent. No browser
// request can choose a subject or a target socket.
var tenantName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}[a-z0-9]$`)

func (s *Server) listenMemberships(root, origin string) error {
	slug, ok := strings.CutSuffix(strings.TrimPrefix(origin, "https://"), ".cdrop.dev")
	if !ok || !tenantName.MatchString(slug) || origin != "https://"+slug+".cdrop.dev" {
		return fmt.Errorf("invalid membership origin")
	}
	path := filepath.Join(root, slug, "member.sock")
	if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	// The enclosing 0750 directory limits access to the server group.
	if err := os.Chmod(path, 0660); err != nil {
		ln.Close()
		return err
	}
	s.members = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				conn.SetDeadline(time.Now().Add(time.Second))
				var key [32]byte
				if _, err := io.ReadFull(conn, key[:]); err != nil {
					return
				}
				opened, ok := auth.MemberVisit(ctx, s.host, slug, fmt.Sprintf("%x", key))
				if ok {
					json.NewEncoder(conn).Encode(opened)
				}
			}()
		}
	}()
	return nil
}

func membershipLookup(root string) func(context.Context, string) ([]string, error) {
	return func(ctx context.Context, subject string) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		type match struct {
			slug   string
			opened int64
		}
		results := make([]match, len(entries))
		var wg sync.WaitGroup
		limit := make(chan struct{}, 16)
		for i, entry := range entries {
			slug := entry.Name()
			if !entry.IsDir() || !tenantName.MatchString(slug) {
				continue
			}
			limit <- struct{}{}
			if ctx.Err() != nil {
				<-limit
				break
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-limit }()
				// One stalled server must not deny sign-in at its neighbors.
				if opened, ok := visit(ctx, filepath.Join(root, slug, "member.sock"), slug, subject); ok {
					results[i] = match{slug, opened}
				}
			}()
		}
		wg.Wait()
		found := slices.DeleteFunc(results, func(m match) bool { return m.slug == "" })
		slices.SortStableFunc(found, func(a, b match) int { return cmp.Compare(b.opened, a.opened) })
		out := make([]string, 0, len(found))
		for _, m := range found {
			out = append(out, m.slug)
		}
		return out, nil
	}
}

func visit(ctx context.Context, path, slug, subject string) (int64, bool) {
	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return 0, false
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if short := time.Now().Add(time.Second); short.Before(deadline) {
		deadline = short
	}
	conn.SetDeadline(deadline)
	key := sha256.Sum256([]byte(slug + ":" + subject))
	if _, err := conn.Write(key[:]); err != nil {
		return 0, false
	}
	var opened int64
	err = json.NewDecoder(conn).Decode(&opened)
	return opened, err == nil
}
