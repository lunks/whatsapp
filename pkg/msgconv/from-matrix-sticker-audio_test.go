package msgconv

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// oggPage builds a minimal Ogg page header followed by payload.
func oggPage(granule uint64, payload []byte) []byte {
	page := []byte("OggS\x00\x00")
	page = binary.LittleEndian.AppendUint64(page, granule)
	page = append(page, make([]byte, 13)...) // serial, seq, crc, segment count
	return append(page, payload...)
}

// testOggOpus is a fake Ogg/Opus stream: OpusHead with 312 samples pre-skip, ending at 4.2 s.
func testOggOpus() []byte {
	head := []byte("OpusHead\x01\x01")
	head = binary.LittleEndian.AppendUint16(head, 312)
	head = append(head, make([]byte, 7)...)
	data := oggPage(0, head)
	data = append(data, oggPage(0, []byte("OpusTags"))...)
	return append(data, oggPage(312+48000*42/10, []byte{0xfc, 0xff})...)
}

var testUploadResponse = whatsmeow.UploadResponse{
	URL:           "https://mmg.whatsapp.net/v/t62.7114-24/x.enc",
	DirectPath:    "/v/t62.7114-24/x.enc",
	MediaKey:      []byte("key"),
	FileEncSHA256: []byte("encsha"),
	FileSHA256:    []byte("sha"),
	FileLength:    77,
}

type fakeStickerAudioDeps struct {
	downloadURI  id.ContentURIString
	downloadFile *event.EncryptedFileInfo
	downloaded   []byte
	downloadErr  error
	converted    bool
	convertErr   error
	uploaded     []byte
	uploadErr    error
}

func (f *fakeStickerAudioDeps) deps() outgoingStickerAudioDeps {
	return outgoingStickerAudioDeps{
		download: func(ctx context.Context, uri id.ContentURIString, file *event.EncryptedFileInfo) ([]byte, error) {
			f.downloadURI, f.downloadFile = uri, file
			return f.downloaded, f.downloadErr
		},
		toOggOpus: func(ctx context.Context, data []byte) ([]byte, error) {
			f.converted = true
			if f.convertErr != nil {
				return nil, f.convertErr
			}
			return testOggOpus(), nil
		},
		upload: func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error) {
			f.uploaded = data
			return testUploadResponse, f.uploadErr
		},
		now: func() time.Time { return time.Unix(1764900000, 0) },
	}
}

func TestOutgoingStickerAudioPlainURL(t *testing.T) {
	f := &fakeStickerAudioDeps{downloaded: testOggOpus()}
	sticker := &waE2E.StickerMessage{}
	raw := map[string]any{StickerAudioField: map[string]any{
		"url":  "mxc://example.com/audio",
		"info": map[string]any{"mimetype": "audio/ogg; codecs=opus", "size": 100, "duration": 4500},
	}}
	attachOutgoingStickerAudio(context.Background(), sticker, buildOutgoingStickerAudioFromRaw(context.Background(), raw, f.deps()))
	audio := sticker.GetAudioMessage()
	if audio == nil {
		t.Fatal("audio not attached")
	}
	if f.downloadURI != "mxc://example.com/audio" || f.downloadFile != nil {
		t.Fatalf("unexpected download args %q %v", f.downloadURI, f.downloadFile)
	}
	if f.converted || !bytes.Equal(f.uploaded, testOggOpus()) {
		t.Fatal("ogg/opus must be uploaded as is")
	}
	if audio.GetURL() != testUploadResponse.URL || audio.GetDirectPath() != testUploadResponse.DirectPath ||
		string(audio.GetMediaKey()) != "key" || string(audio.GetFileEncSHA256()) != "encsha" ||
		string(audio.GetFileSHA256()) != "sha" || audio.GetFileLength() != 77 {
		t.Fatalf("upload fields not copied: %v", audio)
	}
	if audio.GetMimetype() != "audio/ogg; codecs=opus" || audio.GetSeconds() != 5 || audio.PTT == nil || audio.GetPTT() ||
		audio.GetMediaKeyTimestamp() != 1764900000 {
		t.Fatalf("unexpected audio metadata: %v", audio)
	}
}

func TestOutgoingStickerAudioEncryptedFile(t *testing.T) {
	f := &fakeStickerAudioDeps{downloaded: testOggOpus()}
	sticker := &waE2E.StickerMessage{}
	raw := map[string]any{StickerAudioField: map[string]any{
		"file": map[string]any{
			"url": "mxc://example.com/enc", "v": "v2",
			"key":    map[string]any{"kty": "oct", "alg": "A256CTR", "ext": true, "key_ops": []string{"encrypt", "decrypt"}, "k": "AAAA"},
			"iv":     "AAAAAAAAAAAAAAAAAAAAAA",
			"hashes": map[string]any{"sha256": "AAAA"},
		},
		"info": map[string]any{"mimetype": "audio/ogg"},
	}}
	attachOutgoingStickerAudio(context.Background(), sticker, buildOutgoingStickerAudioFromRaw(context.Background(), raw, f.deps()))
	if f.downloadFile == nil || f.downloadURI != "mxc://example.com/enc" {
		t.Fatalf("encrypted file not passed to download: %q %v", f.downloadURI, f.downloadFile)
	}
	// No info.duration: seconds come from the Ogg granule position (4.2 s → 5).
	if sticker.GetAudioMessage().GetSeconds() != 5 {
		t.Fatalf("got %d seconds, want 5", sticker.GetAudioMessage().GetSeconds())
	}
}

func TestOutgoingStickerAudioConvertsNonOpus(t *testing.T) {
	f := &fakeStickerAudioDeps{downloaded: []byte("ID3 fake mp3")}
	sticker := &waE2E.StickerMessage{}
	raw := map[string]any{StickerAudioField: map[string]any{
		"url": "mxc://example.com/mp3", "info": map[string]any{"mimetype": "audio/mpeg", "duration": 2000},
	}}
	attachOutgoingStickerAudio(context.Background(), sticker, buildOutgoingStickerAudioFromRaw(context.Background(), raw, f.deps()))
	if !f.converted || !bytes.Equal(f.uploaded, testOggOpus()) {
		t.Fatal("non-opus audio must be converted before upload")
	}
	if sticker.GetAudioMessage().GetSeconds() != 2 {
		t.Fatalf("got %d seconds, want 2", sticker.GetAudioMessage().GetSeconds())
	}
}

func TestOutgoingStickerAudioFailuresLeaveStickerSilent(t *testing.T) {
	valid := map[string]any{StickerAudioField: map[string]any{"url": "mxc://example.com/a"}}
	cases := map[string]struct {
		raw map[string]any
		f   *fakeStickerAudioDeps
	}{
		"no key":          {map[string]any{}, &fakeStickerAudioDeps{}},
		"not an object":   {map[string]any{StickerAudioField: "mxc://example.com/a"}, &fakeStickerAudioDeps{}},
		"no url or file":  {map[string]any{StickerAudioField: map[string]any{"info": map[string]any{}}}, &fakeStickerAudioDeps{}},
		"too large":       {map[string]any{StickerAudioField: map[string]any{"url": "mxc://example.com/a", "info": map[string]any{"size": maxStickerAudioSize + 1}}}, &fakeStickerAudioDeps{}},
		"download failed": {valid, &fakeStickerAudioDeps{downloadErr: errors.New("404")}},
		"empty download":  {valid, &fakeStickerAudioDeps{downloaded: []byte{}}},
		"convert failed":  {valid, &fakeStickerAudioDeps{downloaded: []byte("RIFF wav"), convertErr: errors.New("no ffmpeg")}},
		"upload failed":   {valid, &fakeStickerAudioDeps{downloaded: testOggOpus(), uploadErr: errors.New("500")}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sticker := &waE2E.StickerMessage{URL: new("https://example.com/sticker")}
			attachOutgoingStickerAudio(context.Background(), sticker, buildOutgoingStickerAudioFromRaw(context.Background(), tc.raw, tc.f.deps()))
			if sticker.GetAudio() != nil {
				t.Fatal("audio must not be attached on failure")
			}
			if sticker.GetURL() == "" {
				t.Fatal("sticker must be left intact")
			}
		})
	}
}

func TestParseMatrixStickerAudioInvalid(t *testing.T) {
	_, err := parseMatrixStickerAudio(map[string]any{"file": map[string]any{"v": "v2"}})
	if !errors.Is(err, errInvalidStickerAudio) {
		t.Fatalf("expected errInvalidStickerAudio, got %v", err)
	}
}

func webpChunk(fourCC string, payload []byte) []byte {
	chunk := append([]byte(fourCC), binary.LittleEndian.AppendUint32(nil, uint32(len(payload)))...)
	chunk = append(chunk, payload...)
	if len(payload)%2 == 1 {
		chunk = append(chunk, 0)
	}
	return chunk
}

func webpFile(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

func TestIsAnimatedWebP(t *testing.T) {
	vp8x := func(flags byte) []byte { return webpChunk("VP8X", []byte{flags, 0, 0, 0, 0xff, 1, 0, 0xff, 1, 0}) }
	cases := map[string]struct {
		data []byte
		want bool
	}{
		"simple lossy":         {webpFile(webpChunk("VP8 ", []byte{1, 2, 3})), false},
		"vp8x static w/ alpha": {webpFile(vp8x(0x10), webpChunk("ALPH", []byte{1}), webpChunk("VP8 ", []byte{1})), false},
		"vp8x animation flag":  {webpFile(vp8x(0x12), webpChunk("ANIM", make([]byte, 6))), true},
		"anim chunk only":      {webpFile(webpChunk("XXXX", []byte{1}), webpChunk("ANMF", []byte{1})), true},
		"png":                  {[]byte("\x89PNG\r\n\x1a\n"), false},
		"truncated":            {[]byte("RIFF\x00\x00\x00\x00WEBPVP8X"), false},
		"bogus chunk size":     {webpFile([]byte("VP8 \xff\xff\xff\x7f")), false},
	}
	for name, tc := range cases {
		if got := isAnimatedWebP(tc.data); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestConvertStickerAudioToOggOpusWithFFmpeg(t *testing.T) {
	if !ffmpeg.Supported() {
		t.Skip("ffmpeg not installed")
	}
	// 1.5 s of 16-bit mono silence at 8 kHz as WAV.
	const rate, samples = 8000, 12000
	wav := []byte("RIFF")
	wav = binary.LittleEndian.AppendUint32(wav, 36+samples*2)
	wav = append(wav, "WAVEfmt "...)
	wav = binary.LittleEndian.AppendUint32(wav, 16)
	wav = binary.LittleEndian.AppendUint16(wav, 1)
	wav = binary.LittleEndian.AppendUint16(wav, 1)
	wav = binary.LittleEndian.AppendUint32(wav, rate)
	wav = binary.LittleEndian.AppendUint32(wav, rate*2)
	wav = binary.LittleEndian.AppendUint16(wav, 2)
	wav = binary.LittleEndian.AppendUint16(wav, 16)
	wav = append(wav, "data"...)
	wav = binary.LittleEndian.AppendUint32(wav, samples*2)
	wav = append(wav, make([]byte, samples*2)...)
	out, err := convertStickerAudioToOggOpus(context.Background(), wav)
	if err != nil {
		t.Fatal(err)
	}
	if !isOggOpus(out) {
		t.Fatal("output is not ogg/opus")
	}
	if secs := oggOpusSeconds(out); secs != 2 {
		t.Fatalf("got %d seconds, want 2", secs)
	}
}
