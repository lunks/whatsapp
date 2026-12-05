package msgconv

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func testStickerAudio() *waE2E.AudioMessage {
	return &waE2E.AudioMessage{
		Mimetype:   proto.String("audio/ogg; codecs=opus"),
		Seconds:    proto.Uint32(8),
		FileLength: proto.Uint64(5),
		DirectPath: proto.String("/v/t62.7117-24/test"),
	}
}

func okDownload(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
	return []byte("OggS!"), nil
}

func TestBridgeStickerAudioPlainRoom(t *testing.T) {
	extra := map[string]any{}
	var gotName, gotMime string
	bridgeStickerAudio(context.Background(), testStickerAudio(), extra, okDownload,
		func(ctx context.Context, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
			gotName, gotMime = fileName, mimeType
			return "mxc://example.com/abc", nil, nil
		})
	if gotMime != "audio/ogg; codecs=opus" || gotName == "" {
		t.Fatalf("unexpected upload args %q %q", gotName, gotMime)
	}
	out, _ := json.Marshal(extra[StickerAudioField])
	want := `{"info":{"duration":8000,"mimetype":"audio/ogg; codecs=opus","size":5},"url":"mxc://example.com/abc"}`
	if string(out) != want {
		t.Fatalf("got %s\nwant %s", out, want)
	}
}

func TestBridgeStickerAudioEncryptedRoom(t *testing.T) {
	extra := map[string]any{}
	file := &event.EncryptedFileInfo{URL: "mxc://example.com/enc"}
	audio := testStickerAudio()
	audio.Seconds = nil
	bridgeStickerAudio(context.Background(), audio, extra, okDownload,
		func(ctx context.Context, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
			return "", file, nil
		})
	content, ok := extra[StickerAudioField].(map[string]any)
	if !ok {
		t.Fatal("sticker audio not set")
	}
	if content["file"] != file {
		t.Fatal("expected encrypted file")
	}
	if _, hasURL := content["url"]; hasURL {
		t.Fatal("url and file must not both be set")
	}
	if _, hasDuration := content["info"].(map[string]any)["duration"]; hasDuration {
		t.Fatal("duration must be omitted when zero")
	}
}

func TestBridgeStickerAudioFailuresLeaveStickerSilent(t *testing.T) {
	failUpload := func(ctx context.Context, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
		return "", nil, errors.New("upload failed")
	}
	failDownload := func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
		return nil, whatsmeow.ErrMediaDownloadFailedWith404
	}
	noPath := testStickerAudio()
	noPath.DirectPath = nil
	cases := map[string]func(map[string]any){
		"download": func(extra map[string]any) {
			bridgeStickerAudio(context.Background(), testStickerAudio(), extra, failDownload, failUpload)
		},
		"upload": func(extra map[string]any) {
			bridgeStickerAudio(context.Background(), testStickerAudio(), extra, okDownload, failUpload)
		},
		"no direct path": func(extra map[string]any) {
			bridgeStickerAudio(context.Background(), noPath, extra, okDownload, failUpload)
		},
	}
	for name, run := range cases {
		extra := map[string]any{"info": map[string]any{}}
		run(extra)
		if _, ok := extra[StickerAudioField]; ok {
			t.Errorf("%s: sticker audio set despite failure", name)
		}
		if len(extra) != 1 {
			t.Errorf("%s: extra modified: %v", name, extra)
		}
	}
}
