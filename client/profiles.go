// Package client manages private cdrop profiles and their local relay daemons.
package client

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Server normalizes an organization origin. Cleartext is only for local development.
func Server(raw string) (string, error) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.HasPrefix(raw, "-") || strings.HasSuffix(u.Host, ":") || strings.ContainsAny(raw, "?#") || strings.Trim(u.Path, "/") != "" ||
		!(u.Scheme == "https" || u.Scheme == "http" && (net.ParseIP(u.Hostname()).IsLoopback() || u.Hostname() == "localhost")) {
		return "", errors.New("expected an HTTPS server origin or HTTP loopback address")
	}
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" && u.Port() == "443" || u.Scheme == "http" && u.Port() == "80" {
		host = strings.TrimSuffix(host, ":"+u.Port())
	}
	return u.Scheme + "://" + host, nil
}

type Store struct{ dir string }

// Profile is safe to display. The random generation pins discovery and invocation
// to the same login even when another process changes the active server.
type Profile struct {
	Server     string `json:"server"`
	Machine    string `json:"machine"`
	Active     bool   `json:"active"`
	generation string
}
type login struct {
	Name       string `json:"name"`
	Machine    string `json:"machine"`
	Token      string `json:"token"`
	Generation string `json:"generation"`
}
type profiles struct {
	Active  string           `json:"active"`
	Servers map[string]login `json:"servers"`
}

func Open(dir string) (Store, error) {
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Store{}, err
		}
		dir = filepath.Join(home, ".cdrop")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Store{}, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return Store{}, err
	}
	s := Store{dir}
	return s, s.checkHome()
}

func (s Store) checkHome() error {
	info, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("cdrop home must be an owned private directory (0700)")
	}
	return nil
}

func (s Store) read() (profiles, error) {
	p := profiles{Servers: map[string]login{}}
	if err := s.checkHome(); err != nil {
		return p, err
	}
	path := filepath.Join(s.dir, "profiles.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return p, errors.New("unsafe cdrop profile permissions")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if json.Unmarshal(data, &p) != nil || p.Servers == nil || p.Active != "" && p.Servers[p.Active].Generation == "" {
		return p, errors.New("invalid cdrop profiles")
	}
	seen := map[string]bool{}
	for server, l := range p.Servers {
		origin, err := Server(server)
		if err != nil || origin != server || !identifier.MatchString(strings.TrimPrefix(l.Machine, "machine:")) || !strings.HasPrefix(l.Machine, "machine:") || l.Token == "" || seen[l.Generation] || len(l.Generation) != 16 || !filepath.IsLocal(l.Generation) || filepath.Base(l.Generation) != l.Generation {
			return p, errors.New("invalid cdrop login")
		}
		seen[l.Generation] = true
	}
	return p, nil
}

func (s Store) update(fn func(*profiles) error) error {
	f, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	p, err := s.read()
	if err != nil {
		return err
	}
	if err = fn(&p); err != nil {
		return err
	}
	temp, err := os.CreateTemp(s.dir, ".profiles-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	err = json.NewEncoder(temp).Encode(p)
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(s.dir, "profiles.json"))
}

func (p profiles) profile(server string) (Profile, error) {
	if server == "" {
		server = p.Active
	}
	l, ok := p.Servers[server]
	if !ok {
		return Profile{}, errors.New("no matching login, run cdrop login SERVER or cdrop use SERVER")
	}
	return Profile{server, l.Machine, p.Active == server, l.Generation}, nil
}
func (s Store) Current() (Profile, error) {
	p, err := s.read()
	if err != nil {
		return Profile{}, err
	}
	return p.profile("")
}
func (s Store) Servers() ([]Profile, error) {
	p, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make([]Profile, 0, len(p.Servers))
	for server := range p.Servers {
		v, _ := p.profile(server)
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b Profile) int { return strings.Compare(a.Server, b.Server) })
	return out, nil
}

// MachineName resolves the display label for this exact login, not a later replacement.
func (s Store) MachineName(v Profile) (string, error) {
	l, err := s.credential(v)
	if err != nil {
		return "", err
	}
	if !identifier.MatchString(l.Name) {
		return "", errors.New("invalid machine name")
	}
	return l.Name, nil
}

func (s Store) save(server, name, machine, token string, replace bool) (v Profile, err error) {
	err = s.update(func(p *profiles) error {
		if _, exists := p.Servers[server]; exists && !replace {
			return errors.New("another login completed during setup; rerun setup")
		}
		p.Servers[server] = login{name, machine, token, rand.Text()[:16]}
		p.Active = server
		v, _ = p.profile(server)
		return nil
	})
	return
}
func (s Store) Use(raw string) (v Profile, err error) {
	server, err := Server(raw)
	if err != nil {
		return v, err
	}
	return s.selectLogin(server, "")
}

func (s Store) selectLogin(server, generation string) (v Profile, err error) {
	err = s.update(func(p *profiles) error {
		if generation != "" && p.Servers[server].Generation != generation {
			return errors.New("login changed during setup")
		}
		p.Active = server
		var e error
		v, e = p.profile(server)
		return e
	})
	return
}

// Logout forgets the specified server (empty means current). Its daemon
// observes the removed generation and closes its relay connection.
func (s Store) Logout(raw string) (v Profile, err error) {
	if raw != "" {
		raw, err = Server(raw)
		if err != nil {
			return v, err
		}
	}
	err = s.update(func(p *profiles) error {
		var e error
		v, e = p.profile(raw)
		if e != nil {
			return e
		}
		delete(p.Servers, v.Server)
		if v.Active {
			p.Active = ""
		}
		return nil
	})
	return
}
func (s Store) credential(v Profile) (login, error) {
	p, err := s.read()
	if err != nil {
		return login{}, err
	}
	l, ok := p.Servers[v.Server]
	if !ok || l.Generation != v.generation {
		return login{}, fmt.Errorf("login changed for %s", v.Server)
	}
	return l, nil
}
