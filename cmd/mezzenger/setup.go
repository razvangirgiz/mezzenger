package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func checkMCPCmd(args []string) {
	fs := flag.NewFlagSet("check-mcp", flag.ExitOnError)
	db := fs.String("db", defaultDBPath(), "SQLite database file")
	query := fs.String("query", "", "optional first search")
	fs.Parse(args)
	if err := checkMCP(*db, strings.TrimSpace(*query)); err != nil {
		log.Fatal(err)
	}
}

func requireArchive(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("archive %q does not exist; run mezzenger init first", path)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("archive %q is not a regular file", path)
	}
	return nil
}

func checkMCP(dbPath, query string) error {
	if err := requireArchive(dbPath); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "serve", "-db", dbPath, "-archive-only")
	cmd.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "mezzenger-check", Version: version}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return fmt.Errorf("MCP handshake: %w", err)
	}
	defer session.Close()
	if _, err := session.ListTools(ctx, nil); err != nil {
		return fmt.Errorf("list MCP tools: %w", err)
	}
	show := func(name string, args map[string]any) error {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, c := range res.Content {
			if msg, ok := c.(*mcp.TextContent); ok {
				if res.IsError {
					return fmt.Errorf("%s: %s", name, msg.Text)
				}
				fmt.Println(msg.Text)
			}
		}
		if res.IsError {
			return fmt.Errorf("%s failed", name)
		}
		return nil
	}
	fmt.Println("MCP connection verified.")
	if err := show("archive_overview", nil); err != nil {
		return err
	}
	if query != "" {
		fmt.Println()
		return show("search_messages", map[string]any{"query": query, "limit": 3})
	}
	return nil
}

func demoCmd(args []string) {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	dir := fs.String("dir", "", "new directory for the demo (default: a private temporary directory)")
	fs.Parse(args)
	var err error
	if *dir == "" {
		*dir, err = os.MkdirTemp("", "mezzenger-demo-")
	} else {
		err = os.Mkdir(*dir, 0o700)
	}
	if err != nil {
		log.Fatalf("create demo directory: %v", err)
	}
	path := filepath.Join(*dir, "demo.db")
	if err := createDemo(path); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Demo archive with fictional conversations: %s\n\n", path)
	if err := checkMCP(path, "vaccination"); err != nil {
		log.Fatal(err)
	}
	printMCPConfig(path, true)
	fmt.Println("\nTry asking your agent: Who needs a reply, and what next steps are open?")
}

func createDemo(path string) error {
	st, err := openStore(path)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now()
	earlier := now.Add(-2 * time.Hour).UnixMilli()
	latest := now.Add(-30 * time.Minute).UnixMilli()
	for _, c := range []store.Contact{{ID: "demo-ana", Name: "Ana Demo"}, {ID: "demo-mara", Name: "Mara Demo"}, {ID: "demo-me", Name: "You"}} {
		if err := st.UpsertContact(ctx, c.ID, c.Name); err != nil {
			return err
		}
		if c.ID != "demo-me" {
			if err := st.UpsertChat(ctx, store.Chat{ID: c.ID, Name: c.Name, Kind: "individual", LastActivity: latest}); err != nil {
				return err
			}
		}
	}
	if err := st.UpsertMessages(ctx, []store.Message{
		{ChatID: "demo-ana", ID: "record", SenderID: "demo-me", FromMe: true, TS: earlier, Kind: "text", Text: "I have the vaccination record for Max."},
		{ChatID: "demo-ana", ID: "visit", SenderID: "demo-ana", TS: latest, Kind: "text", Text: "When can I visit Max?"},
		{ChatID: "demo-mara", ID: "time", SenderID: "demo-me", FromMe: true, TS: earlier, Kind: "text", Text: "I can confirm the pickup time tomorrow."},
		{ChatID: "demo-mara", ID: "thanks", SenderID: "demo-mara", TS: latest, Kind: "text", Text: "Thanks!"},
	}); err != nil {
		return err
	}
	if err := st.MarkRead(ctx, "demo-ana", latest); err != nil {
		return err
	}
	_, err = st.UpsertContactFact(ctx, store.FactInput{
		ContactID: "demo-mara", Kind: string(store.FactNextStep), Text: "Confirm the pickup time",
		SourceChatID: "demo-mara", SourceMessageID: "time",
	})
	return err
}
