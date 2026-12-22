package browserlogin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

const callTimeout = 10 * time.Second

// browser is a running browser driven over a private pipe. A debugging port
// would let any local program read the login while the window is open.
type browser struct {
	cmd  *exec.Cmd
	in   *os.File
	done chan struct{} // closed when the process has exited

	mu      sync.Mutex
	next    int
	waiting map[int]chan reply
}

type reply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func start(binary, profile, url string) (*browser, error) {
	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	out, childOut, err := os.Pipe()
	if err != nil {
		childIn.Close()
		in.Close()
		return nil, err
	}
	cmd := exec.Command(binary,
		"--user-data-dir="+profile, "--remote-debugging-pipe",
		"--no-first-run", "--no-default-browser-check", "--disable-sync",
		"--new-window", url)
	cmd.ExtraFiles = []*os.File{childIn, childOut} // descriptors 3 and 4
	err = cmd.Start()
	childIn.Close()
	childOut.Close()
	if err != nil {
		in.Close()
		out.Close()
		return nil, fmt.Errorf("start the browser: %w", err)
	}
	b := &browser{cmd: cmd, in: in, done: make(chan struct{}), waiting: map[int]chan reply{}}
	go b.read(out)
	go func() {
		_ = cmd.Wait()
		close(b.done)
	}()
	return b, nil
}

func (b *browser) read(out *os.File) {
	defer out.Close()
	r := bufio.NewReader(out)
	for {
		msg, err := r.ReadBytes(0)
		if err != nil {
			return
		}
		var got reply
		if json.Unmarshal(msg[:len(msg)-1], &got) != nil || got.ID == 0 {
			continue // an event
		}
		b.mu.Lock()
		ch := b.waiting[got.ID]
		delete(b.waiting, got.ID)
		b.mu.Unlock()
		if ch != nil {
			ch <- got
		}
	}
}

func (b *browser) call(ctx context.Context, method string, result any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	ch := make(chan reply, 1)
	b.mu.Lock()
	b.next++
	id := b.next
	b.waiting[id] = ch
	msg, err := json.Marshal(map[string]any{"id": id, "method": method})
	if err == nil {
		_ = b.in.SetWriteDeadline(time.Now().Add(callTimeout))
		_, err = b.in.Write(append(msg, 0))
	}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.waiting, id)
		b.mu.Unlock()
	}()
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	select {
	case got := <-ch:
		if got.Error != nil {
			return fmt.Errorf("%s: %s", method, got.Error.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(got.Result, result)
	case <-b.done:
		return errors.New("the browser has exited")
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// cookies returns the session cookies of domain, and only those.
func (b *browser) cookies(ctx context.Context, domain string) (map[string]string, error) {
	var got struct {
		Cookies []struct {
			Name   string `json:"name"`
			Value  string `json:"value"`
			Domain string `json:"domain"`
		} `json:"cookies"`
	}
	if err := b.call(ctx, "Storage.getCookies", &got); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range got.Cookies {
		if c.Domain != domain {
			continue
		}
		for _, name := range Cookies {
			if c.Name == name {
				out[name] = c.Value
			}
		}
	}
	return out, nil
}

// pages counts the open tabs.
func (b *browser) pages(ctx context.Context) (int, error) {
	var got struct {
		Targets []struct {
			Type string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := b.call(ctx, "Target.getTargets", &got); err != nil {
		return 0, err
	}
	n := 0
	for _, t := range got.Targets {
		if t.Type == "page" {
			n++
		}
	}
	return n, nil
}

// close quits the browser and waits for it, by force if it does not answer.
func (b *browser) close() {
	_ = b.call(context.Background(), "Browser.close", nil)
	select {
	case <-b.done:
	case <-time.After(closeTimeout):
		_ = b.cmd.Process.Kill()
		<-b.done
	}
	b.in.Close()
}
