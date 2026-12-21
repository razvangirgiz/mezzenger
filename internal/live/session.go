// Package live implements the unofficial Facebook Messenger client used for
// live sync and sending. It is built on go.mau.fi/mautrix-meta and is therefore
// AGPL-3.0, like the rest of this project.
package live

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

// Session stores the browser cookies that authenticate the live client. The
// file is private to the user and should be treated like a password.
type Session struct {
	Platform   string            `json:"platform"`
	Cookies    map[string]string `json:"cookies"`
	UserID     int64             `json:"user_id,omitempty"`
	Name       string            `json:"name,omitempty"`
	WADeviceID uint16            `json:"wa_device_id,omitempty"`
	SavedAt    time.Time         `json:"saved_at"`
}

// DefaultSessionPath puts the session next to the database.
func DefaultSessionPath(dbPath string) string {
	if dbPath == "" || dbPath == ":memory:" {
		return "session.json"
	}
	return filepath.Join(filepath.Dir(dbPath), "session.json")
}

// LoadSession reads a session file and checks that the cookies are usable.
func LoadSession(path string) (*Session, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read session: %w", err)
	}
	var s Session
	if err = json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse session: %w", err)
	}
	if s.Platform == "" {
		s.Platform = "messenger"
	}
	if err = ValidateCookies(s.Cookies); err != nil {
		return nil, fmt.Errorf("session cookies: %w", err)
	}
	return &s, nil
}

// SaveSession writes the cookies with owner-only permissions, replacing the
// previous file atomically.
func SaveSession(path string, s *Session) error {
	if path == "" {
		return errors.New("empty session path")
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create session directory: %w", err)
		}
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("write session: %w", err)
	}
	if _, err = f.Write(append(data, '\n')); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("write session: %w", err)
	}
	if err = f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("write session: %w", err)
	}
	if err = f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("set session permissions: %w", err)
	}
	if err = f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("write session: %w", err)
	}
	if err = os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("replace session: %w", err)
	}
	if err = os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("set session permissions: %w", err)
	}
	return nil
}

// ValidateCookies checks the three cookies Facebook requires for a web session.
func ValidateCookies(values map[string]string) error {
	var missing []string
	for _, name := range []string{"xs", "c_user", "datr"} {
		if strings.TrimSpace(values[name]) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required cookies: %s", strings.Join(missing, ", "))
	}
	if _, err := strconv.ParseInt(strings.TrimSpace(values["c_user"]), 10, 64); err != nil {
		return fmt.Errorf("c_user is not a numeric user id: %w", err)
	}
	return nil
}

func (s *Session) metaCookies() (*cookies.Cookies, error) {
	platform, err := parsePlatform(s.Platform)
	if err != nil {
		return nil, err
	}
	if err = ValidateCookies(s.Cookies); err != nil {
		return nil, err
	}
	values := make(map[cookies.MetaCookieName]string, len(s.Cookies))
	for name, value := range s.Cookies {
		values[cookies.MetaCookieName(strings.ToLower(name))] = value
	}
	c := &cookies.Cookies{Platform: platform}
	c.UpdateValues(values)
	return c, nil
}

func parsePlatform(value string) (types.Platform, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "messenger":
		return types.Messenger, nil
	case "facebook":
		return types.Facebook, nil
	default:
		return types.Unset, fmt.Errorf("platform %q: use messenger or facebook", value)
	}
}
