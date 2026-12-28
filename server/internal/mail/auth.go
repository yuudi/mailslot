package mail

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
	"golang.org/x/oauth2"
)

type oauthFailure string

func (e oauthFailure) Error() string { return string(e) }

const (
	oauthNotConfigured  oauthFailure = "oauth_not_configured"
	oauthMailboxGone    oauthFailure = "oauth_mailbox_unavailable"
	oauthUnexpected     oauthFailure = "oauth_unexpected_callback"
	oauthMissingState   oauthFailure = "oauth_missing_state"
	oauthInvalidState   oauthFailure = "oauth_invalid_state"
	oauthMissingCode    oauthFailure = "oauth_missing_code"
	oauthProviderError  oauthFailure = "oauth_provider_error"
	oauthDeviceStart    oauthFailure = "oauth_device_start_failed"
	oauthDeviceFailed   oauthFailure = "oauth_device_failed"
	oauthDeviceExpired  oauthFailure = "oauth_device_expired"
	oauthDeviceGone     oauthFailure = "oauth_device_attempt_unavailable"
	oauthDeviceClient   oauthFailure = "oauth_device_client_rejected"
	oauthDenied         oauthFailure = "oauth_access_denied"
	oauthExchangeFailed oauthFailure = "oauth_exchange_failed"
	oauthGrantRejected  oauthFailure = "oauth_grant_rejected"
	oauthClientRejected oauthFailure = "oauth_client_rejected"
	oauthNoRefreshToken oauthFailure = "oauth_no_refresh_token"
	oauthAccountDiffers oauthFailure = "oauth_account_mismatch"
	oauthProfileFailed  oauthFailure = "oauth_profile_failed"
	oauthMailboxChanged oauthFailure = "oauth_mailbox_changed"
	oauthSaveFailed     oauthFailure = "oauth_save_failed"
)

var oauthMessages = map[oauthFailure]string{
	oauthNotConfigured:  "Configure the provider’s OAuth application in Settings before authorizing.",
	oauthMailboxGone:    "This mailbox is unavailable. Refresh the mailbox list and try again.",
	oauthUnexpected:     "The provider returned an error without a Mailslot Web OAuth session. For device authorization, return to Mailslot and check the mailbox status. For Web OAuth, start again from the mailbox’s Authorize button.",
	oauthMissingState:   "The Web OAuth callback is missing state. Start from the mailbox’s Authorize button and check that your proxy preserves the complete callback query string.",
	oauthInvalidState:   "This Web OAuth session is invalid, expired, or already used. Start again from the mailbox’s Authorize button on the same Mailslot instance.",
	oauthMissingCode:    "The provider returned no usable authorization code. Start again from Mailslot.",
	oauthProviderError:  "The provider rejected authorization. Check the application’s account types, permissions, and registered redirect URI.",
	oauthDeviceStart:    "Could not start device authorization. Check the Microsoft application settings and server connectivity.",
	oauthDeviceFailed:   "Could not complete device authorization. Check the Microsoft application settings and try a new code.",
	oauthDeviceExpired:  "The device code expired. Start authorization again to get a new code.",
	oauthDeviceGone:     "This device authorization is unavailable. Start again from the mailbox’s Authorize button.",
	oauthDeviceClient:   "Microsoft rejected the device application. Check the Client ID, supported account types, and Allow public client flows in Entra.",
	oauthDenied:         "Authorization was denied. Start again and approve the requested permissions.",
	oauthExchangeFailed: "The provider did not exchange the authorization code for a token. Check that the registered Web redirect URI matches Settings exactly, then start again.",
	oauthGrantRejected:  "The provider rejected the authorization code. Start again for a fresh code and check that the registered Web redirect URI matches Settings exactly.",
	oauthClientRejected: "The provider rejected the application credentials. Check the Client ID and the client secret value in Settings.",
	oauthNoRefreshToken: "The provider returned no refresh token. Check the application’s offline access configuration and authorize again.",
	oauthAccountDiffers: "The authorized account does not match this mailbox. Use the mailbox’s primary address and sign in to that account.",
	oauthProfileFailed:  "Could not verify the authorized mailbox with the provider. Check the application's delegated permissions and server connectivity.",
	oauthMailboxChanged: "The mailbox or OAuth settings changed during authorization. Start again from the mailbox’s Authorize button.",
	oauthSaveFailed:     "Could not save the authorization. Try again.",
}

func writeOAuthFailure(w http.ResponseWriter, failure oauthFailure) {
	writeOAuthDiagnostic(w, failure, "")
}

func writeOAuthDiagnostic(w http.ResponseWriter, failure oauthFailure, code string) {
	data := map[string]string{"error": string(failure), "message": oauthMessages[failure]}
	if code != "" {
		data["provider_error"] = code
	}
	writeStatus(w, http.StatusBadRequest, data)
}

func exchangeFailure(err error, fallback, clientFailure oauthFailure) (oauthFailure, string) {
	var rejected *oauth2.RetrieveError
	if errors.As(err, &rejected) {
		status := 0
		if rejected.Response != nil {
			status = rejected.Response.StatusCode
		}
		code := ""
		switch rejected.ErrorCode {
		case "invalid_request", "invalid_client", "unauthorized_client", "invalid_grant", "invalid_scope",
			"access_denied", "authorization_declined", "expired_token", "interaction_required":
			code = rejected.ErrorCode
		}
		slog.Warn("OAuth provider request failed", "operation", string(fallback), "provider_status", status, "provider_error", code)
		switch rejected.ErrorCode {
		case "invalid_client", "unauthorized_client":
			return clientFailure, code
		case "access_denied", "authorization_declined":
			return oauthDenied, code
		case "invalid_grant":
			if fallback == oauthExchangeFailed {
				return oauthGrantRejected, code
			}
		case "expired_token":
			if fallback == oauthDeviceFailed {
				return oauthDeviceExpired, code
			}
		}
		return fallback, code
	}
	return fallback, ""
}

type authorization struct {
	box      model.Mailbox
	cfg      oauth2.Config
	expires  time.Time
	verifier string
	personal bool
}

type storedOAuthToken struct {
	oauth2.Token
	MicrosoftPersonal bool `json:"microsoft_personal,omitempty"`
}

type deviceAttempt struct {
	status  string
	failure oauthFailure
	expires time.Time
}

const devicePollTimeout = 20 * time.Minute
const deviceResultTTL = 10 * time.Minute

func (s *Service) beginDeviceAttempt() string {
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	now := time.Now()
	for id, attempt := range s.devices {
		if !now.Before(attempt.expires) {
			delete(s.devices, id)
		}
	}
	id := model.ID()
	s.devices[id] = deviceAttempt{status: "pending", expires: now.Add(devicePollTimeout + deviceResultTTL)}
	return id
}

func (s *Service) finishDeviceAttempt(id string, b model.Mailbox, failure oauthFailure) {
	status := "succeeded"
	if failure != "" {
		status = "failed"
		s.recordError(b, string(failure))
	}
	s.oauthMu.Lock()
	s.devices[id] = deviceAttempt{status: status, failure: failure, expires: time.Now().Add(deviceResultTTL)}
	s.oauthMu.Unlock()
}

func (s *Service) deviceStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("attempt")
	s.oauthMu.Lock()
	attempt, ok := s.devices[id]
	if ok && !time.Now().Before(attempt.expires) {
		delete(s.devices, id)
		ok = false
	}
	s.oauthMu.Unlock()
	if !ok {
		writeStatus(w, http.StatusNotFound, map[string]string{"error": string(oauthDeviceGone), "message": oauthMessages[oauthDeviceGone]})
		return
	}
	result := map[string]string{"status": attempt.status}
	if attempt.failure != "" {
		result["error"] = string(attempt.failure)
		result["message"] = oauthMessages[attempt.failure]
	}
	write(w, result)
}

func microsoftEndpoint(personal bool) oauth2.Endpoint {
	tenant := "common"
	if personal {
		tenant = "consumers"
	}
	base := "https://login.microsoftonline.com/" + tenant + "/oauth2/v2.0/"
	return oauth2.Endpoint{AuthURL: base + "authorize", TokenURL: base + "token", DeviceAuthURL: base + "devicecode", AuthStyle: oauth2.AuthStyleInParams}
}

func (s *Service) oauthConfig(provider string) (oauth2.Config, bool, error) {
	cfg, e := s.settings()
	if e != nil {
		return oauth2.Config{}, false, e
	}
	switch provider {
	case "gmail":
		a := cfg.Google
		if a.ClientID == "" || a.Secret == "" {
			break
		}
		return oauth2.Config{ClientID: a.ClientID, ClientSecret: a.Secret, RedirectURL: s.base + "/oauth/google", Endpoint: oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token", AuthStyle: oauth2.AuthStyleInParams}, Scopes: []string{"openid", "https://www.googleapis.com/auth/gmail.readonly"}}, false, nil
	case "graph":
		a := cfg.Microsoft.effectiveMicrosoft()
		if a.ClientID == "" || !a.Device && a.Secret == "" {
			break
		}
		return oauth2.Config{ClientID: a.ClientID, ClientSecret: a.Secret, RedirectURL: s.base + "/oauth/microsoft", Endpoint: microsoftEndpoint(false), Scopes: []string{"offline_access", "User.Read", "Mail.Read"}}, a.Device, nil
	}
	return oauth2.Config{}, false, errPending
}
func (s *Service) authorize(w http.ResponseWriter, r *http.Request) {
	b, e := model.Lookup(s.db, r.PathValue("id"))
	if e != nil || b.Status == "archived" {
		writeOAuthFailure(w, oauthMailboxGone)
		return
	}
	cfg, device, e := s.oauthConfig(b.Provider)
	if e != nil {
		writeOAuthFailure(w, oauthNotConfigured)
		return
	}
	a := authorization{box: b, cfg: cfg, expires: time.Now().Add(10 * time.Minute), verifier: oauth2.GenerateVerifier()}
	if device {
		switch r.URL.Query().Get("account") {
		case "":
		case "personal":
			a.cfg.Endpoint = microsoftEndpoint(true)
			a.personal = true
		default:
			fail(w)
			return
		}
		d, e := a.cfg.DeviceAuth(context.WithValue(r.Context(), oauth2.HTTPClient, s.client))
		if e != nil {
			failure, code := exchangeFailure(e, oauthDeviceStart, oauthDeviceClient)
			writeOAuthDiagnostic(w, failure, code)
			return
		}
		if d.VerificationURI == "" || d.DeviceCode == "" || d.UserCode == "" {
			writeOAuthFailure(w, oauthDeviceStart)
			return
		}
		attempt := s.beginDeviceAttempt()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), devicePollTimeout)
			defer cancel()
			tok, e := a.cfg.DeviceAccessToken(context.WithValue(ctx, oauth2.HTTPClient, s.client), d)
			if e != nil {
				if errors.Is(e, context.DeadlineExceeded) && !d.Expiry.IsZero() && !time.Now().Before(d.Expiry) {
					s.finishDeviceAttempt(attempt, b, oauthDeviceExpired)
					return
				}
				failure, _ := exchangeFailure(e, oauthDeviceFailed, oauthDeviceClient)
				s.finishDeviceAttempt(attempt, b, failure)
				return
			}
			s.finishDeviceAttempt(attempt, b, s.attach(ctx, a, tok))
		}()
		write(w, map[string]string{"url": d.VerificationURI, "code": d.UserCode, "attempt_id": attempt})
		return
	}
	state := model.ID()
	s.oauthMu.Lock()
	for k, old := range s.pending {
		if time.Now().After(old.expires) {
			delete(s.pending, k)
		}
	}
	s.pending[state] = a
	s.oauthMu.Unlock()
	options := []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("prompt", "consent"), oauth2.S256ChallengeOption(a.verifier)}
	if b.Provider == "gmail" {
		options = append(options, oauth2.AccessTypeOffline)
	} else {
		options = append(options, oauth2.SetAuthURLParam("response_mode", "query"))
	}
	write(w, map[string]string{"url": cfg.AuthCodeURL(state, options...)})
}
func (s *Service) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	query := r.URL.Query()
	states := query["state"]
	if len(states) == 0 || len(states) == 1 && states[0] == "" {
		if query.Has("error") {
			writeOAuthFailure(w, oauthUnexpected)
		} else {
			writeOAuthFailure(w, oauthMissingState)
		}
		return
	}
	if len(states) != 1 {
		writeOAuthFailure(w, oauthInvalidState)
		return
	}
	state := states[0]
	s.oauthMu.Lock()
	a, ok := s.pending[state]
	if ok && a.cfg.RedirectURL == s.base+r.URL.Path {
		delete(s.pending, state)
	} else {
		ok = false
	}
	s.oauthMu.Unlock()
	if !ok || time.Now().After(a.expires) {
		writeOAuthFailure(w, oauthInvalidState)
		return
	}
	if query.Has("error") {
		if query.Get("error") == "access_denied" {
			writeOAuthFailure(w, oauthDenied)
		} else {
			writeOAuthFailure(w, oauthProviderError)
		}
		return
	}
	codes := query["code"]
	if len(codes) != 1 || codes[0] == "" {
		writeOAuthFailure(w, oauthMissingCode)
		return
	}
	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, s.client)
	tok, e := a.cfg.Exchange(ctx, codes[0], oauth2.VerifierOption(a.verifier))
	if e != nil {
		failure, code := exchangeFailure(e, oauthExchangeFailed, oauthClientRejected)
		writeOAuthDiagnostic(w, failure, code)
		return
	}
	if failure := s.attach(ctx, a, tok); failure != "" {
		writeOAuthFailure(w, failure)
		return
	}
	http.Redirect(w, r, s.base+"/", http.StatusSeeOther)
}
func (s *Service) attach(ctx context.Context, a authorization, t *oauth2.Token) oauthFailure {
	if t == nil || t.RefreshToken == "" {
		return oauthNoRefreshToken
	}
	b := a.box
	p := &cloud{box: b, client: s.client, token: oauth2.StaticTokenSource(t)}
	identity, e := p.Test(ctx)
	if errors.Is(e, oauthAccountDiffers) {
		return oauthAccountDiffers
	}
	if e != nil {
		return oauthProfileFailed
	}
	if identity == "" || b.Identity != "" && identity != b.Identity {
		return oauthAccountDiffers
	}
	data, e := s.vault.Seal([]byte(encode(storedOAuthToken{Token: *t, MicrosoftPersonal: a.personal})))
	if e != nil {
		return oauthSaveFailed
	}
	r, e := s.db.Exec("UPDATE mailboxes SET secret=?,identity=?,status=CASE WHEN status='pending' THEN 'active' ELSE status END,last_error='',complete=0,version=version+1 WHERE id=? AND version=? AND status!='archived'", data, identity, b.ID, b.Version)
	if e != nil {
		return oauthSaveFailed
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return oauthMailboxChanged
	}
	s.schedule(b.ID, false, false)
	return ""
}

type connector struct{ s *Service }

func (c connector) Connect(ctx context.Context, b model.Mailbox, secret []byte) (MailProvider, error) {
	switch b.Provider {
	case "imap", "gmail_imap":
		return connectIMAP(ctx, b, string(secret))
	case "gmail", "graph":
		cfg, _, e := c.s.oauthConfig(b.Provider)
		if e != nil {
			return nil, e
		}
		src := &persistentTokenSource{context.WithValue(ctx, oauth2.HTTPClient, c.s.client), c.s, b, cfg}
		return &cloud{box: b, client: c.s.client, token: oauth2.ReuseTokenSource(nil, src)}, nil
	}
	return nil, errPending
}

// Serialize refresh-token rotation across sync and concurrent downloads.
type persistentTokenSource struct {
	ctx context.Context
	s   *Service
	b   model.Mailbox
	cfg oauth2.Config
}

func (p *persistentTokenSource) Token() (*oauth2.Token, error) {
	l := p.s.lock("oauth:" + p.b.ID)
	l.Lock()
	defer l.Unlock()
	var enc []byte
	if e := p.s.db.QueryRow("SELECT secret FROM mailboxes WHERE id=? AND version=?", p.b.ID, p.b.Version).Scan(&enc); e != nil {
		return nil, e
	}
	data, e := p.s.vault.Open(enc)
	if e != nil {
		return nil, e
	}
	var token storedOAuthToken
	if e = json.Unmarshal(data, &token); e != nil {
		return nil, e
	}
	if token.Valid() {
		return &token.Token, nil
	}
	cfg := p.cfg
	if p.b.Provider == "graph" && token.MicrosoftPersonal {
		cfg.Endpoint = microsoftEndpoint(true)
	}
	next, e := cfg.TokenSource(p.ctx, &token.Token).Token()
	if e != nil {
		return nil, e
	}
	token.Token = *next
	sealed, e := p.s.vault.Seal([]byte(encode(token)))
	if e != nil {
		return nil, e
	}
	r, e := p.s.db.Exec("UPDATE mailboxes SET secret=? WHERE id=? AND version=? AND status!='archived'", sealed, p.b.ID, p.b.Version)
	if e != nil {
		return nil, e
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return nil, model.ErrStale
	}
	return next, nil
}
