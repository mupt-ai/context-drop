package orgserver

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

// A machine joins without an invite by asking a person: `context-drop join` starts a request and
// shows a short code, the person signed in to the dashboard picks the org and approves it, and the
// machine, which has been polling with a secret only it holds, gets its credential. The server keeps
// only hashes of the code and the secret.

const (
	deviceTTL = 10 * time.Minute
	// deviceStarts caps the requests one address can start an hour, and deviceLooks the codes one
	// person can look up: a code has 40 bits, so guessing a live one is hopeless at that pace.
	deviceStarts = 30
	deviceLooks  = 60
	// deviceAlphabet has no 0, O, 1, or I, which read alike.
	deviceAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// errDeviceGone means a request to add a machine expired, was cancelled, or was already used.
var errDeviceGone = errors.New("this request expired or was cancelled; run `context-drop join` again")

// deviceCode makes a code like ABCD-EFGH.
func deviceCode() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = deviceAlphabet[int(b[i])%len(deviceAlphabet)] // 256 is a multiple of 32, so every letter is as likely
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// plainCode is a code as people type it, without the dash, spaces, or lowercase.
func plainCode(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
}

// DeviceRequest is a machine asking to join, as the person who approves it sees it.
type DeviceRequest struct {
	Machine string `json:"machine"`
	// IP is the address the request came from; OS and Version are what the machine says it runs.
	IP      string `json:"ip,omitempty"`
	OS      string `json:"os,omitempty"`
	Version string `json:"version,omitempty"`
	// Requested is when the machine asked, in Unix milliseconds.
	Requested int64 `json:"requested"`
}

// StartDevice opens a request to add a machine, and returns the code a person approves it by and the
// secret the machine polls with.
func (s *Store) StartDevice(req DeviceRequest) (code, poll string, err error) {
	if !pool.ValidMachineName(req.Machine) {
		return "", "", ErrBadName
	}
	code, poll = deviceCode(), "cdd_"+secret()
	_, err = s.db.Exec(`INSERT INTO device_codes (code_hash, poll_hash, machine, expires, ip, os, version, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		hash(plainCode(code)), hash(poll), req.Machine, time.Now().Add(deviceTTL).UnixMilli(), req.IP, req.OS, req.Version, time.Now().UnixMilli())
	return code, poll, err
}

// Device returns the request a code is for, while nobody has decided on it.
func (s *Store) Device(code string) (req DeviceRequest, err error) {
	err = s.db.QueryRow(`SELECT machine, ip, os, version, created FROM device_codes WHERE code_hash = ? AND org = '' AND expires > ?`,
		hash(plainCode(code)), time.Now().UnixMilli()).Scan(&req.Machine, &req.IP, &req.OS, &req.Version, &req.Requested)
	if db.NoRows(err) {
		return req, errDeviceGone
	}
	return req, err
}

// ApproveDevice lets the machine a code is for into org, on a person's say.
func (s *Store) ApproveDevice(code, org, userID string) (machine string, err error) {
	req, err := s.Device(code)
	if err != nil {
		return "", err
	}
	machine = req.Machine
	// The name must be free in the org, among its machines and those approved but not yet in.
	taken, err := s.Member(org, machine)
	if err == nil && !taken {
		var n int
		err = s.db.QueryRow(`SELECT count(*) FROM device_codes WHERE org = ? AND machine = ? AND expires > ?`, org, machine, time.Now().UnixMilli()).Scan(&n)
		taken = n > 0
	}
	if err != nil {
		return "", err
	}
	if taken {
		return "", fmt.Errorf("a machine named %s %w in %s; run `context-drop join --name ANOTHER-NAME` on the new one", machine, ErrExists, org)
	}
	// The machine gets a fresh ten minutes to collect: an approval in the request's last seconds
	// must not expire before the next poll.
	res, err := s.db.Exec(`UPDATE device_codes SET org = ?, user_id = ?, expires = ? WHERE code_hash = ? AND org = '' AND expires > ?`,
		org, userID, time.Now().Add(deviceTTL).UnixMilli(), hash(plainCode(code)), time.Now().UnixMilli())
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", errDeviceGone
	}
	return machine, nil
}

// CancelDevice turns a request down, while nobody has approved it.
func (s *Store) CancelDevice(code string) error {
	res, err := s.db.Exec(`DELETE FROM device_codes WHERE code_hash = ? AND org = '' AND expires > ?`, hash(plainCode(code)), time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errDeviceGone
	}
	return nil
}

// PollDevice answers the machine that started a request: approved is false while it waits, and once
// a person approved it the machine is in the org and gets its credential, once, with who approved it.
func (s *Store) PollDevice(poll string) (m pool.JoinResponse, userID string, approved bool, err error) {
	err = s.db.QueryRow(`SELECT machine, org, user_id FROM device_codes WHERE poll_hash = ? AND expires > ?`,
		hash(poll), time.Now().UnixMilli()).Scan(&m.Machine, &m.Org, &userID)
	if db.NoRows(err) {
		return m, "", false, errDeviceGone
	}
	if err != nil || m.Org == "" {
		return m, "", false, err
	}
	m.Credential = "cdm_" + secret()
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		res, err := tx.Exec(`DELETE FROM device_codes WHERE poll_hash = ?`, hash(poll))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 { // another poll took it first
			return errDeviceGone
		}
		if _, err := tx.Exec(`INSERT INTO machines (org, name, cred_hash, joined_at, added_by) VALUES (?, ?, ?, ?, ?)`, m.Org, m.Machine, hash(m.Credential), now(), userID); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES (?, ?, ?)`, m.Org, m.Machine, userID)
		return err
	})
	if db.Duplicate(err) { // the name was taken after the approval
		_, _ = s.db.Exec(`DELETE FROM device_codes WHERE poll_hash = ?`, hash(poll))
		return m, "", false, fmt.Errorf("machine %s %w in %s; choose another name with --name", m.Machine, ErrExists, m.Org)
	}
	if err != nil {
		return m, "", false, err
	}
	s.changed.Store(true)
	return m, userID, true, nil
}

func (s *Server) registerDevice(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/device/start", s.handleDeviceStart)
	mux.HandleFunc("POST /v1/device/poll", s.handleDevicePoll)
	mux.HandleFunc("GET /api/device", s.webAPI(person, s.handleWebDevice))
	mux.HandleFunc("POST /api/device", s.webAPI(person, s.handleWebDeviceDecide))
}

func deviceError(w http.ResponseWriter, err error) {
	if errors.Is(err, errDeviceGone) {
		writeError(w, http.StatusGone, "expired", err.Error())
		return
	}
	storeError(w, err)
}

// handleDeviceStart opens a request for the machine running `context-drop join`.
func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	if !s.accounts() {
		writeError(w, http.StatusBadRequest, "unsupported", "this server has no sign-in, so nobody can approve a machine in the browser")
		return
	}
	if !s.devices.allow(s.client(r), deviceStarts) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many machines from here; try again in an hour")
		return
	}
	var in struct {
		Machine string `json:"machine"`
		OS      string `json:"os"`
		Version string `json:"version"`
	}
	if !decode(w, r, &in) {
		return
	}
	code, poll, err := s.store.StartDevice(DeviceRequest{Machine: in.Machine, IP: s.client(r), OS: label(in.OS), Version: label(in.Version)})
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, pool.DeviceStart{Code: code, URL: s.consoleOrigin(r) + "/device?code=" + code, Poll: poll})
}

func (s *Server) handleDevicePoll(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Poll string `json:"poll"`
	}
	if !decode(w, r, &in) {
		return
	}
	m, userID, approved, err := s.store.PollDevice(in.Poll)
	if err != nil {
		deviceError(w, err)
		return
	}
	if !approved {
		writeJSON(w, http.StatusOK, pool.DevicePoll{})
		return
	}
	s.bind(r, m.Org, m.Machine)
	s.log.Info("machine joined", "org", m.Org, "machine", m.Machine, "by", "browser approval")
	s.record(r, m.Org, Event{Event: evMachineJoined, Actor: s.store.nameOf(userID), Target: m.Machine, Detail: joinedByApproval})
	writeJSON(w, http.StatusOK, pool.DevicePoll{Approved: true, JoinResponse: m})
}

// looked counts a person's lookups of codes, so nobody can go through them hunting for a live one.
func (s *Server) looked(w http.ResponseWriter, c webCaller) bool {
	if !s.devices.allow("user:"+c.user.ID, deviceLooks) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many codes tried; try again in an hour")
		return false
	}
	return true
}

// webDevice is a request to add a machine, as the approval page shows it.
type webDevice struct {
	DeviceRequest
	// OtherNetwork is set when the request came from another address than the person looking at it:
	// someone else may have started it, hoping they approve it without checking.
	OtherNetwork bool `json:"other_network"`
}

// handleWebDevice shows the signed-in person which machine a code asks to add, and where it asked from.
func (s *Server) handleWebDevice(w http.ResponseWriter, r *http.Request, c webCaller) {
	if !s.looked(w, c) {
		return
	}
	req, err := s.store.Device(r.URL.Query().Get("code"))
	if err != nil {
		deviceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, webDevice{DeviceRequest: req, OtherNetwork: req.IP != "" && req.IP != s.client(r)})
}

// label keeps what a machine says about itself short and printable.
func label(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40])
	}
	return s
}

// handleWebDeviceDecide approves a machine into one of the person's orgs, or turns it down.
func (s *Server) handleWebDeviceDecide(w http.ResponseWriter, r *http.Request, c webCaller) {
	var in struct {
		Code    string `json:"code"`
		Org     string `json:"org"`
		Approve bool   `json:"approve"`
	}
	if !decode(w, r, &in) || !s.looked(w, c) {
		return
	}
	if !in.Approve {
		if err := s.store.CancelDevice(in.Code); err != nil {
			deviceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.store.Role(in.Org, c.user.ID) == "" {
		writeError(w, http.StatusForbidden, "forbidden", "you are not in org "+in.Org)
		return
	}
	machine, err := s.store.ApproveDevice(in.Code, in.Org, c.user.ID)
	if err != nil {
		deviceError(w, err)
		return
	}
	s.log.Info("machine approved", "org", in.Org, "machine", machine, "user", c.user.ID)
	writeJSON(w, http.StatusOK, map[string]string{"org": in.Org, "machine": machine})
}
