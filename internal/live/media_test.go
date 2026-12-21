package live

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"google.golang.org/protobuf/proto"
)

func TestAudioAttachmentKind(t *testing.T) {
	if got := audioAttachmentKind(&waConsumerApplication.ConsumerApplication_AudioMessage{}); got != "audio" {
		t.Fatalf("audio: %s", got)
	}
	if got := audioAttachmentKind(nil); got != "audio" {
		t.Fatalf("nil: %s", got)
	}
	voice := &waConsumerApplication.ConsumerApplication_AudioMessage{PTT: proto.Bool(true)}
	if got := audioAttachmentKind(voice); got != "voice" {
		t.Fatalf("voice: %s", got)
	}
}

func TestMediaExtensionForVoice(t *testing.T) {
	if got := mediaExtension("audio/ogg", "voice"); got != ".ogg" {
		t.Fatalf("ogg: %s", got)
	}
	if got := mediaExtension("", "voice"); got != ".m4a" {
		t.Fatalf("voice fallback: %s", got)
	}
	if got := mediaExtension("", "audio"); got != ".m4a" {
		t.Fatalf("audio fallback: %s", got)
	}
}
