package live

import (
	"context"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// DecodeMediaForTest runs the encrypted-media decoder with a stub fetch.
// Tests outside this package use it so get_attachment can return a file that
// came from a real photo-album payload.
func DecodeMediaForTest(ctx context.Context, evt *events.FBMessage, fetch func(context.Context, string) ([]byte, error)) ([]*Media, error) {
	if fetch == nil {
		return nil, fmt.Errorf("missing fetch")
	}
	return downloadMessageMedia(ctx, evt, func(ctx context.Context, integral *waMediaTransport.WAMediaTransport_Integral, _ whatsmeow.MediaType) ([]byte, error) {
		if integral == nil {
			return nil, fmt.Errorf("media has no transport")
		}
		return fetch(ctx, integral.GetDirectPath())
	}, maxMediaBytes)
}

// GalleryMessageForTest builds an encrypted photo album the decoder accepts.
func GalleryMessageForTest(id string, paths []string, lengths []uint64) (*events.FBMessage, error) {
	if len(paths) != len(lengths) {
		return nil, fmt.Errorf("path and length counts differ")
	}
	images := make([]*waMediaTransport.ImageTransport, len(paths))
	for i := range paths {
		images[i] = jpegTransport(paths[i], lengths[i])
	}
	gallery := &waArmadilloApplication.Armadillo_Content_ImageGalleryMessage{}
	if err := gallery.Set(images); err != nil {
		return nil, err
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
	}, nil
}
