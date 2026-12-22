// Package browserlogin opens a separate browser window for a Facebook login
// and hands the session cookies of that window to the caller. The window runs
// on a temporary profile that is deleted afterwards, so the everyday browser
// and its logins are never read.
package browserlogin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var (
	// ErrNoBrowser means no Chromium-based browser was found.
	ErrNoBrowser = errors.New("no Chrome, Chromium, Edge or Brave was found")
	// ErrClosed means the window went away before the login was finished.
	ErrClosed = errors.New("the browser window was closed before the login finished")
)

// Cookies are the names a Facebook web session needs. Nothing else is read.
var Cookies = []string{"xs", "c_user", "datr"}

const (
	pollInterval = time.Second
	// settleTime is how long the cookies must stay the same before they are
	// tried: Facebook replaces xs while a login is still being confirmed.
	settleTime = 8 * time.Second
	// retryInterval is the pause before the same cookies are tried again.
	retryInterval = time.Minute
	closeTimeout  = 10 * time.Second
)

// Options configures one login window.
type Options struct {
	// Browser is the browser binary. Empty means the first one found.
	Browser string
	// Site is "facebook" or "messenger".
	Site string
	// Accept gets the cookies once a login looks complete. done ends the
	// window with err. Otherwise the window stays open and is asked again.
	Accept func(ctx context.Context, cookies map[string]string) (done bool, err error)
	// Waiting is told why Accept was not done yet. It may be nil.
	Waiting func(err error)

	poll, settle, retry time.Duration
}

// Run opens the window and returns when Accept is done, the window is closed
// or ctx ends. The browser is closed without logging out, because a logout
// would end the session that was just saved.
func Run(ctx context.Context, opt Options) (err error) {
	url, domain, err := site(opt.Site)
	if err != nil {
		return err
	}
	if opt.Accept == nil {
		return errors.New("browserlogin: Accept is required")
	}
	if opt.Browser == "" {
		if opt.Browser, err = Find(); err != nil {
			return err
		}
	}
	setDefault(&opt.poll, pollInterval)
	setDefault(&opt.settle, settleTime)
	setDefault(&opt.retry, retryInterval)

	profile, err := os.MkdirTemp("", "mezzenger-login-") // 0700
	if err != nil {
		return fmt.Errorf("create the browser profile: %w", err)
	}
	defer func() {
		if rmErr := removeProfile(profile); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("delete %s by hand, it still holds the login: %w", profile, rmErr))
		}
	}()
	b, err := start(opt.Browser, profile, url)
	if err != nil {
		return err
	}
	defer b.close()
	return watch(ctx, b, domain, opt)
}

func setDefault(d *time.Duration, value time.Duration) {
	if *d <= 0 {
		*d = value
	}
}

func site(name string) (url, domain string, err error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "facebook":
		return "https://www.facebook.com/", ".facebook.com", nil
	case "messenger":
		return "https://www.messenger.com/", ".messenger.com", nil
	default:
		return "", "", fmt.Errorf("platform %q: use messenger or facebook", name)
	}
}

// watch polls the window until the login is accepted.
func watch(ctx context.Context, b *browser, domain string, opt Options) error {
	var (
		last, tried       string
		lastSince, triedT time.Time
		seenPage          bool
		noPage, failures  int
	)
	ticker := time.NewTicker(opt.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.done:
			return ErrClosed
		case <-ticker.C:
		}
		cookies, err := b.cookies(ctx, domain)
		var pages int
		if err == nil {
			pages, err = b.pages(ctx)
		}
		if err != nil {
			if failures++; failures >= 10 {
				return fmt.Errorf("the browser stopped answering: %w", err)
			}
			continue
		}
		failures = 0
		if pages > 0 {
			seenPage, noPage = true, 0
		} else {
			noPage++
		}
		// On macOS the browser keeps running after its last window is closed.
		closed := seenPage && noPage >= 2

		key := ""
		if complete(cookies) {
			key = cookies["c_user"] + "\n" + cookies["xs"]
		}
		if key != last {
			last, lastSince = key, time.Now()
		}
		ready := key != "" && (closed || time.Since(lastSince) >= opt.settle)
		if ready && (key != tried || time.Since(triedT) >= opt.retry) {
			done, err := opt.Accept(ctx, cookies)
			if done {
				return err
			}
			tried, triedT = key, time.Now()
			if err != nil && opt.Waiting != nil {
				opt.Waiting(err)
			}
		}
		if closed {
			return ErrClosed
		}
	}
}

func complete(cookies map[string]string) bool {
	for _, name := range Cookies {
		if cookies[name] == "" {
			return false
		}
	}
	return true
}

// Find returns the first Chromium-based browser installed.
func Find() (string, error) {
	if runtime.GOOS == "darwin" {
		dirs := []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, "Applications"))
		}
		for _, name := range []string{"Google Chrome", "Chromium", "Microsoft Edge", "Brave Browser"} {
			for _, dir := range dirs {
				path := filepath.Join(dir, name+".app", "Contents", "MacOS", name)
				if info, err := os.Stat(path); err == nil && !info.IsDir() {
					return path, nil
				}
			}
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge", "microsoft-edge-stable", "brave-browser"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", ErrNoBrowser
}

// removeProfile deletes the profile. Helper processes of the browser can
// still write for a moment after it has exited.
func removeProfile(path string) (err error) {
	for range 20 {
		if err = os.RemoveAll(path); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}
