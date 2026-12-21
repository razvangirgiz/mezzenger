package live

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

// Account is what a successful cookie login returns.
type Account struct {
	UserID   int64
	Name     string
	Threads  int
	Messages int
}

// Client is a loaded Messenger session with its initial table.
type Client struct {
	*messagix.Client
	Account types.UserInfo
	Initial *table.LSTable
}

// Load validates the cookies by loading the Messenger inbox once. The socket is
// not started and nothing is written to the archive.
func Load(ctx context.Context, s *Session, logger zerolog.Logger) (*Client, error) {
	c, err := s.metaCookies()
	if err != nil {
		return nil, err
	}
	client := messagix.NewClient(c, logger, &messagix.Config{})
	info, tbl, err := client.LoadMessagesPage(ctx)
	if err != nil {
		return nil, friendlyLoginError(err)
	}
	return &Client{Client: client, Account: info, Initial: tbl}, nil
}

// Login is Load plus a small account summary.
func Login(ctx context.Context, s *Session, logger zerolog.Logger) (Account, error) {
	lc, err := Load(ctx, s, logger)
	if err != nil {
		return Account{}, err
	}
	acct := Account{UserID: lc.Account.GetFBID(), Name: lc.Account.GetName()}
	if acct.Name == "" {
		acct.Name = lc.Account.GetUsername()
	}
	if lc.Initial != nil {
		acct.Threads, acct.Messages = tableCounts(lc.Initial)
	}
	return acct, nil
}

func tableCounts(tbl *table.LSTable) (threads, messages int) {
	threads = len(tbl.LSVerifyThreadExists) + len(tbl.LSDeleteThenInsertThread) + len(tbl.LSUpdateOrInsertThread)
	messages = len(tbl.LSInsertMessage) + len(tbl.LSUpsertMessage)
	return
}

// WatchInbox starts the Messenger inbox socket and hands each table to syncer.
// Photos and files on that socket are stored from the table. A permanent
// socket error is logged. It does not expire the encrypted session, and it
// does not write the session file. Call Disconnect when the process stops.
func (c *Client) WatchInbox(ctx context.Context, syncer *Syncer) error {
	if c == nil || c.Client == nil {
		return fmt.Errorf("live: inbox client is nil")
	}
	if syncer == nil {
		return fmt.Errorf("live: inbox syncer is nil")
	}
	c.SetEventHandler(func(ctx context.Context, evt any) {
		handleInboxEvent(ctx, syncer, evt)
	})
	return c.Connect(ctx)
}

func handleInboxEvent(ctx context.Context, syncer *Syncer, evt any) {
	if syncer == nil {
		return
	}
	switch e := evt.(type) {
	case *table.LSTable:
		if err := syncer.ApplyTable(ctx, e); err != nil {
			syncer.logger.Warn().Err(err).Msg("live: inbox table was not applied")
		}
	case *messagix.PermanentErrorEvent:
		var err error
		if e != nil {
			err = e.Err
		}
		syncer.logger.Warn().Err(err).Msg("live: inbox socket closed")
	}
}

// SessionRejected reports whether Facebook refused the saved cookies.
func SessionRejected(err error) bool {
	return err != nil && errors.Is(err, httpclient.ErrTokenInvalidated)
}

func friendlyLoginError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, httpclient.ErrTokenInvalidated) {
		return fmt.Errorf("Facebook rejected the cookies: the session is expired, invalid, or was logged out; export fresh cookies from messenger.com and try again: %w", err)
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "checkpoint"):
		return fmt.Errorf("%w: complete the security check on facebook.com, then try again", err)
	case strings.Contains(msg, "challenge"):
		return fmt.Errorf("%w: open facebook.com and clear the challenge, then try again", err)
	case strings.Contains(msg, "consent"):
		return fmt.Errorf("%w: accept the pending consent on facebook.com, then try again", err)
	case strings.Contains(msg, "rate limit") || strings.Contains(msg, "too many"):
		return fmt.Errorf("%w: Meta is rate limiting login attempts; wait a few minutes and try again", err)
	}
	return err
}
