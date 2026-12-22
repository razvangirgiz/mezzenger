// Command mezzenger serves the local message archive over the Model Context
// Protocol on stdin/stdout, and imports Facebook exports into it.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"
	zlog "github.com/rs/zerolog/log"

	"github.com/razvangirgiz/mezzenger/internal/embed"
	"github.com/razvangirgiz/mezzenger/internal/fbexport"
	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/mcpserver"
	"github.com/razvangirgiz/mezzenger/internal/mediaproc"
	"github.com/razvangirgiz/mezzenger/internal/store"
	"github.com/razvangirgiz/mezzenger/internal/webhook"
)

// version is replaced at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	log.SetFlags(0)
	log.SetPrefix("mezzenger: ")

	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "serve":
			serveCmd(args[1:])
		case "import":
			importCmd("import", args[1:], false)
		case "init":
			importCmd("init", args[1:], true)
		case "doctor":
			doctorCmd(args[1:])
		case "check-mcp":
			checkMCPCmd(args[1:])
		case "demo":
			demoCmd(args[1:])
		case "approve-draft":
			approveDraftCmd(args[1:])
		case "link-chat":
			linkChatCmd(args[1:])
		case "login":
			loginCmd(args[1:])
		case "stats":
			statsCmd(args[1:])
		case "repair-names":
			repairNamesCmd(args[1:])
		case "retry-media":
			retryMediaCmd(args[1:])
		case "webhook-test":
			webhookTestCmd(args[1:])
		case "version":
			fmt.Println(version)
		case "help", "usage":
			usage()
		default:
			fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
			usage()
			os.Exit(2)
		}
		return
	}
	serveCmd(args)
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage:
  mezzenger [-db path] [-allow-send]  serve MCP over stdin/stdout
  mezzenger import -dir <export> [...]  import a Facebook export
  mezzenger init -dir <export> [...]    import and print an MCP client config
  mezzenger doctor [-db path]           check integrity, schema and permissions
  mezzenger check-mcp [-db path] [-query word]  verify the MCP handshake and archive search
  mezzenger demo [-dir new-path]        try a private archive with fictional conversations
  mezzenger approve-draft -id N -revision N [-db path]  review and approve a draft in a terminal
  mezzenger link-chat -archive <chat> -live <chat> [-db path]  confirm and merge a live conversation
  mezzenger login -cookies <file>       validate Facebook cookies and save the session
  mezzenger stats [-db path]            print archive counts
  mezzenger repair-names [-db path]     re-read names from the Messenger inbox page
  mezzenger retry-media [-expired]      queue failed live media downloads again
  mezzenger webhook-test                post a signed probe to MEZZENGER_WEBHOOK_URL
  mezzenger version                     print the version

Serve flags:
  -allow-send  register send_message, react_to_message, edit_message and unsend_message;
               off unless this flag or MEZZENGER_ALLOW_SEND=1 is set. Every write is a draft the user approves.
  -send-client-approval-only  every send asks the user in the MCP client; approve-draft approvals are ignored
               (or MEZZENGER_SEND_CLIENT_APPROVAL_ONLY=1)
  -send-without-approval  send drafts without asking the user, for a trusted client that cannot answer
               prompts (or MEZZENGER_SEND_WITHOUT_APPROVAL=1). Limits, group rules and the journal still
               apply; -send-client-approval-only wins over it.
  Send limits (environment): MEZZENGER_SEND_MAX_PER_HOUR (default 10),
               MEZZENGER_SEND_GROUPS=off refuses group chats (default on),
               MEZZENGER_SEND_ALLOW_GROUPS=<chat_id,...> allows only these groups,
               MEZZENGER_REACT_WITHOUT_APPROVAL=1 sends reactions without the approval prompt.
               Every write is journaled to sent-messages.jsonl beside the database.
  -compact-tools=false  list every tool, not only the core ones (or MEZZENGER_COMPACT_TOOLS=0)
  -compact-output  each result once, as text, without duplicate JSON (or MEZZENGER_COMPACT_OUTPUT=1)
  Output format (environment): MEZZENGER_ANSWER_FORMAT=auto (default: text for assistant clients,
               full JSON for scripts), text, or full.
  Local media indexing (environment, all off by default):
               MEZZENGER_VISUAL_INDEX=local (vision-embed),
               MEZZENGER_OCR=local (Apple Vision on macOS, tesseract fallback),
               MEZZENGER_INDEX_DOCUMENTS=local (PDF, DOCX/XLSX/PPTX/ODF, plain text),
               MEZZENGER_TRANSCRIBE=local (whisper-cli + ffmpeg),
               MEZZENGER_WHISPER_MODEL=<path or filename>.
  Webhook (environment): MEZZENGER_WEBHOOK_URL and MEZZENGER_WEBHOOK_SECRET post new live
               messages, signed; MEZZENGER_WEBHOOK_EVENTS (message_received, message_sent, live, all),
               MEZZENGER_WEBHOOK_CHATS=<chat_id,...>, MEZZENGER_WEBHOOK_TAG=<contact tag>,
               MEZZENGER_WEBHOOK_AUTH=<Authorization header>. See docs/webhooks.md.
  -session     live session file, default next to the database
  -archive-only  serve the local archive without opening a live session
  -read-only     with -archive-only -db /absolute/file, expose only search and find_contact

Login flags:
  -cookies  JSON, Netscape, cookie header or cURL with your Facebook cookies
  -platform facebook (default) or messenger, the site the cookies come from
  -session  session file, default next to the database

Import flags:
  -dir  path to a Facebook export (or its messages directory), or a folder of
        per-conversation JSON files
  -me   your Facebook display name, as it appears in Messenger
  -v    log every imported thread
`)
}

func serveCmd(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file")
	session := fs.String("session", "", "live session file (default next to the database)")
	archiveOnly := fs.Bool("archive-only", false, "serve the archive without opening a live session")
	readOnly := fs.Bool("read-only", false, "local search only (requires -archive-only and explicit absolute -db)")
	allowSend := fs.Bool("allow-send", sendAllowed(false), "register send_message (or set MEZZENGER_ALLOW_SEND=1)")
	clientApprovalOnly := fs.Bool("send-client-approval-only", false, "ignore approve-draft approvals; every send asks the user in the MCP client (or MEZZENGER_SEND_CLIENT_APPROVAL_ONLY=1)")
	withoutApproval := fs.Bool("send-without-approval", strings.TrimSpace(os.Getenv("MEZZENGER_SEND_WITHOUT_APPROVAL")) == "1", "send drafts without asking the user; limits, group rules and the journal still apply (or MEZZENGER_SEND_WITHOUT_APPROVAL=1)")
	compactTools := fs.Bool("compact-tools", compactToolsFromEnv(), "list the core MCP tools only; the others still answer direct calls (or MEZZENGER_COMPACT_TOOLS=0 to list all)")
	compact := fs.Bool("compact-output", false, "return each tool result once, as text, without the duplicate structured JSON (or MEZZENGER_COMPACT_OUTPUT=1)")
	stats := fs.Bool("stats", false, "print archive counts and exit")
	showVersion := fs.Bool("version", false, "print the version and exit")
	fs.Parse(args)
	// flag.Parse stops at the first positional argument. Do not ignore a
	// trailing -read-only and fall through to opening a writable database.
	if fs.NArg() != 0 {
		log.Fatal("serve does not accept positional arguments")
	}

	if *showVersion {
		fmt.Println(version)
		return
	}
	if *readOnly {
		var explicitDB bool
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "db":
				explicitDB = true
			case "read-only", "archive-only":
			default:
				log.Fatalf("-%s cannot be combined with -read-only", f.Name)
			}
		})
		if !*archiveOnly || !explicitDB {
			log.Fatal("use serve -archive-only -read-only -db /absolute/file")
		}
		srv, err := mcpserver.NewArchiveReader(*db, version)
		if err != nil {
			log.Fatal(err)
		}
		if err := srv.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			log.Fatal(err)
		}
		return
	}
	st, err := openStore(*db)
	if err != nil {
		log.Fatal(err)
	}
	if *stats {
		if err := printStats(st, *db); err != nil {
			st.Close()
			log.Fatal(err)
		}
		st.Close()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go watchShutdownSignals(ctx, cancel, sig, os.Exit)
	defer signal.Stop(sig)

	sessionPath := *session
	if *archiveOnly {
		sessionPath = ""
	} else if sessionPath == "" {
		sessionPath = live.DefaultSessionPath(*db)
	}
	sendPolicy, err := mcpserver.SendPolicyFromEnv()
	if err != nil {
		st.Close()
		log.Fatal(err)
	}
	sendPolicy.ClientApprovalOnly = sendPolicy.ClientApprovalOnly || *clientApprovalOnly
	sendPolicy.WithoutApproval = *withoutApproval
	if sendPolicy.WithoutApproval && !sendPolicy.ClientApprovalOnly && !*archiveOnly && *allowSend {
		log.Print("send-without-approval: drafts are sent without asking the user")
	}
	hook, err := webhook.FromEnv()
	if err != nil {
		st.Close()
		log.Fatal(err)
	}
	err = runServe(ctx, serveConfig{
		DBPath:       *db,
		SessionPath:  sessionPath,
		AllowSend:    !*archiveOnly && *allowSend,
		Send:         sendPolicy,
		Store:        st,
		CompactTools: *compactTools,
		Compact:      *compact || os.Getenv("MEZZENGER_COMPACT_OUTPUT") == "1",
		AnswerFormat: mcpserver.AnswerFormatFromEnv(*compact),
		Webhook:      hook,
	})
	signal.Stop(sig)
	cancel()
	st.Close()
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("serve: %v", err)
	}
}

// serveConfig is one MCP process. Transport nil means stdin/stdout.
type serveConfig struct {
	DBPath       string
	SessionPath  string
	AllowSend    bool
	Send         mcpserver.SendPolicy
	Store        *store.Store
	Transport    mcp.Transport
	Version      string
	Compact      bool
	CompactTools bool
	AnswerFormat string
	// Webhook posts new live messages. Only the live owner posts.
	Webhook webhook.Config
}

// startLiveFn is the live owner startup. Tests replace it with a slow stub.
// The real function loads the Facebook inbox and opens the sockets.
var startLiveFn = startLive

// runServe answers MCP as soon as the transport is connected, then starts live
// Messenger in the background. The inbox load must not sit on the initialize
// path. The host kills a server that misses that handshake.
func runServe(ctx context.Context, cfg serveConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cfg.Store == nil {
		return errors.New("serve: no archive")
	}

	var slot *mcpserver.LiveSlot
	var liveSender mcpserver.Live
	if cfg.SessionPath != "" {
		if _, statErr := os.Stat(cfg.SessionPath); statErr == nil {
			slot = &mcpserver.LiveSlot{}
			liveSender = slot
		}
	}

	ver := cfg.Version
	if ver == "" {
		ver = version
	}
	emb, embeddingsOff := embed.FromEnv()
	var statusPath string
	if cfg.SessionPath != "" {
		statusPath = live.StatusPath(cfg.SessionPath)
	}
	var dataDir string
	if cfg.DBPath != "" {
		dataDir = filepath.Dir(cfg.DBPath)
	}
	bgEmb := backgroundEmbedder(emb, embeddingsOff)
	idxCfg := mediaproc.ConfigFromEnv(dataDir, bgEmb)
	idxCfg.Log = log.Printf
	indexer := mediaproc.NewIndexer(cfg.Store, idxCfg)
	defer indexer.Stop()

	answerFmt := cfg.AnswerFormat
	if cfg.Compact {
		answerFmt = mcpserver.AnswerFormatText
	}
	if answerFmt == "" {
		answerFmt = mcpserver.AnswerFormatAuto
	}

	// Only a model server on this machine is woken without a search request.
	var warmEmb embed.Embedder
	if h, ok := bgEmb.(*embed.HTTPEmbedder); ok {
		warmEmb = h
	}
	srv := mcpserver.New(cfg.Store, mcpserver.Options{
		Version:            ver,
		DBPath:             cfg.DBPath,
		LiveStatusPath:     statusPath,
		Logger:             slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		Live:               liveSender,
		AllowSend:          cfg.AllowSend,
		Send:               cfg.Send,
		Summarizer:         mcpserver.SummarizerFromEnv(),
		ReplyGenerator:     mcpserver.ReplyGeneratorFromEnv(),
		Embedder:           emb,
		EmbeddingsDisabled: embeddingsOff,
		WarmEmbedder:       warmEmb,
		CompactOutput:      cfg.Compact,
		CompactTools:       cfg.CompactTools,
		AnswerFormat:       answerFmt,
		Indexer:            indexer,
		Webhook:            cfg.Webhook.Describe(),
	})
	transport := cfg.Transport
	if transport == nil {
		transport = &mcp.StdioTransport{}
	}
	// Connect starts the read loop. Live work starts only after that, so a
	// slow inbox load cannot delay initialize or tools/list.
	ss, err := srv.Connect(ctx, transport, nil)
	if err != nil {
		return err
	}

	liveDone := make(chan struct{})
	close(liveDone)
	var hookOnce sync.Once
	var hookRunning sync.WaitGroup
	var indexerOnce sync.Once
	if slot != nil {
		liveDone = make(chan struct{})
		go func() {
			defer close(liveDone)
			live.MaintainLive(ctx, filepath.Dir(cfg.SessionPath), live.LiveLockRetry, func(ctx context.Context) (func(), error) {
				// The lock is ours until shutdown: post the outbox and run background indexers from here.
				hookOnce.Do(func() { startWebhook(ctx, cfg, ver, &hookRunning) })
				indexerOnce.Do(func() { indexer.Start(ctx) })
				slot.SetConnecting()
				syncer, closeLive, err := startLiveFn(ctx, cfg.Store, cfg.SessionPath, newLiveLogger())
				if err != nil || syncer == nil {
					slot.Set(nil)
					if err == nil {
						err = errors.New("live client did not start")
					}
					log.Printf("live: %v (serving the archive only)", err)
					return nil, err
				}
				syncer.SetMediaSavedHook(indexer.NotifyAttachment)
				syncer.SetMessageSavedHook(indexer.KickEmbed)
				slot.Set(syncer)
				return func() {
					slot.Set(nil)
					closeLive()
				}, nil
			})
		}()
	} else if idxCfg.OCROn || idxCfg.DocIndexOn || idxCfg.TranscribeOn || idxCfg.VisualOn || idxCfg.Embedder != nil {
		indexer.Start(ctx)
	}

	ssClosed := make(chan error, 1)
	go func() {
		ssClosed <- ss.Wait()
	}()
	var runErr error
	select {
	case <-ctx.Done():
		_ = ss.Close()
		runErr = ctx.Err()
		<-ssClosed
	case runErr = <-ssClosed:
	}
	cancel()
	<-liveDone
	hookRunning.Wait()
	return runErr
}

// startWebhook runs in the live owner, before live stores a message. A
// process without the webhook environment leaves the outbox alone: another
// client may run serve on this archive with it. Events older than a day are
// never posted, so a webhook turned on again later does not post a stale
// backlog. Events this process no longer announces are dropped.
func startWebhook(ctx context.Context, cfg serveConfig, ver string, running *sync.WaitGroup) {
	if !cfg.Webhook.Enabled() {
		if ws, err := cfg.Store.WebhookStatus(ctx); err == nil && ws.Waiting > 0 {
			log.Printf("webhook: not set for this process; %d events wait for a serve that has MEZZENGER_WEBHOOK_URL", ws.Waiting)
		}
		return
	}
	events := cfg.Webhook.Events
	if n, err := cfg.Store.WebhookCancel(ctx, events); err != nil {
		log.Printf("webhook: %v", err)
	} else if n > 0 {
		log.Printf("webhook: dropped %d waiting events that are no longer posted", n)
	}
	cfg.Store.EnableWebhook(events)
	log.Printf("webhook: %s", cfg.Webhook.Describe())
	running.Add(1)
	go func() {
		defer running.Done()
		defer live.Recover("webhook")
		webhook.Run(ctx, cfg.Store, cfg.Webhook, ver)
	}()
}

func importCmd(name string, args []string, printConfig bool) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file")
	dir := fs.String("dir", "", "path to the Facebook export, or a folder of conversation JSON files")
	me := fs.String("me", "", "your Facebook display name, as it appears in Messenger")
	verbose := fs.Bool("v", false, "log every imported thread")
	fs.Parse(args)

	if strings.TrimSpace(*dir) == "" {
		fmt.Fprintf(os.Stderr, "%s: -dir is required\n", name)
		fs.Usage()
		os.Exit(2)
	}
	owner, err := resolveOwner(*dir, *me)
	if err != nil {
		log.Fatal(err)
	}
	st, err := openStore(*db)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	opts := fbexport.Options{Root: *dir, Me: owner}
	if *verbose {
		opts.Log = func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		}
	}
	stats, err := fbexport.Import(ctx, st, opts)
	if err != nil {
		log.Fatal(err)
	}
	printImportSummary(st, stats, *db)
	if printConfig {
		printMCPConfig(*db, false)
	}
}

// watchShutdownSignals cancels ctx on the first SIGINT or SIGTERM. A second
// signal exits, so a hung disconnect cannot keep the process alive. If ctx
// ends on its own, the wait returns and the process can finish cleanup.
func watchShutdownSignals(ctx context.Context, cancel context.CancelFunc, sig <-chan os.Signal, exit func(int)) {
	select {
	case <-sig:
		log.Printf("shutting down")
		cancel()
	case <-ctx.Done():
		return
	}
	<-sig
	log.Printf("second signal, exiting")
	exit(1)
}

// Background jobs can process the entire backlog without a search request.
// Keep automatic HTTP work on loopback. Explicit search retains its configured endpoint.
func backgroundEmbedder(emb embed.Embedder, disabled bool) embed.Embedder {
	if disabled || emb == nil || strings.HasPrefix(emb.Name(), "local-hash") {
		return nil
	}
	h, ok := emb.(*embed.HTTPEmbedder)
	if !ok {
		return emb
	}
	u, err := url.Parse(h.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil
	}
	if host := u.Hostname(); !strings.EqualFold(host, "localhost") && !net.ParseIP(host).IsLoopback() {
		return nil
	}
	return &embed.HTTPEmbedder{
		URL: h.URL, Model: h.Model, APIKey: h.APIKey,
		Client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

// compactToolsFromEnv keeps the short tool list unless the operator asks for
// all of it.
func compactToolsFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MEZZENGER_COMPACT_TOOLS"))) {
	case "0", "false":
		return false
	}
	return true
}

// sendAllowed is true when the operator passed -allow-send or set MEZZENGER_ALLOW_SEND=1.
func sendAllowed(flag bool) bool {
	if flag {
		return true
	}
	return strings.TrimSpace(os.Getenv("MEZZENGER_ALLOW_SEND")) == "1"
}

func startLive(ctx context.Context, st *store.Store, sessionPath string, logger zerolog.Logger) (*live.Syncer, func(), error) {
	tracker := live.NewStatusTracker(live.StatusPath(sessionPath))
	// The last time a live owner recorded data: messages after it that the
	// first inbox snapshot brings were missed while serve was down.
	lastSync := tracker.Snapshot().LastSync
	// The webhook hears when the session expires, and when it is back.
	tracker.OnChange(func(prev, state, detail string) {
		expired := state == live.StatusExpired && prev != live.StatusExpired
		back := state == live.StatusConnected && prev == live.StatusExpired
		if !expired && !back {
			return
		}
		if err := st.EnqueueWebhookLive(context.WithoutCancel(ctx), state, detail); err != nil {
			log.Printf("webhook: live event not queued: %v", err)
		}
	})
	tracker.StartHeartbeat(ctx)
	tracker.Set(live.StatusConnecting, "")
	fail := func(err error) (*live.Syncer, func(), error) {
		tracker.StopHeartbeat()
		if live.SessionRejected(err) {
			tracker.Set(live.StatusExpired, err.Error())
		} else {
			tracker.Set(live.StatusDisconnected, err.Error())
		}
		return nil, nil, err
	}
	session, err := live.LoadSession(sessionPath)
	if err != nil {
		return fail(err)
	}
	lc, err := live.Load(ctx, session, logger)
	if err != nil {
		return fail(err)
	}
	e2eePath := filepath.Join(filepath.Dir(sessionPath), "e2ee.db")
	e2ee, err := live.OpenE2EE(ctx, lc, session, sessionPath, e2eePath, logger)
	if err != nil {
		lc.Disconnect()
		return fail(err)
	}
	if e2ee.Registered {
		tracker.NoteNewDevice()
	}
	// The syncer gets its own context, not one derived from the shutdown
	// signal: an event being stored when the signal arrives must still be
	// able to write, or it would be lost. closeLive ends it, after the
	// encrypted socket is down and its handlers have returned.
	syncCtx, stopSync := context.WithCancel(context.WithoutCancel(ctx))
	syncer := live.NewSyncer(syncCtx, st, session.UserID, session.Name, e2ee, e2ee, liveAppLogger(logger))
	if lastSync.IsZero() {
		syncer.AnnounceFrom(math.MaxInt64) // first connect: the snapshot is history
	} else {
		syncer.AnnounceFrom(lastSync.Add(-time.Minute).UnixMilli())
	}
	syncer.SetMedia(e2ee, filepath.Join(filepath.Dir(sessionPath), "media"))
	syncer.SetFetcher(live.HTTPFetcher{})
	syncer.StartMediaRetry()
	syncer.SetDialer(e2ee)
	syncer.SetStatusTracker(tracker)
	syncer.SetProfiles(lc)
	if err := syncer.ApplyTable(ctx, lc.Initial); err != nil {
		logger.Warn().Err(err).Msg("live: inbox names were not stored")
	}
	// From here on everything that arrives is news.
	syncer.AnnounceFrom(0)
	syncer.StartContactSync()
	if err := lc.WatchInbox(ctx, syncer); err != nil {
		logger.Warn().Err(err).Msg("live: inbox socket did not start")
	}
	closeLive := func() {
		shutdownLive(liveShutdown{
			disconnect: e2ee.Disconnect,
			waitEvents: func() { syncer.WaitEvents(eventShutdownWait) },
			stopSync:   stopSync,
			waitMedia:  func() { syncer.WaitMedia(mediaShutdownWait) },
			closeStore: e2ee.Close,
		})
		lc.Disconnect()
		tracker.StopHeartbeat()
		tracker.Set(live.StatusDisconnected, "shutting down")
	}
	if err = e2ee.Connect(syncer.HandleEvent); err != nil {
		logger.Warn().Err(err).Msg("live: initial connect failed, retrying")
		syncer.ScheduleReconnect()
	}
	go func() {
		defer live.Recover("connect waiter")
		for i := 0; i < 60; i++ {
			if e2ee.Ready() {
				fmt.Fprintln(os.Stderr, "mezzenger: live: Messenger connected")
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		fmt.Fprintln(os.Stderr, "mezzenger: live: encrypted socket did not connect in 30s")
	}()
	return syncer, closeLive, nil
}

// mediaShutdownWait bounds how long closeLive waits for downloads to stop.
const mediaShutdownWait = 10 * time.Second

// eventShutdownWait bounds how long closeLive waits for running event
// handlers (a message write with its in-process retries takes about 2s).
const eventShutdownWait = 5 * time.Second

// liveShutdown holds the steps that stop the encrypted side of live sync.
type liveShutdown struct {
	disconnect, waitEvents, stopSync, waitMedia, closeStore func()
}

// shutdownLive runs the steps in the one order that loses nothing. The
// encrypted socket goes first, so no message arrives (and is acknowledged)
// after the syncer can no longer store it. Handlers already running get to
// finish their writes before the syncer's context ends; a message that still
// fails is not acknowledged and is resent on the next start. Stopped
// downloads stay pending for the next owner; wait for their last writes so
// they do not land after the lock is released. The device store stays open
// until then.
func shutdownLive(s liveShutdown) {
	s.disconnect()
	s.waitEvents()
	s.stopSync()
	s.waitMedia()
	s.closeStore()
}

// repairNamesCmd loads the Messenger inbox page once over HTTPS (no socket,
// nothing is sent or marked read) and replaces placeholder names of live
// contacts, chats and generated group titles. It is idempotent.
func repairNamesCmd(args []string) {
	fs := flag.NewFlagSet("repair-names", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file")
	sessionFlag := fs.String("session", "", "live session file (default next to the database)")
	fs.Parse(args)
	sessionPath := *sessionFlag
	if sessionPath == "" {
		sessionPath = live.DefaultSessionPath(*db)
	}
	session, err := live.LoadSession(sessionPath)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lc, err := live.Load(ctx, session, zerolog.Nop())
	if err != nil {
		log.Fatal(err)
	}
	st, err := openStore(*db)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	syncer := live.NewSyncer(ctx, st, session.UserID, session.Name, nil, nil, zerolog.Nop())
	stats, err := syncer.RepairNames(ctx, lc.Initial)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Groups renamed: %d\nLive people still without a name: %d\n", stats.GroupsRenamed, stats.StillUnnamed)
}

func loginCmd(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file; the session is stored next to it")
	cookieFile := fs.String("cookies", "", "file with Facebook cookies (JSON, Netscape, header or cURL)")
	platform := fs.String("platform", "facebook", "site the cookies come from: facebook or messenger")
	sessionPath := fs.String("session", "", "session file path (default next to the database)")
	fs.Parse(args)

	if strings.TrimSpace(*cookieFile) == "" {
		fmt.Fprintln(os.Stderr, "login: -cookies is required")
		fs.Usage()
		os.Exit(2)
	}
	data, err := readCookieFile(*cookieFile)
	if err != nil {
		log.Fatal(err)
	}
	values, err := live.ParseCookies(data)
	if err != nil {
		log.Fatal(err)
	}
	if err = live.ValidateCookies(values); err != nil {
		log.Fatal(err)
	}
	path := *sessionPath
	if path == "" {
		path = live.DefaultSessionPath(*db)
	}
	session := &live.Session{
		Platform: *platform,
		Cookies:  values,
		SavedAt:  time.Now(),
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	account, err := live.Login(ctx, session, newLiveLogger())
	if err != nil {
		log.Fatal(err)
	}
	session.UserID = account.UserID
	session.Name = account.Name
	if err = live.SaveSession(path, session); err != nil {
		log.Fatal(err)
	}
	if account.Name != "" {
		fmt.Printf("Logged in as %s (%d).\n", account.Name, account.UserID)
	} else {
		fmt.Printf("Logged in as user %d.\n", account.UserID)
	}
	fmt.Printf("Initial page: %d threads, %d messages.\n", account.Threads, account.Messages)
	fmt.Printf("Session saved to %s with mode 0600.\n", path)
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

// newLiveLogger is the logger handed to messagix and whatsmeow. They warn
// about every Lightspeed field they cannot parse, so it stays at error unless
// MEZZENGER_DEBUG is set. Mezzenger's own live code logs through
// liveAppLogger, one level lower.
func newLiveLogger() zerolog.Logger {
	level := zerolog.ErrorLevel
	if os.Getenv("MEZZENGER_DEBUG") != "" {
		level = zerolog.DebugLevel
	}
	// The global floor lets liveAppLogger warn. messagix also writes through
	// the package logger in zerolog/log, which has no level of its own and
	// would then dump raw Lightspeed payloads, message text included. Pin it.
	zerolog.SetGlobalLevel(min(level, zerolog.WarnLevel))
	zlog.Logger = zlog.Logger.Level(level)
	return zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.RFC3339}).
		Level(level).With().Timestamp().Logger()
}

// liveAppLogger is the syncer's logger: warnings by default. Its warnings are
// rare (a message that was not stored, an undecryptable message, a dropped
// socket) and are the only trace of a live problem in the MCP stderr log.
func liveAppLogger(lib zerolog.Logger) zerolog.Logger {
	if lib.GetLevel() < zerolog.WarnLevel {
		return lib
	}
	return lib.Level(zerolog.WarnLevel)
}

func doctorCmd(args []string) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file")
	fs.Parse(args)

	st, err := openStore(*db)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	problems := 0

	abs, err := filepath.Abs(*db)
	if err != nil {
		abs = *db
	}
	fmt.Printf("database: %s\n", abs)
	if info, err := os.Stat(*db); err == nil {
		fmt.Printf("  size: %s\n", humanBytes(info.Size()))
		mode := info.Mode().Perm()
		fmt.Printf("  mode: %04o", mode)
		if mode&0o077 != 0 {
			fmt.Println("  WARNING: readable or writable by other local users")
			problems++
		} else {
			fmt.Println("  (private)")
		}
	} else {
		fmt.Printf("  stat: %v\n", err)
		problems++
	}
	if info, err := os.Stat(*db + "-wal"); err == nil {
		fmt.Printf("  wal: %s\n", humanBytes(info.Size()))
	}
	dir := filepath.Dir(*db)
	for _, path := range []string{
		*db + "-wal", *db + "-shm",
		filepath.Join(dir, "session.json"),
		filepath.Join(dir, "e2ee.db"),
		filepath.Join(dir, "e2ee.db-wal"),
		filepath.Join(dir, "e2ee.db-shm"),
		filepath.Join(dir, "media"),
	} {
		for _, problem := range permissionProblems(path) {
			fmt.Printf("  %s\n", problem)
			problems++
		}
	}

	if v, err := st.SchemaVersion(ctx); err != nil {
		fmt.Printf("schema: error: %v\n", err)
		problems++
	} else {
		fmt.Printf("schema: %d (current %d)\n", v, store.CurrentSchemaVersion)
		if v != store.CurrentSchemaVersion {
			problems++
		}
	}
	if check, err := st.IntegrityCheck(ctx); err != nil {
		fmt.Printf("integrity: error: %v\n", err)
		problems++
	} else {
		fmt.Printf("integrity: %s\n", check)
		if check != "ok" {
			problems++
		}
	}
	if counts, err := st.Counts(ctx); err != nil {
		fmt.Printf("archive: error: %v\n", err)
		problems++
	} else {
		fmt.Printf("archive: %d chats, %d messages, %d contacts, %d unread messages\n",
			counts.Chats, counts.Messages, counts.Contacts, counts.UnreadMessages)
	}
	if st.UsesFTS() {
		fmt.Println("search: indexed (FTS5 trigram)")
	} else {
		fmt.Println("search: unindexed scan (no FTS5)")
	}
	if hook, err := webhook.FromEnv(); err != nil {
		fmt.Printf("webhook: error: %v\n", err)
		problems++
	} else {
		fmt.Printf("webhook: %s\n", hook.Describe())
	}
	if ws, err := st.WebhookStatus(ctx); err != nil {
		fmt.Printf("  outbox: error: %v\n", err)
		problems++
	} else if ws.Waiting > 0 || ws.Delivered > 0 || ws.Failed > 0 {
		fmt.Printf("  posted %d, failed %d, waiting %d\n", ws.Delivered, ws.Failed, ws.Waiting)
		if ws.LastError != "" && ws.LastErrorMS > ws.LastOKMS {
			fmt.Printf("  last error (%s): %s\n", when(ws.LastErrorMS), ws.LastError)
		}
	}
	if problems > 0 {
		fmt.Printf("\n%d problem(s) found.\n", problems)
		os.Exit(1)
	}
	fmt.Println("\nok")
}

// permissionProblems reports a private file or directory that other local
// users can read. A missing path is not a problem.
func permissionProblems(path string) []string {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	mode := info.Mode().Perm()
	if mode&0o077 == 0 {
		return nil
	}
	kind := "file"
	if info.IsDir() {
		kind = "directory"
	}
	return []string{fmt.Sprintf("%s %s mode %04o is readable by other local users", kind, path, mode)}
}

// retryMediaCmd makes failed live media downloads due again. It does not
// connect: the running server (or the next one to start) fetches them.
func retryMediaCmd(args []string) {
	fs := flag.NewFlagSet("retry-media", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file")
	expired := fs.Bool("expired", false, "also retry downloads whose link had expired")
	fs.Parse(args)
	st, err := openStore(*db)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	n, err := st.RequeueDownloads(ctx, *expired)
	if err != nil {
		log.Fatal(err)
	}
	counts, err := st.DownloadCounts(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("queued again: %d\npending: %d, done: %d, failed: %d, expired: %d\n", n,
		counts[store.DownloadPending], counts[store.DownloadDone], counts[store.DownloadFailed], counts[store.DownloadExpired])
	if n > 0 {
		fmt.Println("A running mezzenger server retries them within 30 seconds; otherwise the next start does.")
	}
	gaps, err := st.MediaGaps(ctx, time.Local)
	if err != nil {
		log.Fatal(err)
	}
	if len(gaps) > 0 {
		total := 0
		for _, g := range gaps {
			total += g.Messages
		}
		fmt.Printf("\nCannot be fetched again: %d live media messages have no file and no saved download keys.\n", total)
		fmt.Println("They arrived while a build without the download queue was running, and its one attempt failed.")
		fmt.Println("Open them in Messenger; newer builds keep the keys and retry.")
		for i, g := range gaps {
			if i == 20 {
				fmt.Printf("  ... and %d more days\n", len(gaps)-i)
				break
			}
			fmt.Printf("  %s  %-40q %s  %d\n", g.Day, g.ChatName, g.ChatID, g.Messages)
		}
	}
}

// webhookTestCmd posts one signed probe with the environment serve would
// read, so the receiver can be checked before a real message arrives.
func webhookTestCmd(args []string) {
	fs := flag.NewFlagSet("webhook-test", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	fs.Parse(args)
	cfg, err := webhook.FromEnv()
	if err != nil {
		log.Fatal(err)
	}
	if !cfg.Enabled() {
		log.Fatal("MEZZENGER_WEBHOOK_URL is not set in this shell; use the environment the server runs with")
	}
	fmt.Printf("webhook: %s\n", cfg.Describe())
	id, body := webhook.TestProbe(time.Now())
	res := webhook.NewPoster(cfg, version).Post(context.Background(), "test", id, body)
	if !res.OK() {
		fmt.Printf("failed: %v\n", res.Err)
		os.Exit(1)
	}
	fmt.Printf("ok: HTTP %d\n", res.Status)
}

func statsCmd(args []string) {
	fs := flag.NewFlagSet("stats", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	db := fs.String("db", defaultDBPath(), "SQLite database file")
	fs.Parse(args)
	st, err := openStore(*db)
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	if err := printStats(st, *db); err != nil {
		log.Fatal(err)
	}
}

// resolveOwner uses -me, then the participant seen in the most threads, then a
// prompt when the command is attached to a terminal.
func resolveOwner(dir, me string) (string, error) {
	if owner := strings.TrimSpace(me); owner != "" {
		return owner, nil
	}
	name, counts, threads, err := fbexport.DetectMe(dir)
	if err != nil {
		return "", fmt.Errorf("read the export: %w", err)
	}
	if name != "" && threads > 0 {
		fmt.Fprintf(os.Stderr, "Using the Facebook name %q (in %d of %d threads); pass -me to override.\n",
			name, counts[name], threads)
		return name, nil
	}
	if isTTY(os.Stdin) {
		if len(counts) > 0 {
			fmt.Fprintln(os.Stderr, "Could not pick one name automatically. Names in the archive:")
			for _, c := range topCandidates(counts, 8) {
				fmt.Fprintf(os.Stderr, "  %s (%s)\n", c.name, plural(c.count, "thread", "threads"))
			}
		}
		fmt.Fprint(os.Stderr, "Your Facebook name, as it appears in Messenger: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("read your name: %w", err)
		}
		if owner := strings.TrimSpace(line); owner != "" {
			return owner, nil
		}
	}
	if len(counts) > 0 {
		return "", fmt.Errorf("cannot tell which participant is you; pass -me \"Your Facebook name\" (seen: %s)",
			joinCandidates(topCandidates(counts, 5)))
	}
	return "", errors.New("cannot tell which participant is you; pass -me \"Your Facebook name\"")
}

type candidate struct {
	name  string
	count int
}

func topCandidates(counts map[string]int, limit int) []candidate {
	out := make([]candidate, 0, len(counts))
	for name, count := range counts {
		out = append(out, candidate{name: name, count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].count != out[j].count {
			return out[i].count > out[j].count
		}
		return out[i].name < out[j].name
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func joinCandidates(cs []candidate) string {
	parts := make([]string, 0, len(cs))
	for _, c := range cs {
		parts = append(parts, fmt.Sprintf("%s (%d)", c.name, c.count))
	}
	return strings.Join(parts, ", ")
}

func isTTY(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func printImportSummary(st *store.Store, stats fbexport.Stats, dbPath string) {
	fmt.Printf("Imported %s and %s", plural(stats.Chats, "chat", "chats"), plural(stats.Messages, "message", "messages"))
	if stats.FromMe > 0 {
		fmt.Printf(" (%d from you)", stats.FromMe)
	}
	fmt.Printf("; %d contacts.\n", stats.Contacts)
	if stats.Skipped > 0 {
		fmt.Printf("Skipped %s without a timestamp.\n", plural(stats.Skipped, "message", "messages"))
	}
	if counts, err := st.Counts(context.Background()); err == nil {
		fmt.Printf("Archive: %d chats, %d messages, %d unread messages.\n",
			counts.Chats, counts.Messages, counts.UnreadMessages)
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = dbPath
	}
	fmt.Printf("Database: %s\n", abs)
}

func printMCPConfig(dbPath string, archiveOnly bool) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("cannot find the executable path: %v", err)
		return
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	args := []string{"-db", dbPath}
	name := "mezzenger"
	cliFlags := ""
	if archiveOnly {
		name = "mezzenger-demo"
		args = append(args, "-archive-only")
		cliFlags = " -archive-only"
	}
	cfg := struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}{MCPServers: map[string]struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}{name: {Command: exe, Args: args}}}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		log.Printf("build the MCP config: %v", err)
		return
	}
	fmt.Printf("\nMCP client configuration:\n\n%s\n", data)
	fmt.Printf("\nClaude Code:\n  claude mcp add %s -- %s -db %s%s\n", name, shellQuote(exe), shellQuote(dbPath), cliFlags)
	fmt.Printf("\nVerify the connection and search your archive:\n  %s check-mcp -db %s -query 'a word from your archive'\n", shellQuote(exe), shellQuote(dbPath))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func openStore(dbPath string) (*store.Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("empty database path")
	}
	if dbPath != ":memory:" {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create %s: %w", dir, err)
			}
		}
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dbPath, err)
	}
	return st, nil
}

func printStats(st *store.Store, dbPath string) error {
	counts, err := st.Counts(context.Background())
	if err != nil {
		return fmt.Errorf("read counts: %w", err)
	}
	index := "folded text scan (built without FTS5)"
	if st.UsesFTS() {
		index = "FTS5 trigram index"
	}
	fmt.Printf("database: %s", dbPath)
	if info, err := os.Stat(dbPath); err == nil {
		fmt.Printf(" (%s)", humanBytes(info.Size()))
	}
	fmt.Printf("\nchats: %d", counts.Chats)
	if counts.Encrypted > 0 {
		fmt.Printf(" (%d encrypted)", counts.Encrypted)
	}
	fmt.Printf("\ncontacts: %d\nmessages: %d", counts.Contacts, counts.Messages)
	switch {
	case counts.Messages == 0:
		fmt.Print("\nempty: nothing has been imported yet")
	default:
		fmt.Printf("\nrange: %s to %s", when(counts.OldestTS), when(counts.NewestTS))
		fmt.Printf("\nunread: %d chats, %d messages", counts.UnreadChats, counts.UnreadMessages)
	}
	fmt.Printf("\nsearch: %s\n", index)
	return nil
}

func when(ms int64) string {
	if ms <= 0 {
		return "unknown"
	}
	return time.UnixMilli(ms).Format(time.RFC3339)
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func defaultDBPath() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "mezzenger", "mezzenger.db")
	}
	return "mezzenger.db"
}
