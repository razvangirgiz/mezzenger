package live

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/libsignal/keys/identity"
	"go.mau.fi/libsignal/keys/prekey"
	"go.mau.fi/libsignal/util/optional"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waAdv"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	"go.mau.fi/whatsmeow/proto/waMsgTransport"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestPrepareEnablesDecryptedEventBuffer(t *testing.T) {
	ctx := context.Background()
	container, err := openDeviceDB(ctx, filepath.Join(t.TempDir(), "e2ee.db"), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = container.Close() })
	e := &E2EE{Client: whatsmeow.NewClient(container.NewDevice(), nil), logger: zerolog.Nop()}
	e.prepare(nil)
	if !e.Client.EnableDecryptedEventBuffer {
		t.Fatal("decrypted event buffer is off: a message whose save failed is lost on redelivery")
	}
	if e.Client.EnableAutoReconnect {
		t.Fatal("library auto reconnect must stay off")
	}
}

// TestRedeliveredMessageAfterFailedSave drives a real encrypted stanza through
// whatsmeow twice. The first time the handler fails, as HandleEvent does when
// the row cannot be written. The redelivery must reach the handler again as a
// message, not as an undecryptable one: the Signal ratchet has already moved,
// so only the decrypted event buffer can serve it.
func TestRedeliveredMessageAfterFailedSave(t *testing.T) {
	for _, buffered := range []bool{true, false} {
		t.Run("buffer="+strconv.FormatBool(buffered), func(t *testing.T) {
			got, undecryptable, rows, plaintexts := deliverTwice(t, buffered)
			if buffered {
				if got != 2 || undecryptable != 0 {
					t.Fatalf("buffered: messages=%d undecryptable=%d, want 2 and 0", got, undecryptable)
				}
				// The hash stays to drop duplicates; the plaintext is gone
				// once the handler has accepted the message.
				if rows != 1 || plaintexts != 0 {
					t.Fatalf("buffer rows=%d with plaintext=%d, want 1 and 0", rows, plaintexts)
				}
				return
			}
			// Without the buffer whatsmeow fails the resend with an old
			// counter, logs it and acknowledges it: the handler never sees
			// it again. This is the loss the buffer prevents.
			if got != 1 || undecryptable != 0 {
				t.Fatalf("unbuffered: messages=%d undecryptable=%d, want 1 and 0", got, undecryptable)
			}
		})
	}
}

func deliverTwice(t *testing.T, buffered bool) (messages, undecryptable, rows, plaintexts int) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	rxStore, err := openDeviceDB(ctx, filepath.Join(dir, "rx.db"), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rxStore.Close() })
	txStore, err := sqlstore.New(ctx, "sqlite3", "file:"+filepath.Join(dir, "tx.db")+"?_foreign_keys=on", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = txStore.Close() })

	rxJID := waTypes.JID{User: "100", Device: 1, Server: waTypes.MessengerServer}
	txJID := waTypes.JID{User: "200", Device: 1, Server: waTypes.MessengerServer}
	rxDevice := savedDevice(t, rxStore, rxJID)
	txDevice := savedDevice(t, txStore, txJID)

	rx := &E2EE{Client: whatsmeow.NewClient(rxDevice, nil), logger: zerolog.Nop()}
	failNext := true
	rx.prepare(func(raw any) bool {
		switch raw.(type) {
		case *events.FBMessage:
			messages++
			if failNext {
				failNext = false
				return false // the row could not be written
			}
		case *events.UndecryptableMessage:
			undecryptable++
		}
		return true
	})
	rx.Client.EnableDecryptedEventBuffer = buffered
	tx := whatsmeow.NewClient(txDevice, nil)

	node := encryptedStanza(t, ctx, tx, rxDevice, rxJID, txJID)
	in := rx.Client.DangerousInternals()
	in.HandleEncryptedMessage(ctx, node)
	if messages != 1 {
		t.Fatalf("first delivery: messages=%d undecryptable=%d", messages, undecryptable)
	}
	if buffered {
		// The plaintext waits in the device store for the resend.
		if r, p := bufferRows(t, filepath.Join(dir, "rx.db")); r != 1 || p != 1 {
			t.Fatalf("after failed save: buffer rows=%d with plaintext=%d, want 1 and 1", r, p)
		}
	}
	in.HandleEncryptedMessage(ctx, node) // the server resends: no receipt went out
	rows, plaintexts = bufferRows(t, filepath.Join(dir, "rx.db"))
	return messages, undecryptable, rows, plaintexts
}

func bufferRows(t *testing.T, path string) (rows, plaintexts int) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.QueryRow(`SELECT COUNT(*), COUNT(plaintext) FROM whatsmeow_event_buffer`).Scan(&rows, &plaintexts); err != nil {
		t.Fatal(err)
	}
	return rows, plaintexts
}

func savedDevice(t *testing.T, c *sqlstore.Container, jid waTypes.JID) *waStore.Device {
	t.Helper()
	d := c.NewDevice()
	d.ID = &jid
	d.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := d.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

// encryptedStanza builds the <message> node the server would deliver: a
// Messenger text sent by tx to rx's device as a prekey message.
func encryptedStanza(t *testing.T, ctx context.Context, tx *whatsmeow.Client, rx *waStore.Device, rxJID, txJID waTypes.JID) *waBinary.Node {
	t.Helper()
	pre, err := rx.PreKeys.GenOnePreKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bundle := prekey.NewBundle(rx.RegistrationID, uint32(rxJID.Device),
		optional.NewOptionalUint32(pre.KeyID), rx.SignedPreKey.KeyID,
		ecc.NewDjbECPublicKey(*pre.Pub), ecc.NewDjbECPublicKey(*rx.SignedPreKey.Pub), *rx.SignedPreKey.Signature,
		identity.NewKey(ecc.NewDjbECPublicKey(*rx.IdentityKey.Pub)))

	consumer, err := proto.Marshal(&waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{
				Content: &waConsumerApplication.ConsumerApplication_Content{
					Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{
						MessageText: &waCommon.MessageText{Text: proto.String("hello")},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := proto.Marshal(&waMsgApplication.MessageApplication{
		Payload: &waMsgApplication.MessageApplication_Payload{
			Content: &waMsgApplication.MessageApplication_Payload_SubProtocol{
				SubProtocol: &waMsgApplication.MessageApplication_SubProtocolPayload{
					SubProtocol: &waMsgApplication.MessageApplication_SubProtocolPayload_ConsumerMessage{
						ConsumerMessage: &waCommon.SubProtocol{Payload: consumer, Version: proto.Int32(whatsmeow.FBConsumerMessageVersion)},
					},
				},
			},
		},
		Metadata: &waMsgApplication.MessageApplication_Metadata{},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := &waMsgTransport.MessageTransport_Payload{
		ApplicationPayload: &waCommon.SubProtocol{Payload: app, Version: proto.Int32(whatsmeow.FBMessageApplicationVersion)},
		FutureProof:        waCommon.FutureProofBehavior_PLACEHOLDER.Enum(),
	}
	enc, err := tx.DangerousInternals().EncryptMessageForDeviceV3(ctx, payload, nil, nil, rxJID, bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	enc.Attrs["v"] = "3" // Messenger transport, as the server sends it
	return &waBinary.Node{
		Tag: "message",
		Attrs: waBinary.Attrs{
			"from": txJID,
			"id":   "MSG1",
			"t":    strconv.FormatInt(time.Now().Unix(), 10),
			"type": "text",
		},
		Content: []waBinary.Node{*enc},
	}
}
