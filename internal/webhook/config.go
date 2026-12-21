// Package webhook posts live Messenger events to one URL, signed with a
// shared secret. The events wait in the archive's outbox (store/webhook.go),
// so a restart loses none; only the process that holds the live lock posts
// them.
package webhook

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Events are the event names MEZZENGER_WEBHOOK_EVENTS accepts.
var Events = []string{store.WebhookMessageReceived, store.WebhookMessageSent, store.WebhookLive}

// minSecret is the shortest plain secret accepted (32 hex characters is 128
// bits); minKey is the shortest key a whsec_ secret may decode to.
const (
	minSecret = 32
	minKey    = 16
)

// Config is the webhook as the environment sets it. The zero value is off.
type Config struct {
	URL    string
	Secret string
	// Key is the HMAC key: a whsec_ secret decoded from base64, as Standard
	// Webhooks libraries and Hermes do, else the secret's bytes.
	Key []byte
	// Auth, when set, is sent as the Authorization header beside the
	// signature, for a receiver that only accepts its own token.
	Auth   string
	Events []string
	// Chats and Tag filter message events. Neither set posts every chat.
	Chats map[string]bool
	Tag   string
}

// Enabled reports a configured webhook.
func (c Config) Enabled() bool { return c.URL != "" }

// Wants reports whether event is announced.
func (c Config) Wants(event string) bool {
	for _, e := range c.Events {
		if e == event {
			return true
		}
	}
	return false
}

// Filtered reports a chat filter: only listed chats or tagged people.
func (c Config) Filtered() bool { return c.Chats != nil || c.Tag != "" }

// Target is the URL without its path, query or credentials, safe to show.
func (c Config) Target() string {
	u, err := url.Parse(c.URL)
	if err != nil {
		return "(invalid url)"
	}
	return u.Scheme + "://" + u.Host
}

// Describe is one line for the overview and doctor.
func (c Config) Describe() string {
	if !c.Enabled() {
		return "off"
	}
	parts := []string{"on: " + c.Target(), strings.Join(c.Events, ",")}
	if c.Chats != nil {
		parts = append(parts, fmt.Sprintf("%d listed chats", len(c.Chats)))
	}
	if c.Tag != "" {
		parts = append(parts, "people tagged "+c.Tag)
	}
	if c.Auth != "" {
		parts = append(parts, "with auth header")
	}
	return strings.Join(parts, ", ")
}

// FromEnv reads the MEZZENGER_WEBHOOK_* variables. No URL means off. A URL
// without a usable secret, or an unknown event, is an error: a webhook that
// is meant to be on should not silently stay off.
func FromEnv() (Config, error) {
	return parse(os.LookupEnv)
}

func parse(lookup func(string) (string, bool)) (Config, error) {
	getenv := func(name string) string {
		v, _ := lookup(name)
		return v
	}
	var c Config
	raw := strings.TrimSpace(getenv("MEZZENGER_WEBHOOK_URL"))
	if raw == "" || strings.EqualFold(raw, "off") {
		return Config{}, nil
	}
	if err := checkURL(raw); err != nil {
		return Config{}, err
	}
	c.URL = raw
	c.Secret = strings.TrimSpace(getenv("MEZZENGER_WEBHOOK_SECRET"))
	if rest, ok := strings.CutPrefix(c.Secret, "whsec_"); ok {
		// Strict, padded base64, as Hermes decodes it.
		key, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			return Config{}, errors.New("MEZZENGER_WEBHOOK_SECRET starts with whsec_ but the rest is not base64; paste the secret exactly as the receiver shows it")
		}
		if len(key) < minKey {
			return Config{}, fmt.Errorf("MEZZENGER_WEBHOOK_SECRET: the whsec_ key is %d bytes, want at least %d", len(key), minKey)
		}
		c.Key = key
	} else {
		if len(c.Secret) < minSecret {
			return Config{}, fmt.Errorf("MEZZENGER_WEBHOOK_SECRET must be at least %d characters; make one with: openssl rand -hex 32", minSecret)
		}
		c.Key = []byte(c.Secret)
	}
	c.Auth = strings.TrimSpace(getenv("MEZZENGER_WEBHOOK_AUTH"))
	if strings.ContainsAny(c.Auth, "\r\n") {
		return Config{}, errors.New("MEZZENGER_WEBHOOK_AUTH must be one line")
	}
	events, err := parseEvents(getenv("MEZZENGER_WEBHOOK_EVENTS"))
	if err != nil {
		return Config{}, err
	}
	c.Events = events
	// Set but blank is an empty list: no chat is posted, only live events.
	if v, ok := lookup("MEZZENGER_WEBHOOK_CHATS"); ok {
		c.Chats = map[string]bool{}
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				c.Chats[id] = true
			}
		}
	}
	if v := strings.TrimPrefix(strings.TrimSpace(getenv("MEZZENGER_WEBHOOK_TAG")), "#"); v != "" {
		tag, err := store.ParseContactTag(v)
		if err != nil {
			return Config{}, fmt.Errorf("MEZZENGER_WEBHOOK_TAG: %w", err)
		}
		c.Tag = tag.String()
	}
	return c, nil
}

func parseEvents(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{store.WebhookMessageReceived}, nil
	}
	seen := map[string]bool{}
	for _, name := range strings.Split(raw, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		switch {
		case name == "":
		case name == "all":
			for _, e := range Events {
				seen[e] = true
			}
		case known(name):
			seen[name] = true
		default:
			return nil, fmt.Errorf("MEZZENGER_WEBHOOK_EVENTS: unknown event %q; use %s or all", name, strings.Join(Events, ", "))
		}
	}
	if len(seen) == 0 {
		return []string{store.WebhookMessageReceived}, nil
	}
	out := make([]string, 0, len(seen))
	for e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return order(out[i]) < order(out[j]) })
	return out, nil
}

func known(name string) bool { return order(name) >= 0 }

func order(name string) int {
	for i, e := range Events {
		if e == name {
			return i
		}
	}
	return -1
}

// checkURL wants https, or plain http to this machine, the local network or
// a Tailscale peer: a message must not cross the internet in clear text.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("MEZZENGER_WEBHOOK_URL %q is not a URL", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if localHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("MEZZENGER_WEBHOOK_URL: use https, or http only to this machine, the local network or Tailscale (%s)", u.Hostname())
	default:
		return fmt.Errorf("MEZZENGER_WEBHOOK_URL: scheme %q, want https", u.Scheme)
	}
}

// tailnet is the range Tailscale gives its peers (100.64.0.0/10).
var tailnet = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n
}()

// localHost is an address plain http may use. A name without a dot is not
// enough: a DNS search domain can turn it into a public host.
func localHost(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		return host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".ts.net")
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || tailnet.Contains(ip)
}
