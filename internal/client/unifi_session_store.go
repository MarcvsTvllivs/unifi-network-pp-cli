// Copyright 2026 marcvstvllivs and contributors. Licensed under Apache-2.0. See LICENSE.
//
// Hand-authored storage for the UniFi login session. Every CLI call is its own
// process, and UniFi OS answers logins with 429 after about five within a
// minute, so a session that lives only in memory fails after a few calls.
package client

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/MarcvsTvllivs/unifi-network-pp-cli/internal/config"
)

// storedSession is a credential: whoever reads it acts as the logged-in admin
// until the controller expires it. It never contains the password.
type storedSession struct {
	Cookies   map[string]string `json:"cookies"`
	CSRFToken string            `json:"csrf_token"`
}

// sessionFilePath names the stored session for one controller and one user,
// next to the config file.
func sessionFilePath(cfg *config.Config, settings config.UnifiSettings) string {
	if cfg == nil || cfg.Path == "" || !settings.HasCookieCredentials() {
		return ""
	}
	key := sha256.Sum256([]byte(settings.BaseURL() + "\n" + settings.Username))
	return filepath.Join(filepath.Dir(cfg.Path), fmt.Sprintf("session-%x.json", key[:8]))
}

// restoreSessionLocked loads the stored session. Caller must hold rt.mu. A
// missing or unreadable file just means a login is needed.
func (rt *unifiRoundTripper) restoreSessionLocked() bool {
	if rt.sessionFile == "" {
		return false
	}
	data, err := os.ReadFile(rt.sessionFile)
	if err != nil {
		return false
	}
	var st storedSession
	if json.Unmarshal(data, &st) != nil || len(st.Cookies) == 0 {
		return false
	}
	u, err := url.Parse(rt.settings.BaseURL() + "/")
	if err != nil {
		return false
	}
	cookies := make([]*http.Cookie, 0, len(st.Cookies))
	for name, value := range st.Cookies {
		cookies = append(cookies, &http.Cookie{Name: name, Value: value, Path: "/"})
	}
	rt.jar.SetCookies(u, cookies)
	rt.csrfToken = st.CSRFToken
	rt.loggedIn = true
	rt.restored = true
	return true
}

// saveSessionLocked writes the current session. Caller must hold rt.mu. A
// failure does not stop the request, but it is reported, because the next calls
// will then run into the controller's login limit.
//
// ponytail: no lock across processes. More than about five processes starting
// at once with no valid session can still hit the login limit; add a file lock
// around the login if that ever happens in practice.
func (rt *unifiRoundTripper) saveSessionLocked() {
	if rt.sessionFile == "" {
		return
	}
	if err := rt.writeSession(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not store the UniFi session, the next call has to log in again: %v\n", err)
	}
}

func (rt *unifiRoundTripper) writeSession() error {
	u, err := url.Parse(rt.settings.BaseURL() + "/")
	if err != nil {
		return err
	}
	st := storedSession{Cookies: map[string]string{}, CSRFToken: rt.csrfToken}
	for _, ck := range rt.jar.Cookies(u) {
		st.Cookies[ck.Name] = ck.Value
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := filepath.Dir(rt.sessionFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Temp file and rename, so a parallel call never reads half a session.
	// CreateTemp makes the file with mode 600.
	tmp, err := os.CreateTemp(dir, ".session-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), rt.sessionFile)
}

// ForceLogin makes c log in with the configured credentials instead of using a
// stored session. doctor needs it: it checks the password, not the session.
func ForceLogin(c *Client) {
	if rt, ok := c.HTTPClient.Transport.(*unifiRoundTripper); ok {
		rt.mu.Lock()
		rt.noRestore = true
		rt.mu.Unlock()
	}
}

// ClearSessions deletes every stored session next to the given config file.
func ClearSessions(cfg *config.Config) error {
	files, err := filepath.Glob(filepath.Join(filepath.Dir(cfg.Path), "session-*.json"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
