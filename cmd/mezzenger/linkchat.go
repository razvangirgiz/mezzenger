package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
)

func linkChatCmd(args []string) {
	fs := flag.NewFlagSet("link-chat", flag.ExitOnError)
	db := fs.String("db", defaultDBPath(), "same SQLite database as the running MCP server")
	archive := fs.String("archive", "", "archive conversation id to keep")
	liveID := fs.String("live", "", "separate live conversation id to merge")
	fs.Parse(args)
	if strings.TrimSpace(*archive) == "" || strings.TrimSpace(*liveID) == "" {
		log.Fatal("link-chat requires -archive and -live")
	}
	if err := requireArchive(*db); err != nil {
		log.Fatal(err)
	}
	if err := confirmAndLinkChat(*db, *archive, *liveID); err != nil {
		log.Fatal(err)
	}
}

func confirmAndLinkChat(path, archiveID, liveID string) error {
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("link-chat requires an interactive terminal: %w", err)
	}
	defer terminal.Close()
	st, err := openStore(path)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	preview, err := st.ChatLinkPreview(ctx, archiveID, liveID)
	if err != nil {
		return err
	}
	fmt.Fprintln(terminal, preview.Describe())
	fmt.Fprintln(terminal, "\nDisplay names and participant names are not proof. Confirm only after verifying this exact live destination in Messenger yourself.")
	if _, err = fmt.Fprintln(terminal, "\nType LINK to merge these conversations permanently:"); err != nil {
		return err
	}
	answer, err := bufio.NewReader(terminal).ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(answer) != "LINK" {
		fmt.Fprintln(terminal, "Conversations left unchanged.")
		return nil
	}
	result, err := st.LinkChatConfirmed(ctx, preview)
	if err != nil {
		return err
	}
	fmt.Fprintf(terminal, "Linked %s into %s; moved %s.\n", result.MergedChatID, result.ChatID, countMessages(result.MovedMessages))
	for _, link := range result.IdentityLinks {
		fmt.Fprintf(terminal, "Merged archive identity %s into %s.\n", link.From, link.To)
	}
	return nil
}

func countMessages(n int) string {
	if n == 1 {
		return "1 message"
	}
	return fmt.Sprintf("%d messages", n)
}
