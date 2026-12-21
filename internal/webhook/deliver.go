package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

const (
	// postTimeout bounds one POST, connect to last byte.
	postTimeout = 10 * time.Second
	// maxText is the most text a POST carries; get_message has the rest.
	maxText = 4000
	// retryAfterWake: a waiting event last tried this long ago is tried
	// again when a new event arrives or a POST gets through.
	retryAfterWake = 30 * time.Second
	// idleWait is the fallback poll when nothing is due.
	idleWait = 5 * time.Minute
)

// backoff is the wait after the nth failure; past the end, the last value.
var backoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// Signature is the Standard Webhooks signature (standardwebhooks.com), the
// value of the webhook-signature header: "v1," and the base64 HMAC-SHA256 of
// "<id>.<timestamp>.<body>" under key (Config.Key). The timestamp is signed,
// so a captured request stops verifying once the receiver's window (Hermes:
// 5 minutes) has passed.
func Signature(id, timestamp string, body, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// DeliveryID is the webhook-id of an outbox event: the same on every retry,
// so a receiver can drop a repeat.
func DeliveryID(row int64) string { return "mz_" + strconv.FormatInt(row, 10) }

// MessagePayload is the JSON body of message_received and message_sent.
type MessagePayload struct {
	Event string `json:"event"`
	// Type repeats event under the Standard Webhooks name, which Hermes
	// reads for a route's events filter.
	Type       string `json:"type"`
	DeliveryID string `json:"delivery_id"`
	ChatID     string `json:"chat_id"`
	ChatName   string `json:"chat_name"`
	ChatKind   string `json:"chat_kind"`
	MessageID  string `json:"message_id"`
	From       string `json:"from"`
	FromName   string `json:"from_name,omitempty"`
	FromMe     bool   `json:"from_me"`
	Time       string `json:"time"`
	TS         int64  `json:"ts_ms"`
	Text       string `json:"text"`
	Truncated  bool   `json:"truncated"`
	Kind       string `json:"kind"`
	Intent     string `json:"intent,omitempty"`
}

// LivePayload is the JSON body of a live event.
type LivePayload struct {
	Event      string `json:"event"`
	Type       string `json:"type"`
	DeliveryID string `json:"delivery_id"`
	State      string `json:"state"`
	Detail     string `json:"detail,omitempty"`
	Time       string `json:"time"`
}

// Result is what one POST came to.
type Result struct {
	Status int
	Err    error
	// Retry: a timeout, an unreachable receiver, 408, 425, 429 or 5xx.
	Retry bool
	// Down: the receiver did not answer, is unavailable behind its proxy
	// (502, 503, 504), asked to slow down (429), or refuses the URL, the
	// secret or the token (401, 403, 404). The round stops rather
	// than wait out the same failure for every event behind it.
	Down bool
}

func (r Result) OK() bool { return r.Err == nil }

// Poster sends signed POSTs. Redirects are not followed: the body would go
// somewhere the URL does not name.
type Poster struct {
	Config  Config
	Version string
	Client  *http.Client
	Now     func() time.Time
}

func NewPoster(cfg Config, version string) *Poster {
	return &Poster{Config: cfg, Version: version, Now: time.Now, Client: &http.Client{
		Timeout:       postTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Post sends one event body, signed at the moment it is sent: a retry has
// the same webhook-id and a new timestamp.
func (p *Poster) Post(ctx context.Context, event, id string, body []byte) Result {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Config.URL, bytes.NewReader(body))
	if err != nil {
		return Result{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mezzenger/"+p.Version)
	ts := strconv.FormatInt(p.Now().Unix(), 10)
	req.Header.Set("X-Mezzenger-Event", event)
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", Signature(id, ts, body, p.Config.Key))
	if p.Config.Auth != "" {
		req.Header.Set("Authorization", p.Config.Auth)
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return Result{Err: fmt.Errorf("receiver did not answer: %w", err), Retry: true, Down: true}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	code := resp.StatusCode
	switch {
	case code >= 200 && code < 300:
		return Result{Status: code}
	case code == http.StatusTooManyRequests:
		return Result{Status: code, Err: errors.New("HTTP 429: the receiver asked to slow down"), Retry: true, Down: true}
	case code == http.StatusBadGateway, code == http.StatusServiceUnavailable, code == http.StatusGatewayTimeout:
		// A proxy in front of a receiver that is not running.
		return Result{Status: code, Err: fmt.Errorf("HTTP %d: the receiver is unavailable", code), Retry: true, Down: true}
	case code == http.StatusRequestTimeout, code == http.StatusTooEarly, code >= 500:
		return Result{Status: code, Err: fmt.Errorf("HTTP %d from the receiver", code), Retry: true}
	case code >= 300 && code < 400:
		return Result{Status: code, Err: fmt.Errorf("HTTP %d: the URL redirects to %q; set MEZZENGER_WEBHOOK_URL to the final address", code, resp.Header.Get("Location"))}
	// A wrong URL, secret or token is a setting being fixed, not a verdict
	// on the event: pause and keep the events, as for a receiver that is
	// down, so they go once it is put right (within the day).
	case code == http.StatusUnauthorized, code == http.StatusForbidden:
		return Result{Status: code, Err: fmt.Errorf("HTTP %d: the receiver refused the request; check its secret, or MEZZENGER_WEBHOOK_AUTH", code), Retry: true, Down: true}
	case code == http.StatusNotFound:
		// Hermes also answers 404 to a bad signature, so a route name cannot be probed.
		return Result{Status: code, Err: errors.New("HTTP 404: nothing listens at MEZZENGER_WEBHOOK_URL, or the receiver refused the signature (Hermes answers 404 to both); check the URL and MEZZENGER_WEBHOOK_SECRET"), Retry: true, Down: true}
	default:
		return Result{Status: code, Err: fmt.Errorf("HTTP %d: the receiver refused the event", code)}
	}
}

// Run posts the outbox until ctx ends. Only the live owner runs it.
func Run(ctx context.Context, st *store.Store, cfg Config, version string) {
	p := NewPoster(cfg, version)
	d := &dispatcher{st: st, cfg: cfg, poster: p, now: p.Now} // one clock for ages and signatures
	d.run(ctx)
}

type dispatcher struct {
	st     *store.Store
	cfg    Config
	poster *Poster
	now    func() time.Time
	// failing is set after a failure is logged, so a receiver that stays
	// down logs once, and its return once.
	failing bool
	// While the receiver is down nothing is posted until pauseUntil; then
	// only the oldest event is tried. downs counts the outages in a row and
	// picks the pause from backoff, so a dead receiver is probed at 1 s,
	// 5 s, 30 s, 2 min, then every 5 min, not once per waiting event.
	downs      int
	pauseUntil time.Time
}

func (d *dispatcher) run(ctx context.Context) {
	wake := d.st.WebhookWake()
	for {
		wait := d.round(ctx)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
			if !d.paused() {
				d.retryWaiting(ctx)
			}
		case <-timer.C:
		}
	}
}

// round posts every due event, oldest first, and returns how long to sleep.
func (d *dispatcher) round(ctx context.Context) time.Duration {
	if d.paused() {
		return d.pauseUntil.Sub(d.now())
	}
	for ctx.Err() == nil {
		rows, err := d.st.WebhookDue(ctx, d.now().UnixMilli(), 20)
		if err != nil {
			log.Printf("webhook: read outbox: %v", err)
			return time.Minute
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			stop, err := d.deliver(ctx, row)
			if ctx.Err() != nil {
				return 0
			}
			if err != nil {
				// The archive refused a write: try again in a minute rather
				// than post the same event in a loop.
				log.Printf("webhook: event %d: %v", row.ID, err)
				return time.Minute
			}
			if stop {
				if d.paused() {
					return d.pauseUntil.Sub(d.now())
				}
				return d.untilNext(ctx)
			}
		}
	}
	return d.untilNext(ctx)
}

func (d *dispatcher) untilNext(ctx context.Context) time.Duration {
	next, ok, err := d.st.WebhookNextDue(ctx)
	if err != nil || !ok {
		return idleWait
	}
	wait := time.Until(time.UnixMilli(next))
	switch {
	case wait < 0:
		return 0
	case wait > idleWait:
		return idleWait
	}
	return wait
}

func (d *dispatcher) paused() bool { return d.now().Before(d.pauseUntil) }

func (d *dispatcher) retryWaiting(ctx context.Context) {
	now := d.now()
	if err := d.st.WebhookRetryNow(ctx, now.UnixMilli(), now.Add(-retryAfterWake).UnixMilli()); err != nil {
		log.Printf("webhook: %v", err)
	}
}

// deliver posts one event and records the outcome. stop ends the round: the
// receiver is down or asked to slow down. err is an archive error.
func (d *dispatcher) deliver(ctx context.Context, row store.WebhookRow) (stop bool, err error) {
	if d.now().Sub(time.UnixMilli(row.CreatedMS)) >= store.WebhookMaxAge {
		// Waited a day, possibly while no serve had the webhook set: too
		// stale to wake anyone.
		return false, d.st.WebhookFailed(ctx, row.ID, d.now().UnixMilli(), "not posted: older than 24 hours")
	}
	body, skip, err := d.body(ctx, row)
	if err != nil {
		return true, err
	}
	if skip {
		return false, d.st.WebhookDrop(ctx, row.ID)
	}
	res := d.poster.Post(ctx, row.Event, DeliveryID(row.ID), body)
	if ctx.Err() != nil {
		return true, nil // shutting down: the event is posted on the next start
	}
	now := d.now()
	if res.OK() {
		if err := d.st.WebhookDelivered(ctx, row.ID, now.UnixMilli()); err != nil {
			return true, err
		}
		d.downs, d.pauseUntil = 0, time.Time{}
		if d.failing {
			d.failing = false
			log.Printf("webhook: delivering again")
			d.retryWaiting(ctx)
		}
		return false, nil
	}
	reason := res.Err.Error()
	if !d.failing {
		d.failing = true
		log.Printf("WARN webhook: %s", reason)
	}
	if !res.Retry || now.Sub(time.UnixMilli(row.CreatedMS)) >= store.WebhookMaxAge {
		if res.Retry {
			reason = "gave up after 24 hours: " + reason
		}
		return res.Down, d.st.WebhookFailed(ctx, row.ID, now.UnixMilli(), reason)
	}
	attempts := row.Attempts + 1
	wait := backoff[min(attempts, len(backoff))-1]
	if res.Down {
		d.downs++
		wait = backoff[min(d.downs, len(backoff))-1]
		d.pauseUntil = now.Add(wait)
	}
	return res.Down, d.st.WebhookRetry(ctx, row.ID, attempts, now.Add(wait).UnixMilli(), now.UnixMilli(), reason)
}

// body builds the POST for a row. skip means there is nothing to post.
func (d *dispatcher) body(ctx context.Context, row store.WebhookRow) ([]byte, bool, error) {
	if row.Event == store.WebhookLive {
		var p LivePayload
		if err := json.Unmarshal([]byte(row.Body), &p); err != nil {
			return nil, true, nil
		}
		p.Event, p.Type, p.DeliveryID = row.Event, row.Event, DeliveryID(row.ID)
		p.Time = time.UnixMilli(row.CreatedMS).UTC().Format(time.RFC3339)
		b, err := json.Marshal(p)
		return b, false, err
	}
	if !d.cfg.Wants(row.Event) {
		return nil, true, nil
	}
	m, ok, err := d.st.WebhookMessageAt(ctx, row.Arrival)
	if err != nil {
		return nil, false, err
	}
	if !ok || m.SentByTool {
		return nil, true, nil
	}
	if d.cfg.Filtered() {
		in, err := d.included(ctx, m)
		if err != nil {
			return nil, false, err
		}
		if !in {
			return nil, true, nil
		}
	}
	b, err := json.Marshal(messagePayload(row, m))
	return b, false, err
}

func (d *dispatcher) included(ctx context.Context, m store.WebhookMessage) (bool, error) {
	if d.cfg.Chats[m.ChatID] {
		return true, nil
	}
	if d.cfg.Tag == "" {
		return false, nil
	}
	return d.st.WebhookChatTagged(ctx, m.ChatID, m.SenderID, m.FromMe, d.cfg.Tag)
}

func messagePayload(row store.WebhookRow, m store.WebhookMessage) MessagePayload {
	text, cut := clip(m.Text, maxText)
	return MessagePayload{
		Event:      row.Event,
		Type:       row.Event,
		DeliveryID: DeliveryID(row.ID),
		ChatID:     m.ChatID,
		ChatName:   m.ChatName,
		ChatKind:   m.ChatKind,
		MessageID:  m.ID,
		From:       m.SenderID,
		FromName:   m.SenderName,
		FromMe:     m.FromMe,
		Time:       time.UnixMilli(m.TS).UTC().Format(time.RFC3339),
		TS:         m.TS,
		Text:       text,
		Truncated:  cut,
		Kind:       m.Kind,
		Intent:     m.Intent,
	}
}

func clip(s string, max int) (string, bool) {
	if utf8.RuneCountInString(s) <= max {
		return s, false
	}
	r := []rune(s)
	return string(r[:max]), true
}

// TestProbe is the id and body `mezzenger webhook-test` posts. The id is new
// each time, so a receiver that drops repeated ids still answers it.
func TestProbe(now time.Time) (string, []byte) {
	id := "mz_test_" + strconv.FormatInt(now.UnixNano(), 10)
	b, _ := json.Marshal(map[string]any{
		"event":       "test",
		"type":        "test",
		"delivery_id": id,
		"time":        now.UTC().Format(time.RFC3339),
		"text":        "Mezzenger webhook test",
	})
	return id, b
}
