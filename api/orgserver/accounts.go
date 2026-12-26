package orgserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
)

// On a server with sign-in turned on, people have accounts: they sign in with GitHub or Google and
// belong to orgs as owners or members, beside the machines. A server without it has machines only.

const accountsSchema = `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS identities (
	provider TEXT NOT NULL,
	subject TEXT NOT NULL,
	user_id TEXT NOT NULL,
	PRIMARY KEY (provider, subject)
);
CREATE TABLE IF NOT EXISTS org_members (
	org TEXT NOT NULL,
	user_id TEXT NOT NULL,
	role TEXT NOT NULL,
	added_at TEXT NOT NULL,
	PRIMARY KEY (org, user_id)
);
CREATE INDEX IF NOT EXISTS org_members_user ON org_members(user_id);
CREATE TABLE IF NOT EXISTS user_sessions (
	hash TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	expires BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS machine_owners (
	org TEXT NOT NULL,
	machine TEXT NOT NULL,
	user_id TEXT NOT NULL,
	PRIMARY KEY (org, machine)
);
CREATE TABLE IF NOT EXISTS device_codes (
	code_hash TEXT PRIMARY KEY,
	poll_hash TEXT NOT NULL UNIQUE,
	machine TEXT NOT NULL,
	org TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	expires BIGINT NOT NULL
)`

const (
	roleOwner  = "owner"
	roleMember = "member"

	userSessionTTL = 30 * 24 * time.Hour
	// peopleInviteTTL is how long a link that invites people to an org works.
	peopleInviteTTL = 7 * 24 * time.Hour
)

// User is a person with an account.
type User struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	// Photo is where the console's page finds their photo; empty when they have none.
	Photo string `json:"photo,omitempty"`
}

// SignIn returns the person a provider's account belongs to, making them the first time. The email
// must be one the provider verified: an account at another provider with the same email is the same
// person. A person's email follows the account they sign in with, so an address they gave up, which
// someone else may hold by now, stops leading to them.
func (s *Store) SignIn(provider, subject, email, name string) (User, error) {
	u, _, err := s.signIn(provider, subject, email, name, "")
	return u, err
}

// signIn commits the dashboard session (if requested) with the identity. Only
// the transaction that inserted the user can report a completed signup.
func (s *Store) signIn(provider, subject, email, name, session string) (User, bool, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if name = strings.TrimSpace(name); name == "" {
		name, _, _ = strings.Cut(email, "@")
	}
	var u User
	var created bool
	find := func(tx *db.Tx) error {
		created = false // a duplicate-key retry starts from scratch
		err := tx.QueryRow(`SELECT u.id, u.email, u.name FROM identities i JOIN users u ON u.id = i.user_id
			WHERE i.provider = ? AND i.subject = ?`, provider, subject).Scan(&u.ID, &u.Email, &u.Name)
		if err == nil && u.Email != email {
			// Unless the new address is another person's already: then each keeps their own.
			res, err := tx.Exec(`UPDATE users SET email = ? WHERE id = ? AND NOT EXISTS (SELECT 1 FROM users WHERE email = ?)`, email, u.ID, email)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				u.Email = email
			}
			return nil
		}
		if !db.NoRows(err) {
			return err
		}
		err = tx.QueryRow(`SELECT id, email, name FROM users WHERE email = ?`, email).Scan(&u.ID, &u.Email, &u.Name)
		if db.NoRows(err) {
			created = true
			u = User{ID: "u_" + newID(), Email: email, Name: name}
			_, err = tx.Exec(`INSERT INTO users VALUES (?, ?, ?, ?)`, u.ID, u.Email, u.Name, now())
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO identities VALUES (?, ?, ?)`, provider, subject, u.ID)
		return err
	}
	commit := func(tx *db.Tx) error {
		if err := find(tx); err != nil || session == "" {
			return err
		}
		_, err := tx.Exec(`INSERT INTO user_sessions VALUES (?, ?, ?)`, hash(session), u.ID, time.Now().Add(userSessionTTL).UnixMilli())
		return err
	}
	err := s.db.InTx(context.Background(), commit)
	if db.Duplicate(err) { // another server signed the same person in at the same moment
		err = s.db.InTx(context.Background(), commit)
	}
	if err != nil {
		return User{}, false, err
	}
	s.changed.Store(true)
	return u, created, nil
}

// userSession returns the person a session speaks for.
func (s *Store) userSession(tok string) (User, bool) {
	if !strings.HasPrefix(tok, "cdu_") {
		return User{}, false
	}
	var u User
	err := s.db.QueryRow(`SELECT u.id, u.email, u.name FROM user_sessions t JOIN users u ON u.id = t.user_id
		WHERE t.hash = ? AND t.expires > ?`, hash(tok), time.Now().UnixMilli()).Scan(&u.ID, &u.Email, &u.Name)
	return u, err == nil
}

// OrgRole is an org a person belongs to, and their role in it.
type OrgRole struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	// Photo is where the console's page finds the org's photo; empty when it has none.
	Photo string `json:"photo,omitempty"`
	// Name is what the org is called: the name its owners gave it, else its ID.
	Name string `json:"name"`
}

// OrgsOf lists the orgs a person belongs to.
func (s *Store) OrgsOf(userID string) ([]OrgRole, error) {
	rows, err := s.db.Query(`SELECT org, role FROM org_members WHERE user_id = ? ORDER BY org`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OrgRole{}
	for rows.Next() {
		var o OrgRole
		if err := rows.Scan(&o.ID, &o.Role); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// Role is a person's role in an org, or empty when they are not in it.
func (s *Store) Role(org, userID string) string {
	var role string
	_ = s.db.QueryRow(`SELECT role FROM org_members WHERE org = ? AND user_id = ?`, org, userID).Scan(&role)
	return role
}

// CreateOrgFor makes an org owned by a person.
func (s *Store) CreateOrgFor(org, userID string) error {
	if !orgID.MatchString(org) || org == "orgs" {
		return ErrBadName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		// Nobody needs the org's own join token: machines are approved in the browser.
		if _, err := tx.Exec(`INSERT INTO orgs VALUES (?, ?, ?)`, org, hash("cdj_"+secret()), now()); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES (?, ?, ?, ?)`, org, userID, roleOwner, now())
		return err
	})
	if db.Duplicate(err) {
		return fmt.Errorf("org %s %w; pick another name", org, ErrExists)
	}
	if err != nil {
		return err
	}
	s.changed.Store(true)
	return nil
}

// Person is someone in an org.
type Person struct {
	User
	Role    string `json:"role"`
	AddedAt string `json:"added_at"`
	// Managed is set when the tailnet's policy put them in the org: it alone changes their role or
	// takes them out.
	Managed bool `json:"managed,omitempty"`
}

// People lists an org's people, owners first.
func (s *Store) People(org string) ([]Person, error) {
	rows, err := s.db.Query(`SELECT u.id, u.email, u.name, m.role, m.added_at, m.source, COALESCE(p.version, '')
		FROM org_members m JOIN users u ON u.id = m.user_id LEFT JOIN user_photos p ON p.user_id = u.id
		WHERE m.org = ? ORDER BY CASE m.role WHEN 'owner' THEN 0 ELSE 1 END, m.added_at`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Person{}
	for rows.Next() {
		var p Person
		var source, photo string
		if err := rows.Scan(&p.ID, &p.Email, &p.Name, &p.Role, &p.AddedAt, &source, &photo); err != nil {
			return nil, err
		}
		p.Photo = personPhotoURL(p.ID, photo)
		p.Managed = source == sourceGrant
		out = append(out, p)
	}
	return out, rows.Err()
}

// AddPerson adds a person to an org as a member. The first person in an org that has none, one
// started from a machine, becomes its owner. Adding someone already in it changes nothing.
func (s *Store) AddPerson(org, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error { return addPerson(tx, org, userID) })
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

func addPerson(tx *db.Tx, org, userID string) error {
	// Holding the org's row keeps two servers from each seeing an org with nobody in it.
	var id string
	if err := tx.QueryRow(`SELECT id FROM orgs WHERE id = ?`+tx.ForUpdate(), org).Scan(&id); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM org_members WHERE org = ?`, org).Scan(&n); err != nil {
		return err
	}
	role := roleMember
	if n == 0 {
		role = roleOwner
	}
	_, err := tx.Exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES (?, ?, ?, ?) ON CONFLICT (org, user_id) DO NOTHING`, org, userID, role, now())
	return err
}

// RemovePerson takes a member out of an org. An owner is made a member first. The machines they
// added stay, but are no longer theirs: they vouch for nothing in the org now, so those machines stop
// counting as one owner's (see pool.AcceptMine), and the invites they made that nobody used, and their API
// keys, stop working.
func (s *Store) RemovePerson(org, userID string) error {
	return s.inOrg(org, func(tx *db.Tx) error {
		if role, _, err := roleIn(tx, org, userID); err != nil {
			return err
		} else if role != roleMember {
			return fmt.Errorf("member %w in org %s", ErrNotFound, org)
		}
		if _, err := tx.Exec(`DELETE FROM org_members WHERE org = ? AND user_id = ?`, org, userID); err != nil {
			return err
		}
		return disown(tx, org, userID)
	})
}

// disown ends what a person who is no longer in an org vouched for there.
func disown(tx *db.Tx, org, userID string) error {
	if _, err := tx.Exec(`DELETE FROM machine_owners WHERE org = ? AND user_id = ?`, org, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM api_keys WHERE org = ? AND user_id = ?`, org, userID); err != nil {
		return err
	}
	if err := forgetPhotoOf(tx, org, userID); err != nil {
		return err
	}
	return revokeInvitesBy(tx, org, userID)
}

// inOrg runs a change to an org's people while holding the org's row, so two servers never each see
// an owner the other is taking away.
func (s *Store) inOrg(org string, fn func(tx *db.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		var id string
		if err := tx.QueryRow(`SELECT id FROM orgs WHERE id = ?`+tx.ForUpdate(), org).Scan(&id); db.NoRows(err) {
			return fmt.Errorf("org %s %w", org, ErrNotFound)
		} else if err != nil {
			return err
		}
		return fn(tx)
	})
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// refusedError is a change an org's state does not allow.
type refusedError struct{ Msg string }

func (e *refusedError) Error() string { return e.Msg }

// errManaged refuses a change to someone the tailnet's policy put in an org.
var errManaged = &refusedError{"their place in the org comes from the tailnet policy; change it there"}

// roleIn is a person's role in an org and how many owners the org has, read inside a change to its
// people. Someone the tailnet's policy put there is not the console's to change.
func roleIn(tx *db.Tx, org, userID string) (role string, owners int, err error) {
	var source string
	if err := tx.QueryRow(`SELECT role, source FROM org_members WHERE org = ? AND user_id = ?`, org, userID).Scan(&role, &source); db.NoRows(err) {
		return "", 0, fmt.Errorf("person %w in org %s", ErrNotFound, org)
	} else if err != nil {
		return "", 0, err
	}
	if source == sourceGrant {
		return "", 0, errManaged
	}
	err = tx.QueryRow(`SELECT count(*) FROM org_members WHERE org = ? AND role = ?`, org, roleOwner).Scan(&owners)
	return role, owners, err
}

// SetRole makes a person in an org an owner or a member, and reports whether that changed anything.
// The only owner stays one: an org with people in it always has an owner.
func (s *Store) SetRole(org, userID, role string) (changed bool, err error) {
	if role != roleOwner && role != roleMember {
		return false, fmt.Errorf("%w: a role is owner or member", errBadRequest)
	}
	err = s.inOrg(org, func(tx *db.Tx) error {
		was, owners, err := roleIn(tx, org, userID)
		if err != nil || was == role {
			return err
		}
		if was == roleOwner && owners == 1 {
			return &refusedError{"this is the only owner of " + org + "; make someone else an owner first"}
		}
		changed = true
		_, err = tx.Exec(`UPDATE org_members SET role = ? WHERE org = ? AND user_id = ?`, role, org, userID)
		return err
	})
	return changed && err == nil, err
}

// Preferences maps each person in an org who chose an extension to be reached through first to its name.
func (s *Store) Preferences(org string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT user_id, prefer FROM org_members WHERE org = ? AND prefer <> ''`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var user, via string
		if err := rows.Scan(&user, &via); err != nil {
			return nil, err
		}
		out[user] = via
	}
	return out, rows.Err()
}

// SetPreference records the extension a person in an org is reached through first; empty forgets it.
func (s *Store) SetPreference(org, userID, via string) error {
	res, err := s.db.Exec(`UPDATE org_members SET prefer = ? WHERE org = ? AND user_id = ?`, via, org, userID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("person %w in org %s", ErrNotFound, org)
	}
	return nil
}

// LeaveOrg takes a person out of an org on their own say, as RemovePerson does on an owner's. The
// only owner cannot leave other people behind with nobody to run the org; alone, they can, and the org
// goes back to having machines only.
func (s *Store) LeaveOrg(org, userID string) error {
	return s.inOrg(org, func(tx *db.Tx) error {
		role, owners, err := roleIn(tx, org, userID)
		if err != nil {
			return err
		}
		if role == roleOwner && owners == 1 {
			var people int
			if err := tx.QueryRow(`SELECT count(*) FROM org_members WHERE org = ?`, org).Scan(&people); err != nil {
				return err
			}
			if people > 1 {
				return &refusedError{"you are the only owner of " + org + "; make someone else an owner before you leave"}
			}
		}
		if _, err := tx.Exec(`DELETE FROM org_members WHERE org = ? AND user_id = ?`, org, userID); err != nil {
			return err
		}
		return disown(tx, org, userID)
	})
}

// HasOwner reports whether people run an org: one started from a machine has none until someone opens
// its console, and a server without sign-in never has any. An org that is gone, or a database that
// cannot say, is an error: what asks must not take it for an org nobody owns.
func (s *Store) HasOwner(org string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT (SELECT count(*) FROM org_members m WHERE m.org = o.id AND m.role = ?) FROM orgs o WHERE o.id = ?`, roleOwner, org).Scan(&n)
	if db.NoRows(err) {
		return false, fmt.Errorf("org %s %w", org, ErrNotFound)
	}
	return n > 0, err
}

// Owners are the names of an org's owners.
func (s *Store) Owners(org string) ([]string, error) {
	people, err := s.People(org)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, p := range people {
		if p.Role == roleOwner {
			names = append(names, p.Name)
		}
	}
	return names, nil
}

// orgTables are the tables that keep an org's state under its name, the org's own row aside.
var orgTables = []string{"machines", "machine_owners", "org_members", "invites", "web_tokens", "device_codes", "approvals",
	"presence", "relay", "extension_state", "org_mcp_servers", "extension_keys", "extension_log", "audit", "chat_messages", "machine_photos", "org_photos", "agent_photos", "org_names", "org_styles", "drop_policies",
	"trends", "agent_starters", "pending_starts", "api_keys", "api_agents", "api_sends"}

// DeleteOrg removes an org and everything kept under its name, its activity log included: the name is
// free again, and whoever takes it next starts from nothing. also deletes, in the same transaction, what
// others keep for the org in this database. It returns the machines that were in it.
func (s *Store) DeleteOrg(org string, also ...func(tx *db.Tx, org string) error) (machines []string, err error) {
	var photos []string
	err = s.inOrg(org, func(tx *db.Tx) error {
		var err error
		if photos, err = photoRefs(tx, `SELECT ref FROM machine_photos WHERE org = ?
			UNION ALL SELECT ref FROM org_photos WHERE org = ? UNION ALL SELECT ref FROM agent_photos WHERE org = ?`, org, org, org); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT name FROM machines WHERE org = ? ORDER BY name`, org)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			machines = append(machines, name)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, table := range orgTables {
			if _, err := tx.Exec(`DELETE FROM `+table+` WHERE org = ?`, org); err != nil {
				return err
			}
		}
		for _, fn := range also {
			if err := fn(tx, org); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM orgs WHERE id = ?`, org)
		return err
	})
	if err == nil {
		s.dropPhotos(photos...)
	}
	return machines, err
}

// PeopleInvite makes a link code of a kind that lets one person who signs in join org, until ttl passes.
func (s *Store) PeopleInvite(kind, org, by string, ttl time.Duration) (string, time.Time, error) {
	return s.invite(kind, org, by, ttl)
}

var errNoInvite = fmt.Errorf("invite %w; ask someone in the org for a new link", ErrNotFound)

// isPeopleLink reports whether a code is a link for a person, rather than anything else.
func isPeopleLink(code string) bool {
	return strings.HasPrefix(code, peopleLink) || strings.HasPrefix(code, personLink)
}

// PeopleInviteFor finds the org a link for a person is for, or says why it can't be used.
func (s *Store) PeopleInviteFor(code string) (string, error) {
	if !isPeopleLink(code) {
		return "", errNoInvite
	}
	inv, err := liveInvite(s.db.QueryRow(inviteQuery, hash(code)), code)
	return inv.org, err
}

// JoinWithLink spends a link for one person and adds them to its org. A link that `cdrop web`
// opened on a machine nobody added also makes that machine the person's: they ran it there, and it is
// how an org started with `init` gets its first person and that person their first machine.
func (s *Store) JoinWithLink(code, userID string) (org, by string, err error) {
	if !isPeopleLink(code) {
		return "", "", errNoInvite
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		inv, err := takeInvite(tx, code, userID)
		if err != nil {
			return err
		}
		org, by = inv.org, inv.createdBy
		if err := addPerson(tx, org, userID); err != nil {
			return err
		}
		return claimMachine(tx, code, org, inv.createdBy, userID)
	})
	if err == nil {
		s.changed.Store(true)
	}
	return org, by, err
}

// SpendPersonLink uses up the link `cdrop web` opened, for a person already in its org. It claims
// the machine only when claim is set, which the person says themselves (see UnownedLinkMachine):
// someone already in the org who got hold of the link did not necessarily run it. A claim that does
// not make the machine theirs, as when someone else's came first, is refused and leaves the link.
func (s *Store) SpendPersonLink(code, userID string, claim bool) error {
	if !strings.HasPrefix(code, personLink) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.db.InTx(context.Background(), func(tx *db.Tx) error {
		inv, err := takeInvite(tx, code, userID)
		if err != nil || !claim {
			return err
		}
		if err := claimMachine(tx, code, inv.org, inv.createdBy, userID); err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRow(`SELECT user_id FROM machine_owners WHERE org = ? AND machine = ?`, inv.org, inv.createdBy).Scan(&owner); err != nil && !db.NoRows(err) {
			return err
		}
		if owner != userID {
			return &refusedError{inv.createdBy + " is someone else's now, or no longer in the org"}
		}
		return nil
	})
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// UnownedLinkMachine is the machine that opened a `cdrop web` link when nobody has added it (an org's
// first machine from before people signed in, say), or "" for any other link. Such a machine is
// nobody's, so `--allow-start mine` on it lets no other machine start agents there.
func (s *Store) UnownedLinkMachine(code string) string {
	if !strings.HasPrefix(code, personLink) {
		return ""
	}
	inv, err := liveInvite(s.db.QueryRow(inviteQuery, hash(code)), code)
	if err != nil || s.Owner(inv.org, inv.createdBy) != "" {
		return ""
	}
	return inv.createdBy
}

// claimMachine gives the machine that opened a `cdrop web` link to the person who used it, if
// nobody added that machine.
func claimMachine(tx *db.Tx, code, org, machine, userID string) error {
	if !strings.HasPrefix(code, personLink) {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO machine_owners (org, machine, user_id) SELECT org, name, ? FROM machines WHERE org = ? AND name = ?
		ON CONFLICT (org, machine) DO NOTHING`, userID, org, machine)
	return err
}
