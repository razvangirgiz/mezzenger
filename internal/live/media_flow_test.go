package live

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestGalleryImageIsRetrievable(t *testing.T) {
	page1 := []byte{0xff, 0xd8, 0xff, 0xd9}
	page2 := []byte{0xff, 0xd8, 0xff, 0x00, 0xd9}
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(mediaFunc(func(ctx context.Context, evt *events.FBMessage) ([]*Media, error) {
		return downloadMessageMedia(ctx, evt, func(_ context.Context, integral *waMediaTransport.WAMediaTransport_Integral, _ whatsmeow.MediaType) ([]byte, error) {
			switch integral.GetDirectPath() {
			case "/v/page-1":
				return page1, nil
			case "/v/page-2":
				return page2, nil
			default:
				return nil, fmt.Errorf("unexpected path %s", integral.GetDirectPath())
			}
		}, maxMediaBytes)
	}), t.TempDir())

	evt := galleryEvent(t, "album-1", jpegTransport("/v/page-1", 4), jpegTransport("/v/page-2", 5))
	syncer.HandleEvent(evt)

	files := waitFiles(t, st, "fb:live:222", "album-1", 2)
	if files[0].Ordinal != 0 || files[1].Ordinal != 1 || files[0].Mime != "image/jpeg" || files[1].Mime != "image/jpeg" {
		t.Fatalf("stored album: %+v", files)
	}
	got1, err := os.ReadFile(files[0].Path)
	got2, err2 := os.ReadFile(files[1].Path)
	if err != nil || err2 != nil || string(got1) != string(page1) || string(got2) != string(page2) {
		t.Fatalf("album bytes: %q %q %v %v", got1, got2, err, err2)
	}
	msg, err := st.Message(ctx, "fb:live:222", "album-1")
	if err != nil || msg.Kind != "media" {
		t.Fatalf("album message: %+v %v", msg, err)
	}
}

func TestNilImageStoresMessageWithoutFile(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	done := make(chan struct{})
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(mediaFunc(func(ctx context.Context, evt *events.FBMessage) ([]*Media, error) {
		defer close(done)
		return downloadMessageMedia(ctx, evt, func(context.Context, *waMediaTransport.WAMediaTransport_Integral, whatsmeow.MediaType) ([]byte, error) {
			t.Error("nil image was fetched")
			return nil, nil
		}, 1024)
	}), t.TempDir())
	app := contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{},
	})
	syncer.HandleEvent(appEvent("222", "222", false, "Ana", app, "nil-image", 1000))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("download did not finish")
	}
	msg, err := st.Message(ctx, "fb:live:222", "nil-image")
	if err != nil || msg.Kind != "media" {
		t.Fatalf("message: %+v %v", msg, err)
	}
	if _, err = st.Attachment(ctx, "fb:live:222", "nil-image"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("nil image stored a file: %v", err)
	}
}

func TestImageCaptionIsMessageText(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		return nil, errors.New("no file in this test")
	}), t.TempDir())
	app := contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{
			ImageMessage: &waConsumerApplication.ConsumerApplication_ImageMessage{
				Caption: &waCommon.MessageText{Text: proto.String("passport page")},
			},
		},
	})
	syncer.HandleEvent(appEvent("222", "222", false, "Ana", app, "cap", 1000))
	msg, err := st.Message(ctx, "fb:live:222", "cap")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Text != "passport page" || msg.Kind != "media" {
		t.Fatalf("caption message: %+v", msg)
	}
}

func TestDownloadSkipsDeclaredOversize(t *testing.T) {
	evt := galleryEvent(t, "big", jpegTransport("/v/big", 100), jpegTransport("/v/small", 4))
	var calls []string
	files, err := downloadMessageMedia(context.Background(), evt, func(_ context.Context, integral *waMediaTransport.WAMediaTransport_Integral, _ whatsmeow.MediaType) ([]byte, error) {
		calls = append(calls, integral.GetDirectPath())
		return []byte{0xff, 0xd8, 0xff, 0xd9}, nil
	}, 10)
	if err == nil {
		t.Fatal("expected an error for the oversized page")
	}
	if len(files) != 1 || len(calls) != 1 || calls[0] != "/v/small" {
		t.Fatalf("files=%d calls=%v err=%v", len(files), calls, err)
	}
	if files[0].Ordinal != 1 {
		t.Fatalf("kept the oversized page: %+v", files[0])
	}
}

func TestGalleryKeepsFirstTwenty(t *testing.T) {
	images := make([]*waMediaTransport.ImageTransport, 21)
	for i := range images {
		images[i] = jpegTransport(fmt.Sprintf("/v/%d", i), 4)
	}
	evt := galleryEvent(t, "long", images...)
	files, err := downloadMessageMedia(context.Background(), evt, func(context.Context, *waMediaTransport.WAMediaTransport_Integral, whatsmeow.MediaType) ([]byte, error) {
		return []byte{0xff, 0xd8}, nil
	}, 100)
	if !errors.Is(err, errGalleryTruncated) {
		t.Fatalf("truncation error: %v", err)
	}
	if len(files) != maxGalleryFiles {
		t.Fatalf("kept %d files", len(files))
	}
}

func TestRavenImageDownloads(t *testing.T) {
	want := []byte{0xff, 0xd8, 0xff, 0xd9}
	raven := &waArmadilloApplication.Armadillo_Content_RavenMessage{}
	if err := raven.SetImageMessage(jpegTransport("/v/raven", 4)); err != nil {
		t.Fatal(err)
	}
	evt := &events.FBMessage{Message: &waArmadilloApplication.Armadillo{
		Payload: &waArmadilloApplication.Armadillo_Payload{
			Payload: &waArmadilloApplication.Armadillo_Payload_Content{
				Content: &waArmadilloApplication.Armadillo_Content{
					Content: &waArmadilloApplication.Armadillo_Content_RavenMessage_{RavenMessage: raven},
				},
			},
		},
	}}
	files, err := downloadMessageMedia(context.Background(), evt, func(context.Context, *waMediaTransport.WAMediaTransport_Integral, whatsmeow.MediaType) ([]byte, error) {
		return want, nil
	}, 100)
	if err != nil || len(files) != 1 || string(files[0].Data) != string(want) || files[0].Kind != "image" {
		t.Fatalf("raven: %v %+v", err, files)
	}
}

func TestCoalescedDuplicateRetriesAfterFailure(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.retryBase = time.Millisecond
	release := make(chan struct{})
	var calls atomic.Int32
	syncer.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		n := calls.Add(1)
		<-release
		if n == 1 {
			return nil, errors.New("cdn down")
		}
		return []*Media{{Data: []byte("ok"), Mime: "image/jpeg", Kind: "image"}}, nil
	}), t.TempDir())
	app := contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{
			ImageMessage: &waConsumerApplication.ConsumerApplication_ImageMessage{},
		},
	})
	evt := appEvent("222", "222", false, "Ana", app, "retry", 1000)
	syncer.StartMediaRetry()
	syncer.HandleEvent(evt)
	// The redelivery finds the stored row and does not start a second run;
	// the failed first attempt is retried from the queue.
	syncer.HandleEvent(evt)
	close(release)
	waitCalls(t, &calls, 2)
	waitIdle(t, syncer)
	files, err := st.Attachments(ctx, "fb:live:222", "retry")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || len(files) != 1 || files[0].Size != 2 {
		t.Fatalf("retry calls=%d files=%+v", calls.Load(), files)
	}
	got, err := os.ReadFile(files[0].Path)
	if err != nil || string(got) != "ok" {
		t.Fatalf("retried file: %q %v", got, err)
	}
}

func TestMediaQueueWaitsInsteadOfDropping(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	syncer.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		started <- struct{}{}
		<-release
		return []*Media{{Data: []byte("img"), Mime: "image/jpeg", Kind: "image"}}, nil
	}), t.TempDir())
	app := contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{
			ImageMessage: &waConsumerApplication.ConsumerApplication_ImageMessage{},
		},
	})
	for _, id := range []string{"q1", "q2", "q3"} {
		syncer.HandleEvent(appEvent("222", "222", false, "Ana", app, id, 1000))
	}
	waitStarted(t, started, 2)
	if extra := len(started); extra != 0 {
		t.Fatalf("third download started before a slot freed: %d", extra)
	}
	close(release)
	for _, id := range []string{"q1", "q2", "q3"} {
		waitFiles(t, st, "fb:live:222", id, 1)
	}
}

func TestDuplicateMediaEventStoresOneFile(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	syncer.SetMedia(mediaFunc(func(context.Context, *events.FBMessage) ([]*Media, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return []*Media{{Data: []byte("same"), Mime: "image/jpeg", Kind: "image"}}, nil
	}), t.TempDir())
	app := contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{
			ImageMessage: &waConsumerApplication.ConsumerApplication_ImageMessage{},
		},
	})
	evt := appEvent("222", "222", false, "Ana", app, "dup", 1000)
	syncer.HandleEvent(evt)
	syncer.HandleEvent(evt)
	waitStarted(t, started, 1)
	close(release)
	waitDownload(t, st, "fb:live:222", "dup", func(d store.MediaDownload) bool { return d.State == store.DownloadDone })
	waitIdle(t, syncer)
	files, err := st.Attachments(ctx, "fb:live:222", "dup")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(files) != 1 || files[0].Ordinal != 0 {
		t.Fatalf("in-flight duplicate: calls=%d files=%+v", calls.Load(), files)
	}

	// A redelivery after the file is saved does not download it again.
	syncer.HandleEvent(evt)
	waitIdle(t, syncer)
	files, err = st.Attachments(ctx, "fb:live:222", "dup")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(files) != 1 || files[0].Ordinal != 0 {
		t.Fatalf("redelivery calls=%d files=%+v", calls.Load(), files)
	}
}

type mediaFunc func(context.Context, *events.FBMessage) ([]*Media, error)

func (f mediaFunc) DownloadMedia(ctx context.Context, evt *events.FBMessage) ([]*Media, error) {
	return f(ctx, evt)
}

func jpegTransport(path string, length uint64) *waMediaTransport.ImageTransport {
	return &waMediaTransport.ImageTransport{
		Integral: &waMediaTransport.ImageTransport_Integral{
			Transport: &waMediaTransport.WAMediaTransport{
				Integral: &waMediaTransport.WAMediaTransport_Integral{
					DirectPath: proto.String(path),
				},
				Ancillary: &waMediaTransport.WAMediaTransport_Ancillary{
					Mimetype:   proto.String("image/jpeg"),
					FileLength: proto.Uint64(length),
				},
			},
		},
	}
}

func galleryEvent(t *testing.T, id string, images ...*waMediaTransport.ImageTransport) *events.FBMessage {
	t.Helper()
	gallery := &waArmadilloApplication.Armadillo_Content_ImageGalleryMessage{}
	if err := gallery.Set(images); err != nil {
		t.Fatal(err)
	}
	return &events.FBMessage{
		Info: waTypes.MessageInfo{
			MessageSource: waTypes.MessageSource{
				Chat:   waTypes.JID{User: "222", Server: waTypes.MessengerServer},
				Sender: waTypes.JID{User: "222", Server: waTypes.MessengerServer},
			},
			ID:        waTypes.MessageID(id),
			Timestamp: time.UnixMilli(1000),
			PushName:  "Diane",
		},
		Message: &waArmadilloApplication.Armadillo{
			Payload: &waArmadilloApplication.Armadillo_Payload{
				Payload: &waArmadilloApplication.Armadillo_Payload_Content{
					Content: &waArmadilloApplication.Armadillo_Content{
						Content: &waArmadilloApplication.Armadillo_Content_ImageGalleryMessage_{
							ImageGalleryMessage: gallery,
						},
					},
				},
			},
		},
	}
}

func waitFiles(t *testing.T, st *store.Store, chatID, messageID string, n int) []store.Attachment {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	var files []store.Attachment
	var err error
	for time.Now().Before(deadline) {
		files, err = st.Attachments(ctx, chatID, messageID)
		if err == nil && len(files) >= n {
			return files
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("attachments for %s/%s: %v %+v", chatID, messageID, err, files)
	return nil
}

func waitIdle(t *testing.T, s *Syncer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.mediaMu.Lock()
		n := len(s.mediaBusy)
		s.mediaMu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("media download did not finish")
}

func waitCalls(t *testing.T, calls *atomic.Int32, n int32) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for calls.Load() < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() < n {
		t.Fatalf("downloads finished: got %d, want %d", calls.Load(), n)
	}
}

func TestSaveMediaIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file permissions")
	}
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(context.Background(), testStore(t), 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(nil, dir)
	body := []byte("jpeg-bytes")
	path, _, err := syncer.saveMedia("fb:live:222", "mid.1", 0, &Media{Data: body, Mime: "image/jpeg", Kind: "image"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(body) {
		t.Fatalf("file bytes: %q %v", got, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %o", info.Mode().Perm())
	}
	for _, name := range []string{dir, filepath.Dir(path)} {
		info, err = os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode %o", name, info.Mode().Perm())
		}
	}
}

func waitStarted(t *testing.T, started <-chan struct{}, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("download %d did not start", i+1)
		}
	}
}
