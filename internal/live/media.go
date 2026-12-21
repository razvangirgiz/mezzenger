package live

import (
	"context"
	"errors"
	"fmt"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	"go.mau.fi/whatsmeow/types/events"
)

const maxGalleryFiles = 20

var errGalleryTruncated = errors.New("photo album was longer than 20 images")

type transportFetch func(ctx context.Context, integral *waMediaTransport.WAMediaTransport_Integral, mediaType whatsmeow.MediaType) ([]byte, error)

type mediaPart struct {
	ordinal   int
	integral  *waMediaTransport.WAMediaTransport_Integral
	mime      string
	filename  string
	kind      string
	mediaType whatsmeow.MediaType
	size      uint64
}

type savedOrdinalsKey struct{}

// withSavedOrdinals tells downloadMessageMedia which files of the message are
// already saved, so it neither fetches them again nor reports their errors.
func withSavedOrdinals(ctx context.Context, saved map[int]bool) context.Context {
	return context.WithValue(ctx, savedOrdinalsKey{}, saved)
}

func savedOrdinalsFrom(ctx context.Context) map[int]bool {
	saved, _ := ctx.Value(savedOrdinalsKey{}).(map[int]bool)
	return saved
}

// downloadMessageMedia reads every file off an encrypted message. limit is the
// per-file cap. A file over the cap is skipped. Files that fit are returned
// even when another file in the same message fails. Files marked saved in ctx
// (withSavedOrdinals) are skipped; when that leaves nothing to fetch it
// returns errNothingToFetch.
func downloadMessageMedia(ctx context.Context, evt *events.FBMessage, fetch transportFetch, limit int64) ([]*Media, error) {
	if fetch == nil {
		return nil, fmt.Errorf("media downloader is not configured")
	}
	if limit <= 0 {
		limit = maxMediaBytes
	}
	parts, err := mediaParts(evt)
	if err != nil && len(parts) == 0 {
		return nil, err
	}
	partial := err
	if len(parts) == 0 {
		return nil, fmt.Errorf("message has no downloadable media")
	}
	if saved := savedOrdinalsFrom(ctx); len(saved) > 0 {
		missing := parts[:0:0]
		for _, part := range parts {
			if !saved[part.ordinal] {
				missing = append(missing, part)
			}
		}
		if len(missing) == 0 {
			if partial != nil {
				return nil, joinParts(permanentError{partial})
			}
			return nil, errNothingToFetch
		}
		parts = missing
	}
	var files []*Media
	var errs []error
	if partial != nil {
		// Read from the message itself: the same message fails the same way
		// on every attempt.
		errs = append(errs, permanentError{partial})
	}
	for _, part := range parts {
		if part.size > 0 && int64(part.size) > limit {
			errs = append(errs, fmt.Errorf("part %d is larger than %d bytes", part.ordinal, limit))
			continue
		}
		if part.integral == nil {
			errs = append(errs, fmt.Errorf("part %d has no transport", part.ordinal))
			continue
		}
		data, fetchErr := fetch(ctx, part.integral, part.mediaType)
		if fetchErr != nil {
			errs = append(errs, fmt.Errorf("part %d: %w", part.ordinal, fetchErr))
			continue
		}
		if len(data) == 0 {
			errs = append(errs, fmt.Errorf("part %d is empty", part.ordinal))
			continue
		}
		if int64(len(data)) > limit {
			errs = append(errs, fmt.Errorf("part %d is larger than %d bytes", part.ordinal, limit))
			continue
		}
		files = append(files, &Media{
			Data: data, Mime: part.mime, Kind: part.kind, Name: part.filename, Ordinal: part.ordinal,
		})
	}
	if len(files) == 0 {
		if len(errs) == 0 {
			return nil, fmt.Errorf("message has no downloadable media")
		}
		return nil, joinParts(errs...)
	}
	if len(errs) > 0 {
		return files, joinParts(errs...)
	}
	return files, nil
}

func mediaParts(evt *events.FBMessage) ([]mediaPart, error) {
	if evt == nil {
		return nil, fmt.Errorf("missing message")
	}
	if ca := evt.GetConsumerApplication(); ca != nil {
		content := ca.GetPayload().GetContent()
		if content == nil {
			return nil, fmt.Errorf("message has no content")
		}
		return consumerParts(content)
	}
	if arm := evt.GetArmadillo(); arm != nil {
		content := arm.GetPayload().GetContent()
		if content == nil {
			return nil, fmt.Errorf("message has no content")
		}
		return armadilloParts(content)
	}
	return nil, fmt.Errorf("not a media message")
}

func consumerParts(content *waConsumerApplication.ConsumerApplication_Content) ([]mediaPart, error) {
	switch c := content.GetContent().(type) {
	case *waConsumerApplication.ConsumerApplication_Content_ImageMessage:
		if c.ImageMessage == nil {
			return nil, fmt.Errorf("image message is empty")
		}
		decoded, err := c.ImageMessage.Decode()
		if err != nil {
			return nil, err
		}
		return onePart(partFromImage(decoded, 0, "image"))
	case *waConsumerApplication.ConsumerApplication_Content_StickerMessage:
		if c.StickerMessage == nil {
			return nil, fmt.Errorf("sticker message is empty")
		}
		decoded, err := c.StickerMessage.Decode()
		if err != nil {
			return nil, err
		}
		if decoded == nil {
			return nil, fmt.Errorf("sticker is empty")
		}
		return onePart(partFromWA(decoded.GetIntegral().GetTransport(), 0, whatsmeow.MediaImage, "sticker", ""))
	case *waConsumerApplication.ConsumerApplication_Content_VideoMessage:
		if c.VideoMessage == nil {
			return nil, fmt.Errorf("video message is empty")
		}
		decoded, err := c.VideoMessage.Decode()
		if err != nil {
			return nil, err
		}
		if decoded == nil {
			return nil, fmt.Errorf("video is empty")
		}
		return onePart(partFromWA(decoded.GetIntegral().GetTransport(), 0, whatsmeow.MediaVideo, "video", ""))
	case *waConsumerApplication.ConsumerApplication_Content_AudioMessage:
		if c.AudioMessage == nil {
			return nil, fmt.Errorf("audio message is empty")
		}
		decoded, err := c.AudioMessage.Decode()
		if err != nil {
			return nil, err
		}
		if decoded == nil {
			return nil, fmt.Errorf("audio is empty")
		}
		return onePart(partFromWA(decoded.GetIntegral().GetTransport(), 0, whatsmeow.MediaAudio, audioAttachmentKind(c.AudioMessage), ""))
	case *waConsumerApplication.ConsumerApplication_Content_DocumentMessage:
		if c.DocumentMessage == nil {
			return nil, fmt.Errorf("document message is empty")
		}
		decoded, err := c.DocumentMessage.Decode()
		if err != nil {
			return nil, err
		}
		if decoded == nil {
			return nil, fmt.Errorf("document is empty")
		}
		return onePart(partFromWA(decoded.GetIntegral().GetTransport(), 0, whatsmeow.MediaDocument, "document", c.DocumentMessage.GetFileName()))
	case *waConsumerApplication.ConsumerApplication_Content_ViewOnceMessage:
		return viewOnceParts(c.ViewOnceMessage)
	default:
		return nil, fmt.Errorf("unsupported media content %T", content.GetContent())
	}
}

func viewOnceParts(msg *waConsumerApplication.ConsumerApplication_ViewOnceMessage) ([]mediaPart, error) {
	if msg == nil {
		return nil, fmt.Errorf("view-once message is empty")
	}
	switch inner := msg.GetViewOnceContent().(type) {
	case *waConsumerApplication.ConsumerApplication_ViewOnceMessage_ImageMessage:
		if inner.ImageMessage == nil {
			return nil, fmt.Errorf("view-once image is empty")
		}
		decoded, err := inner.ImageMessage.Decode()
		if err != nil {
			return nil, err
		}
		return onePart(partFromImage(decoded, 0, "image"))
	case *waConsumerApplication.ConsumerApplication_ViewOnceMessage_VideoMessage:
		if inner.VideoMessage == nil {
			return nil, fmt.Errorf("view-once video is empty")
		}
		decoded, err := inner.VideoMessage.Decode()
		if err != nil {
			return nil, err
		}
		if decoded == nil {
			return nil, fmt.Errorf("view-once video is empty")
		}
		return onePart(partFromWA(decoded.GetIntegral().GetTransport(), 0, whatsmeow.MediaVideo, "video", ""))
	default:
		return nil, fmt.Errorf("unsupported view-once content %T", msg.GetViewOnceContent())
	}
}

func armadilloParts(content *waArmadilloApplication.Armadillo_Content) ([]mediaPart, error) {
	switch c := content.GetContent().(type) {
	case *waArmadilloApplication.Armadillo_Content_ImageGalleryMessage_:
		return galleryParts(c.ImageGalleryMessage)
	case *waArmadilloApplication.Armadillo_Content_RavenMessage_:
		return ravenParts(c.RavenMessage)
	case *waArmadilloApplication.Armadillo_Content_RavenMessageMsgr:
		return ravenParts(c.RavenMessageMsgr)
	default:
		return nil, fmt.Errorf("unsupported media content %T", content.GetContent())
	}
}

func galleryParts(msg *waArmadilloApplication.Armadillo_Content_ImageGalleryMessage) ([]mediaPart, error) {
	if msg == nil {
		return nil, fmt.Errorf("gallery is empty")
	}
	images, err := msg.Decode()
	if err != nil {
		return nil, err
	}
	truncated := false
	if len(images) > maxGalleryFiles {
		images = images[:maxGalleryFiles]
		truncated = true
	}
	var parts []mediaPart
	var skipped error
	for i, img := range images {
		part, partErr := partFromImage(img, i, "image")
		if partErr != nil {
			skipped = errors.Join(skipped, fmt.Errorf("image %d: %w", i, partErr))
			continue
		}
		parts = append(parts, part)
	}
	if truncated {
		skipped = errors.Join(skipped, errGalleryTruncated)
	}
	if len(parts) == 0 {
		if skipped != nil {
			return nil, skipped
		}
		return nil, fmt.Errorf("gallery has no images")
	}
	return parts, skipped
}

func ravenParts(msg *waArmadilloApplication.Armadillo_Content_RavenMessage) ([]mediaPart, error) {
	if msg == nil {
		return nil, fmt.Errorf("raven message is empty")
	}
	switch msg.GetMediaContent().(type) {
	case *waArmadilloApplication.Armadillo_Content_RavenMessage_ImageMessage:
		img, err := msg.DecodeImageMessage()
		if err != nil {
			return nil, err
		}
		return onePart(partFromImage(img, 0, "image"))
	case *waArmadilloApplication.Armadillo_Content_RavenMessage_VideoMessage:
		video, err := msg.DecodeVideoMessage()
		if err != nil {
			return nil, err
		}
		if video == nil {
			return nil, fmt.Errorf("raven video is empty")
		}
		return onePart(partFromWA(video.GetIntegral().GetTransport(), 0, whatsmeow.MediaVideo, "video", ""))
	default:
		return nil, fmt.Errorf("unsupported raven media %T", msg.GetMediaContent())
	}
}

func onePart(part mediaPart, err error) ([]mediaPart, error) {
	if err != nil {
		return nil, err
	}
	return []mediaPart{part}, nil
}

func partFromImage(img *waMediaTransport.ImageTransport, ordinal int, kind string) (mediaPart, error) {
	if img == nil {
		return mediaPart{}, fmt.Errorf("image is empty")
	}
	return partFromWA(img.GetIntegral().GetTransport(), ordinal, whatsmeow.MediaImage, kind, "")
}

func partFromWA(transport *waMediaTransport.WAMediaTransport, ordinal int, mediaType whatsmeow.MediaType, kind, filename string) (mediaPart, error) {
	if transport == nil || transport.GetIntegral() == nil {
		return mediaPart{}, fmt.Errorf("media has no transport")
	}
	part := mediaPart{
		ordinal: ordinal, integral: transport.GetIntegral(),
		mediaType: mediaType, kind: kind, filename: filename,
	}
	if ancillary := transport.GetAncillary(); ancillary != nil {
		part.mime = ancillary.GetMimetype()
		part.size = ancillary.GetFileLength()
	}
	return part, nil
}
