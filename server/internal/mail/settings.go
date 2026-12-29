package mail

import (
	"database/sql"
	"encoding/json"
	"net/http"
)

// Set by the build for the public Microsoft device-code application.
var microsoftClientID string

type application struct {
	ClientID        string `json:"client_id"`
	Secret          string `json:"client_secret,omitempty"`
	Device          bool   `json:"device"`
	Configured      bool   `json:"configured"`
	Callback        string `json:"callback"`
	DefaultClientID string `json:"default_client_id,omitempty"`
}

func (a application) effectiveMicrosoft() application {
	if a.Device {
		if a.ClientID == "" {
			a.ClientID = microsoftClientID
		}
		a.Secret = ""
	}
	return a
}

type settings struct {
	MaxAttachment int64       `json:"max_attachment"`
	MaxCache      int64       `json:"max_cache"`
	ActiveBytes   int64       `json:"active_bytes"`
	ArchivedBytes int64       `json:"archived_bytes"`
	Google        application `json:"google"`
	Microsoft     application `json:"microsoft"`
}

func (s *Service) lock(name string) func() {
	s.locksMu.Lock()
	e := s.locks[name]
	if e == nil {
		e = &lockEntry{}
		s.locks[name] = e
	}
	e.refs++
	s.locksMu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		s.locksMu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(s.locks, name)
		}
		s.locksMu.Unlock()
	}
}
func (s *Service) settings() (settings, error) {
	cfg := settings{MaxAttachment: 25 << 20, MaxCache: 5 << 30, Microsoft: application{Device: true}}
	var data []byte
	err := s.db.QueryRow("SELECT data FROM mail_settings WHERE id=1").Scan(&data)
	if err == sql.ErrNoRows {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	raw, err := s.vault.Open(data)
	if err != nil {
		return cfg, err
	}
	return cfg, json.Unmarshal(raw, &cfg)
}
func write(w http.ResponseWriter, data any) {
	writeStatus(w, http.StatusOK, data)
}
func writeStatus(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}
func fail(w http.ResponseWriter) {
	writeStatus(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
}
func (s *Service) Register(api, public *http.ServeMux) {
	api.HandleFunc("GET /api/settings", s.getSettings)
	api.HandleFunc("PUT /api/settings", s.putSettings)
	api.HandleFunc("POST /api/cache/clear", func(w http.ResponseWriter, r *http.Request) { s.cleanup(true); write(w, struct{}{}) })
	api.HandleFunc("POST /api/oauth/{id}", s.authorize)
	api.HandleFunc("GET /api/oauth/device/{attempt}", s.deviceStatus)
	public.HandleFunc("GET /oauth/{provider}", s.callback)
}
func (s *Service) getSettings(w http.ResponseWriter, r *http.Request) {
	cfg, e := s.settings()
	if e != nil {
		fail(w)
		return
	}
	cfg.Google.Configured = cfg.Google.ClientID != "" && cfg.Google.Secret != ""
	microsoft := cfg.Microsoft.effectiveMicrosoft()
	cfg.Microsoft.Configured = microsoft.ClientID != "" && (microsoft.Device || microsoft.Secret != "")
	cfg.Microsoft.DefaultClientID = microsoftClientID
	cfg.Google.Secret = ""
	cfg.Microsoft.Secret = ""
	cfg.Google.Callback = s.base + "/oauth/google"
	cfg.Microsoft.Callback = s.base + "/oauth/microsoft"
	if s.db.QueryRow("SELECT COALESCE(sum(f.size) FILTER(WHERE b.status!='archived'),0),COALESCE(sum(f.size) FILTER(WHERE b.status='archived'),0)"+filesJoin).Scan(&cfg.ActiveBytes, &cfg.ArchivedBytes) != nil {
		fail(w)
		return
	}
	write(w, cfg)
}
func (s *Service) putSettings(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	old, e := s.settings()
	cfg := old
	cfg.Google.Secret = ""
	cfg.Microsoft.Secret = ""
	if e != nil || json.NewDecoder(r.Body).Decode(&cfg) != nil || cfg.MaxAttachment < 1 || cfg.MaxAttachment > 1<<30 || cfg.MaxCache < 0 {
		fail(w)
		return
	}
	if cfg.Google.Secret == "" && cfg.Google.ClientID == old.Google.ClientID {
		cfg.Google.Secret = old.Google.Secret
	}
	if cfg.Microsoft.Secret == "" && cfg.Microsoft.ClientID == old.Microsoft.ClientID {
		cfg.Microsoft.Secret = old.Microsoft.Secret
	}
	cfg.Google.DefaultClientID = ""
	cfg.Microsoft.DefaultClientID = ""
	data, e := s.vault.Seal([]byte(encode(cfg)))
	if e != nil {
		fail(w)
		return
	}
	tx, e := s.db.Begin()
	if e != nil {
		fail(w)
		return
	}
	defer tx.Rollback()
	for provider, apps := range map[string][2]application{"gmail": {old.Google, cfg.Google}, "graph": {old.Microsoft.effectiveMicrosoft(), cfg.Microsoft.effectiveMicrosoft()}} {
		a, b := apps[0], apps[1]
		if a.ClientID != b.ClientID || a.Secret != b.Secret || a.Device != b.Device {
			if _, e = tx.Exec("UPDATE mailboxes SET last_error='reauthorize',version=version+1,secret=NULL WHERE provider=? AND status!='archived'", provider); e != nil {
				fail(w)
				return
			}
		}
	}
	if _, e = tx.Exec("INSERT OR REPLACE INTO mail_settings VALUES(1,?)", data); e != nil || tx.Commit() != nil {
		fail(w)
		return
	}
	s.cleanup(false)
	s.getSettings(w, r)
}
