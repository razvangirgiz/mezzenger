// Command memory-reader is a private pipe between two local processes.
// No network, account login, metadata edits, server or MCP registration.
package main

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func main() {
	if len(os.Args) != 4 {
		os.Exit(2)
	}
	f, err := os.Stdout.Stat()
	if err != nil || f.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
		os.Exit(2)
	}
	since, a := strconv.ParseInt(os.Args[2], 10, 64)
	until, b := strconv.ParseInt(os.Args[3], 10, 64)
	if a != nil || b != nil {
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	reader, err := store.NewArchiveReader(ctx, os.Args[1])
	if err != nil {
		os.Exit(1)
	}
	out, err := reader.ReadMemory(ctx, since, until)
	if err != nil || json.NewEncoder(os.Stdout).Encode(out) != nil {
		os.Exit(1)
	}
}
