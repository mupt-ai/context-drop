package mcpremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

// OAuth is what signing in to one MCP server takes: its authorization server, this server's client there,
// and what to ask for. It is kept between the sign-in's two requests, and for refreshing.
type OAuth struct {
	Issuer   string `json:"issuer"`
	AuthURL  string `json:"auth_url"`
	TokenURL string `json:"token_url"`
	Revoke   string `json:"revoke_url,omitempty"`
	// IssRequired is set when the authorization server says it names itself in its answers (RFC 9207).
	IssRequired  bool     `json:"iss_required,omitempty"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret,omitempty"`
	Basic        bool     `json:"basic,omitempty"`
	Redirect     string   `json:"redirect"`
	Resource     string   `json:"resource"`
	Scopes       []string `json:"scopes,omitempty"`
	// Given is set for a client an owner registered and gave, which is never replaced.
	Given bool `json:"given,omitempty"`
}

// Token is what signing in returned.
type Token struct {
	Access  string    `json:"access"`
	Refresh string    `json:"refresh,omitempty"`
	Expiry  time.Time `json:"expiry,omitzero"`
}

// ErrSignInAgain means the authorization server no longer honors the refresh token.
var ErrSignInAgain = errors.New("the sign-in has ended; connect it again")

// SignIn is what StartOAuth is given.
type SignIn struct {
	Endpoint string
	Redirect string
	// Metadata is this server's client ID metadata document, for authorization servers that take one;
	// empty where nobody outside can fetch it.
	Metadata string
	// Challenge is the server's WWW-Authenticate, when it is known.
	Challenge []string
	// Last is the previous sign-in, whose client and scopes are used again where they still fit.
	Last OAuth
}

// StartOAuth finds where the server at in.Endpoint has people sign in, and the client to sign in as.
func (c *Client) StartOAuth(ctx context.Context, in SignIn) (OAuth, error) {
	resource, _, err := c.protected(ctx, in)
	if err != nil {
		return OAuth{}, err
	}
	issuer := resource.AuthorizationServers[0]
	meta, err := auth.GetAuthServerMetadata(ctx, issuer, c.HTTP)
	if err != nil {
		return OAuth{}, fmt.Errorf("read the authorization server's metadata: %w", err)
	}
	if meta == nil {
		// Servers from before the metadata was required have these paths.
		base := strings.TrimRight(issuer, "/")
		meta = &oauthex.AuthServerMeta{Issuer: issuer, AuthorizationEndpoint: base + "/authorize", TokenEndpoint: base + "/token", RegistrationEndpoint: base + "/register"}
	} else if !slices.Contains(meta.CodeChallengeMethodsSupported, "S256") {
		return OAuth{}, fmt.Errorf("%s does not support PKCE with S256, which MCP requires", issuer)
	}
	out := OAuth{Issuer: meta.Issuer, AuthURL: meta.AuthorizationEndpoint, TokenURL: meta.TokenEndpoint, Revoke: meta.RevocationEndpoint,
		IssRequired: meta.AuthorizationResponseIssParameterSupported, Redirect: in.Redirect, Resource: resource.Resource}
	for _, u := range []string{out.AuthURL, out.TokenURL} {
		if err := CheckURL(u); err != nil {
			return OAuth{}, fmt.Errorf("the authorization server's %q is not an https URL", u)
		}
	}
	if out.Revoke != "" && CheckURL(out.Revoke) != nil {
		out.Revoke = ""
	}

	out.Scopes = challenged(in.Challenge, "scope")
	if len(out.Scopes) == 0 {
		out.Scopes = slices.Clone(resource.ScopesSupported)
	}
	if slices.Contains(meta.ScopesSupported, "offline_access") {
		out.Scopes = append(out.Scopes, "offline_access")
	}
	if in.Last.Issuer == out.Issuer {
		out.Scopes = append(out.Scopes, in.Last.Scopes...)
	}
	slices.Sort(out.Scopes)
	out.Scopes = slices.Compact(out.Scopes)
	return c.register(ctx, in, meta, out)
}

// register finds the client to sign in as, in the order the spec gives: one an owner gave, this server's
// metadata document, then registering one. A server on a private network registers instead where it can,
// since no authorization server out there could read its document.
func (c *Client) register(ctx context.Context, in SignIn, meta *oauthex.AuthServerMeta, out OAuth) (OAuth, error) {
	methods := meta.TokenEndpointAuthMethodsSupported
	out.Basic = !slices.Contains(methods, "client_secret_post") && (len(methods) == 0 || slices.Contains(methods, "client_secret_basic"))
	last, registers := in.Last, meta.RegistrationEndpoint != "" && CheckURL(meta.RegistrationEndpoint) == nil
	switch {
	case last.Given:
		// A client an owner gave belongs to one authorization server; its secret goes to no other.
		if last.Issuer != "" && last.Issuer != out.Issuer {
			return OAuth{}, fmt.Errorf("the server now signs people in at %s; add it again with a client for it", out.Issuer)
		}
		out.ClientID, out.ClientSecret, out.Given = last.ClientID, last.ClientSecret, true
		return out, nil
	case meta.ClientIDMetadataDocumentSupported && in.Metadata != "" && (!registers || publicURL(ctx, in.Metadata)):
		out.ClientID = in.Metadata
		return out, nil
	case last.ClientID != "" && last.ClientID != in.Metadata && last.Issuer == out.Issuer && last.Redirect == out.Redirect:
		out.ClientID, out.ClientSecret, out.Basic = last.ClientID, last.ClientSecret, last.Basic
		return out, nil
	case !registers:
		return OAuth{}, errors.New("the server takes only OAuth clients registered beforehand; add it with --client-id and --client-secret, or with --header")
	}
	method := "none"
	if len(methods) > 0 && !slices.Contains(methods, "none") {
		method = "client_secret_post"
		if out.Basic {
			method = "client_secret_basic"
		}
	}
	reg, err := oauthex.RegisterClient(ctx, meta.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
		RedirectURIs: []string{in.Redirect}, TokenEndpointAuthMethod: method, GrantTypes: []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"}, ClientName: "Context Drop", Scope: strings.Join(out.Scopes, " "), ApplicationType: "web",
	}, c.HTTP)
	if err != nil {
		return OAuth{}, fmt.Errorf("register with the authorization server: %w", err)
	}
	out.ClientID, out.ClientSecret = reg.ClientID, reg.ClientSecret
	if m := reg.TokenEndpointAuthMethod; m != "" {
		out.Basic = m == "client_secret_basic"
	}
	return out, nil
}

// protected reads the server's protected resource metadata (RFC 9728), from where its challenge says or
// the well-known places. One with none signs people in at its own origin, as older servers do.
func (c *Client) protected(ctx context.Context, in SignIn) (meta *oauthex.ProtectedResourceMetadata, found bool, err error) {
	u, err := url.Parse(in.Endpoint)
	if err != nil {
		return nil, false, err
	}
	origin := u.Scheme + "://" + u.Host
	type place struct{ at, resource string }
	var places []place
	if at := challenged(in.Challenge, "resource_metadata"); len(at) == 1 {
		places = append(places, place{at[0], in.Endpoint}, place{at[0], origin})
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		places = append(places, place{origin + "/.well-known/oauth-protected-resource/" + p, in.Endpoint})
	}
	places = append(places, place{origin + "/.well-known/oauth-protected-resource", origin}, place{origin + "/.well-known/oauth-protected-resource", in.Endpoint})
	for _, p := range places {
		meta, err := oauthex.GetProtectedResourceMetadata(ctx, p.at, p.resource, c.HTTP)
		if err == nil && meta != nil && len(meta.AuthorizationServers) > 0 {
			return meta, true, nil
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
	}
	return &oauthex.ProtectedResourceMetadata{Resource: in.Endpoint, AuthorizationServers: []string{origin}}, false, nil
}

// challenged returns the space-separated values of a parameter of the server's Bearer challenge.
func challenged(headers []string, param string) []string {
	cs, err := oauthex.ParseWWWAuthenticate(headers)
	if err != nil {
		return nil
	}
	for _, c := range cs {
		if strings.EqualFold(c.Scheme, "bearer") && c.Params[param] != "" {
			return strings.Fields(c.Params[param])
		}
	}
	return nil
}

func (o OAuth) config() *oauth2.Config {
	style := oauth2.AuthStyleInParams
	if o.Basic && o.ClientSecret != "" {
		style = oauth2.AuthStyleInHeader
	}
	return &oauth2.Config{ClientID: o.ClientID, ClientSecret: o.ClientSecret, RedirectURL: o.Redirect, Scopes: o.Scopes,
		Endpoint: oauth2.Endpoint{AuthURL: o.AuthURL, TokenURL: o.TokenURL, AuthStyle: style}}
}

// Link is where a person approves the sign-in.
func (o OAuth) Link(state, verifier string) string {
	return o.config().AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("resource", o.Resource))
}

// Finish trades the code the authorization server sent back for a token. iss is the issuer it named.
func (c *Client) Finish(ctx context.Context, o OAuth, code, verifier, iss string) (Token, error) {
	if (iss != "" || o.IssRequired) && iss != o.Issuer {
		return Token{}, fmt.Errorf("the answer came from %q, not %q", iss, o.Issuer)
	}
	tok, err := o.config().Exchange(context.WithValue(ctx, oauth2.HTTPClient, c.direct()), code,
		oauth2.VerifierOption(verifier), oauth2.SetAuthURLParam("resource", o.Resource))
	if err != nil {
		return Token{}, tokenError(err)
	}
	return Token{Access: tok.AccessToken, Refresh: tok.RefreshToken, Expiry: tok.Expiry}, nil
}

// Refresh trades t's refresh token for a new token.
func (c *Client) Refresh(ctx context.Context, o OAuth, t Token) (Token, error) {
	if t.Refresh == "" {
		return Token{}, ErrSignInAgain
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}, "resource": {o.Resource}}
	var out struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
		Error   string `json:"error"`
	}
	code, err := c.post(ctx, o, o.TokenURL, form, &out)
	if err != nil {
		return Token{}, err
	}
	if out.Error == "invalid_grant" || out.Error == "invalid_client" {
		return Token{}, ErrSignInAgain
	}
	if code != http.StatusOK || out.Access == "" {
		return Token{}, fmt.Errorf("refresh the sign-in: the authorization server answered %d", code)
	}
	next := Token{Access: out.Access, Refresh: out.Refresh}
	if next.Refresh == "" {
		next.Refresh = t.Refresh
	}
	if out.Expires > 0 {
		next.Expiry = time.Now().Add(time.Duration(out.Expires) * time.Second)
	}
	return next, nil
}

// RevokeToken ends t at the authorization server, if it has a way to.
func (c *Client) RevokeToken(ctx context.Context, o OAuth, t Token) error {
	if o.Revoke == "" || t.Access == "" {
		return nil
	}
	form := url.Values{"token": {t.Access}, "token_type_hint": {"access_token"}}
	if t.Refresh != "" {
		form = url.Values{"token": {t.Refresh}, "token_type_hint": {"refresh_token"}}
	}
	code, err := c.post(ctx, o, o.Revoke, form, nil)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("the authorization server answered %d", code)
	}
	return err
}

// direct follows no redirects, which would take a code, a token or a client's secret somewhere else.
func (c *Client) direct() *http.Client {
	hc := *c.HTTP
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &hc
}

func (c *Client) post(ctx context.Context, o OAuth, to string, form url.Values, out any) (int, error) {
	basic := o.Basic && o.ClientSecret != ""
	if !basic {
		form.Set("client_id", o.ClientID)
		if o.ClientSecret != "" {
			form.Set("client_secret", o.ClientSecret)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if basic {
		req.SetBasicAuth(url.QueryEscape(o.ClientID), url.QueryEscape(o.ClientSecret))
	}
	hc := c.direct()
	res, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	if out != nil {
		_ = json.Unmarshal(body, out)
	}
	return res.StatusCode, nil
}

// tokenError leaves out the response's body, which may hold a token.
func tokenError(err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.Response != nil {
		return fmt.Errorf("the authorization server answered %d %s", re.Response.StatusCode, re.ErrorCode)
	}
	return err
}

// Scopes are the scopes a 403 says the call needed.
func (e *StatusError) Scopes() []string {
	if e.Code != http.StatusForbidden || !slices.Equal(challenged(e.Challenge, "error"), []string{"insufficient_scope"}) {
		return nil
	}
	return challenged(e.Challenge, "scope")
}

// SignsIn reports whether the server that answered 401 with challenge says how people sign in to it.
func (c *Client) SignsIn(ctx context.Context, endpoint string, challenge []string) bool {
	meta, found, err := c.protected(ctx, SignIn{Endpoint: endpoint, Challenge: challenge})
	if err != nil {
		return false
	}
	if found {
		return true
	}
	as, err := auth.GetAuthServerMetadata(ctx, meta.AuthorizationServers[0], c.HTTP)
	return err == nil && as != nil
}
