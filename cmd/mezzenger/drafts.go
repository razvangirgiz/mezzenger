package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func approveDraftCmd(args []string) {
	fs := flag.NewFlagSet("approve-draft", flag.ExitOnError)
	db := fs.String("db", defaultDBPath(), "same SQLite database as the running MCP server")
	id := fs.Int64("id", 0, "draft id")
	revision := fs.Int64("revision", 0, "exact revision to approve")
	fs.Parse(args)
	if *id <= 0 || *revision <= 0 {
		log.Fatal("approve-draft requires -id and -revision")
	}
	if err := requireArchive(*db); err != nil {
		log.Fatal(err)
	}
	if err := approveDraft(*db, *id, *revision); err != nil {
		log.Fatal(err)
	}
}

func approveDraft(path string, id, revision int64) error {
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("approve-draft requires an interactive terminal: %w", err)
	}
	defer terminal.Close()
	st, err := openStore(path)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	draft, err := st.ReplyDraft(ctx, id)
	if err != nil {
		return err
	}
	if draft.Revision != revision || draft.State != store.DraftPending && draft.State != store.DraftApproved {
		return store.ErrDraftChanged
	}
	if draft.Expired(time.Now()) {
		return store.ErrDraftExpired
	}
	chat, err := st.Chat(ctx, draft.ChatID)
	if err != nil {
		return err
	}
	recipient := chat.ReplyRecipient()
	if !recipient.Linked() {
		return fmt.Errorf("this conversation has no live link yet; the draft is saved")
	}
	if _, err := fmt.Fprintln(terminal, st.DescribeDraft(ctx, draft, *chat, time.Local)+"\n\nType APPROVE to approve exactly this:"); err != nil {
		return err
	}
	answer, err := bufio.NewReader(terminal).ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(answer) != "APPROVE" {
		fmt.Fprintln(terminal, "Draft kept for later.")
		return nil
	}
	if _, err := st.ApproveReplyDraft(ctx, draft, recipient); err != nil {
		return err
	}
	fmt.Fprintf(terminal, "Approved draft %d revision %d. The agent can now send this revision.\n", id, revision)
	return nil
}
