package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/browserlogin"
	"github.com/razvangirgiz/mezzenger/internal/live"
)

// loginWindowTimeout is how long the browser window waits for the owner.
const loginWindowTimeout = 15 * time.Minute

func loginCmd(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file; the session is stored next to it")
	cookieFile := fs.String("cookies", "", "file with Facebook cookies (JSON, Netscape, header or cURL), instead of the browser window")
	browser := fs.String("browser", "", "Chromium-based browser to open (default: the first one found)")
	platform := fs.String("platform", "facebook", "site to log in to, or the site the cookies come from: facebook or messenger")
	sessionPath := fs.String("session", "", "session file path (default next to the database)")
	fs.Parse(args)

	path := *sessionPath
	if path == "" {
		path = live.DefaultSessionPath(*db)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	in := loginTo{path: path, platform: *platform, check: func(ctx context.Context, s *live.Session) (live.Account, error) {
		return live.Login(ctx, s, newLiveLogger())
	}}
	if old, err := live.LoadSession(path); err == nil {
		in.owner = old.UserID
	}

	var account live.Account
	var err error
	if strings.TrimSpace(*cookieFile) != "" {
		account, err = in.withFile(ctx, *cookieFile)
	} else {
		fmt.Println("A separate browser window opens now. Log in to Facebook there and leave the window open.")
		fmt.Println("Mezzenger then saves that login next to the archive and closes the window. The saved login gives full access to your account. Your everyday browser is not read.")
		account, err = in.withWindow(ctx, *browser)
	}
	if err != nil {
		stop()
		log.Fatal(err)
	}
	if account.Name != "" {
		fmt.Printf("Logged in as %s (%d).\n", account.Name, account.UserID)
	} else {
		fmt.Printf("Logged in as user %d.\n", account.UserID)
	}
	fmt.Printf("Initial page: %d threads, %d messages.\n", account.Threads, account.Messages)
	fmt.Printf("Session saved to %s with mode 0600.\n", path)
	if in.owner != 0 {
		fmt.Println("A server that is already running connects with it within a few seconds.")
	} else {
		fmt.Println("Restart your MCP client, so its server starts the live connection.")
	}
}

// loginTo checks a login and saves it as the session at path.
type loginTo struct {
	path     string
	platform string
	owner    int64 // the account the session belonged to until now, or 0
	check    func(context.Context, *live.Session) (live.Account, error)
}

// errOtherAccount stops a login that would mix two people's messages.
var errOtherAccount = errors.New("this is not the account the archive is connected to; nothing was saved. Log in to the same account, or use a separate archive with -db")

func (l loginTo) save(ctx context.Context, cookies map[string]string) (live.Account, error) {
	session := &live.Session{Platform: l.platform, Cookies: cookies, SavedAt: time.Now()}
	account, err := l.check(ctx, session)
	if err != nil {
		return live.Account{}, err
	}
	if l.owner != 0 && account.UserID != l.owner {
		return live.Account{}, errOtherAccount
	}
	session.UserID = account.UserID
	session.Name = account.Name
	return account, live.SaveSession(l.path, session)
}

func (l loginTo) withFile(ctx context.Context, file string) (live.Account, error) {
	data, err := readCookieFile(file)
	if err != nil {
		return live.Account{}, err
	}
	cookies, err := live.ParseCookies(data)
	if err != nil {
		return live.Account{}, err
	}
	if err = live.ValidateCookies(cookies); err != nil {
		return live.Account{}, err
	}
	return l.save(ctx, cookies)
}

func (l loginTo) withWindow(ctx context.Context, browser string) (live.Account, error) {
	ctx, cancel := context.WithTimeout(ctx, loginWindowTimeout)
	defer cancel()
	var account live.Account
	err := browserlogin.Run(ctx, browserlogin.Options{
		Browser: browser,
		Site:    l.platform,
		Accept: func(ctx context.Context, cookies map[string]string) (bool, error) {
			got, err := l.save(ctx, cookies)
			if err != nil {
				return errors.Is(err, errOtherAccount), err
			}
			account = got
			return true, nil
		},
		Waiting: func(err error) {
			fmt.Printf("Not logged in yet, still waiting: %v\n", err)
		},
	})
	switch {
	case errors.Is(err, browserlogin.ErrNoBrowser):
		return account, fmt.Errorf("%w; name one with -browser, or use -cookies (see docs/live.md)", err)
	case errors.Is(err, context.DeadlineExceeded):
		return account, fmt.Errorf("nobody logged in within %d minutes; run mezzenger login again", int(loginWindowTimeout.Minutes()))
	}
	return account, err
}

func readCookieFile(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(os.Stdin)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read cookies %s: %w", path, err)
	}
	return data, nil
}

// notifyDesktop shows a notification on this computer. It is best effort: the
// same news is in the log, in the status tools and on the webhook.
func notifyDesktop(title, text string) {
	if strings.TrimSpace(os.Getenv("MEZZENGER_NOTIFY")) == "0" {
		return
	}
	var name string
	var args []string
	if runtime.GOOS == "darwin" {
		// The text is passed as arguments, not as script source.
		name = "osascript"
		args = []string{"-e", "on run argv", "-e", "display notification (item 2 of argv) with title \"Mezzenger\" subtitle (item 1 of argv)", "-e", "end run", title, text}
	} else {
		name = "notify-send"
		args = []string{"--app-name=Mezzenger", title, text}
	}
	go func() {
		defer live.Recover("desktop notification")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, name, args...).Run()
	}()
}
