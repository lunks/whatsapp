package msgconv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"testing"

	"go.mau.fi/whatsmeow"
	"golang.org/x/image/webp"
	"maunium.net/go/mautrix/event"
)

const testSoundHash = "GCNExZIxWhnKNHtqff5TU/NxfXCLellcWaKQ1HzQHBw="

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// checkWebPStructure walks the RIFF chunks strictly and checks the extended-format rules
// this patcher must keep: RIFF size, padding, VP8X first with the EXIF flag, one EXIF
// chunk after the image data. It returns the chunks.
func checkWebPStructure(t *testing.T, data []byte) []riffChunk {
	t.Helper()
	if got := int(binary.LittleEndian.Uint32(data[4:8])); got != len(data)-8 {
		t.Fatalf("RIFF size %d, file is %d bytes", got, len(data))
	}
	chunks, err := parseWebPChunks(data)
	if err != nil {
		t.Fatal(err)
	}
	pos := 12
	for _, c := range chunks {
		pos += 8 + len(c.payload) + len(c.payload)%2
	}
	if pos != len(data) {
		t.Fatalf("chunks end at %d, file is %d bytes", pos, len(data))
	}
	if chunks[0].fourCC != "VP8X" || len(chunks[0].payload) != 10 {
		t.Fatalf("first chunk is %q, want VP8X", chunks[0].fourCC)
	}
	if chunks[0].payload[0]&vp8xFlagEXIF == 0 {
		t.Fatal("VP8X EXIF flag not set")
	}
	exifCount, lastImage, exifAt := 0, -1, -1
	for i, c := range chunks {
		switch c.fourCC {
		case "EXIF":
			exifCount++
			exifAt = i
		case "VP8 ", "VP8L", "ALPH", "ANMF":
			lastImage = i
		}
	}
	if exifCount != 1 || exifAt < lastImage {
		t.Fatalf("want one EXIF after image data, got %d at %d (last image chunk %d)", exifCount, exifAt, lastImage)
	}
	return chunks
}

func waJSONOf(t *testing.T, chunks []riffChunk) []byte {
	t.Helper()
	for _, c := range chunks {
		if c.fourCC == "EXIF" {
			if js := findEXIFTag(c.payload, waStickerEXIFTag); js != nil {
				return js
			}
		}
	}
	t.Fatal("no WA EXIF tag")
	return nil
}

func TestSetWebPStickerSoundHashStatic(t *testing.T) {
	meta := stickerPackMeta{ID: "run.pedro.matrix", Name: "Pedro"}
	for _, tc := range []struct {
		file      string
		wantAlpha bool
	}{
		{"static-lossy.webp", false},         // simple VP8: gets a VP8X
		{"static-lossless-alpha.webp", true}, // simple VP8L with alpha: gets a VP8X with the alpha flag
		{"static-lossy-alpha.webp", true},    // already VP8X + ALPH + VP8
	} {
		t.Run(tc.file, func(t *testing.T) {
			orig := readFixture(t, tc.file)
			out, err := setWebPStickerSoundHash(orig, testSoundHash, meta)
			if err != nil {
				t.Fatal(err)
			}
			chunks := checkWebPStructure(t, out)
			want := `{"sticker-pack-id":"run.pedro.matrix","sticker-pack-name":"Pedro","sticker-pack-publisher":"","sound-sha256":"GCNExZIxWhnKNHtqff5TU\/NxfXCLellcWaKQ1HzQHBw="}`
			if got := string(waJSONOf(t, chunks)); got != want {
				t.Fatalf("WA JSON\n got %s\nwant %s", got, want)
			}
			if gotAlpha := chunks[0].payload[0]&vp8xFlagAlpha != 0; gotAlpha != tc.wantAlpha {
				t.Fatalf("alpha flag %v, want %v", gotAlpha, tc.wantAlpha)
			}
			origImg, err := webp.Decode(bytes.NewReader(orig))
			if err != nil {
				t.Fatal(err)
			}
			img, err := webp.Decode(bytes.NewReader(out))
			if err != nil {
				t.Fatalf("patched webp doesn't decode: %v", err)
			}
			if !reflect.DeepEqual(origImg, img) {
				t.Fatal("decoded pixels changed")
			}
			cfg, err := webp.DecodeConfig(bytes.NewReader(out))
			if err != nil || cfg.Width != origImg.Bounds().Dx() || cfg.Height != origImg.Bounds().Dy() {
				t.Fatalf("VP8X canvas %dx%d (%v), image is %v", cfg.Width, cfg.Height, err, origImg.Bounds())
			}
		})
	}
}

func TestSetWebPStickerSoundHashAnimated(t *testing.T) {
	orig := readFixture(t, "anim.webp")
	out, err := setWebPStickerSoundHash(orig, testSoundHash, stickerPackMeta{ID: "pack", Name: "Pedr"})
	if err != nil {
		t.Fatal(err)
	}
	chunks := checkWebPStructure(t, out)
	origChunks, _ := parseWebPChunks(orig)
	if len(chunks) != len(origChunks)+1 {
		t.Fatalf("got %d chunks, want %d", len(chunks), len(origChunks)+1)
	}
	for i, c := range origChunks[1:] { // everything but VP8X is untouched
		if chunks[i+1].fourCC != c.fourCC || !bytes.Equal(chunks[i+1].payload, c.payload) {
			t.Fatalf("chunk %d (%q) changed", i+1, c.fourCC)
		}
	}
	if chunks[0].payload[0] != origChunks[0].payload[0]|vp8xFlagEXIF || !bytes.Equal(chunks[0].payload[1:], origChunks[0].payload[1:]) {
		t.Fatal("VP8X changed beyond the EXIF flag")
	}
	if !isAnimatedWebP(out) {
		t.Fatal("no longer animated")
	}
	var parsed map[string]string
	if err = json.Unmarshal(waJSONOf(t, chunks), &parsed); err != nil || parsed["sound-sha256"] != testSoundHash || parsed["sticker-pack-id"] != "pack" {
		t.Fatalf("bad WA JSON %v: %v", parsed, err)
	}
	// Patching again replaces the value in place.
	again, err := setWebPStickerSoundHash(out, testSoundHash, stickerPackMeta{ID: "other"})
	if err != nil || !bytes.Equal(again, out) {
		t.Fatalf("second patch not idempotent (%v)", err)
	}
}

func TestSetWebPStickerSoundHashKeepsExistingWAKeys(t *testing.T) {
	// anim-wa-exif.webp carries {"sticker-pack-id":"com.example.pack","sticker-pack-name":"Café \/ pack",
	// "sticker-pack-publisher":"Someone","emojis":["😀"],"sound-sha256":"old"}.
	out, err := setWebPStickerSoundHash(readFixture(t, "anim-wa-exif.webp"), testSoundHash, stickerPackMeta{ID: "unused"})
	if err != nil {
		t.Fatal(err)
	}
	chunks := checkWebPStructure(t, out)
	want := `{"sticker-pack-id":"com.example.pack","sticker-pack-name":"Café \/ pack","sticker-pack-publisher":"Someone","emojis":["😀"],"sound-sha256":"GCNExZIxWhnKNHtqff5TU\/NxfXCLellcWaKQ1HzQHBw="}`
	if got := string(waJSONOf(t, chunks)); got != want {
		t.Fatalf("WA JSON\n got %s\nwant %s", got, want)
	}
}

func TestBuildWAStickerEXIFLayout(t *testing.T) {
	js := []byte(`{"a":"b"}`)
	exif := buildWAStickerEXIF(js)
	want := []byte("II*\x00\x08\x00\x00\x00" + // little-endian TIFF, IFD0 at 8
		"\x01\x00" + // one entry
		"\x41\x57\x07\x00\x09\x00\x00\x00\x1a\x00\x00\x00" + // tag 0x5741, UNDEFINED, 9 bytes at 0x1a
		"\x00\x00\x00\x00") // no next IFD
	if !bytes.Equal(exif, append(want, js...)) {
		t.Fatalf("got % x", exif)
	}
	if !bytes.Equal(findEXIFTag(exif, waStickerEXIFTag), js) {
		t.Fatal("round trip failed")
	}
	// Big-endian with the Exif prefix also parses.
	be := []byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x57\x41\x00\x07\x00\x00\x00\x09\x00\x00\x00\x1a\x00\x00\x00\x00")
	if !bytes.Equal(findEXIFTag(append(be, js...), waStickerEXIFTag), js) {
		t.Fatal("big-endian EXIF not parsed")
	}
}

func TestSetWebPStickerSoundHashOddPadding(t *testing.T) {
	orig := readFixture(t, "static-lossy.webp")
	for _, name := range []string{"P", "Pe"} { // one of these makes the EXIF payload odd-length
		out, err := setWebPStickerSoundHash(orig, testSoundHash, stickerPackMeta{ID: "x", Name: name})
		if err != nil {
			t.Fatal(err)
		}
		checkWebPStructure(t, out)
		if _, err = webp.Decode(bytes.NewReader(out)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSetWebPStickerSoundHashRejectsBadInput(t *testing.T) {
	good := readFixture(t, "anim.webp")
	for name, data := range map[string][]byte{
		"png":             []byte("\x89PNG\r\n\x1a\n0000"),
		"truncated":       good[:len(good)-10],
		"bogus chunk":     webpFile([]byte("VP8 \xff\xff\xff\x7f")),
		"unknown first":   webpFile(webpChunk("XXXX", []byte{1, 2})),
		"bad vp8 header":  webpFile(webpChunk("VP8 ", []byte{1, 2, 3})),
		"bad vp8x length": webpFile(webpChunk("VP8X", []byte{0, 0})),
	} {
		if _, err := setWebPStickerSoundHash(data, testSoundHash, stickerPackMeta{}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
		// The bridge-facing wrapper falls back to the original bytes.
		if got := addStickerSoundEXIF(context.Background(), data, &event.MessageEventContent{}, []byte{1}); !bytes.Equal(got, data) {
			t.Errorf("%s: sticker bytes must be left unchanged on failure", name)
		}
	}
}

// The hash written into the sticker is the uploaded audio's FileSHA256, i.e. the SHA-256
// of the final (converted) plaintext audio.
func TestStickerSoundHashMatchesAudioFileSHA256(t *testing.T) {
	f := &fakeStickerAudioDeps{downloaded: []byte("ID3 fake mp3")}
	deps := f.deps()
	deps.upload = func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error) {
		f.uploaded = data
		sum := sha256.Sum256(data)
		return whatsmeow.UploadResponse{FileSHA256: sum[:], URL: "u", DirectPath: "/d"}, nil
	}
	raw := map[string]any{StickerAudioField: map[string]any{"url": "mxc://example.com/mp3"}}
	audio := buildOutgoingStickerAudioFromRaw(context.Background(), raw, deps)
	if audio == nil {
		t.Fatal("no audio")
	}
	content := &event.MessageEventContent{Body: "Pedro", Info: &event.FileInfo{BridgedSticker: &event.BridgedSticker{
		Network: StickerSourceID, PackURL: StickerPackURLPrefix + "WA-PACK", ID: "x",
	}}}
	out := addStickerSoundEXIF(context.Background(), readFixture(t, "anim.webp"), content, audio.GetFileSHA256())
	var parsed map[string]string
	if err := json.Unmarshal(waJSONOf(t, checkWebPStructure(t, out)), &parsed); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(testOggOpus()) // the converted audio that was uploaded
	if parsed["sound-sha256"] != base64.StdEncoding.EncodeToString(wantSum[:]) {
		t.Fatalf("sound-sha256 %q doesn't match the uploaded audio", parsed["sound-sha256"])
	}
	if parsed["sticker-pack-id"] != "WA-PACK" || parsed["sticker-pack-name"] != "Pedro" {
		t.Fatalf("unexpected pack meta %v", parsed)
	}
}

// The disk-based upload flow patches the temp file in place; the upload then reads (and
// hashes) the patched bytes from the start of the file.
func TestPatchOutgoingWebPStickerFile(t *testing.T) {
	orig := readFixture(t, "anim.webp")
	file, err := os.CreateTemp(t.TempDir(), "sticker-*.webp")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err = file.Write(orig); err != nil {
		t.Fatal(err)
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	content := &event.MessageEventContent{Body: "x", Info: &event.FileInfo{}}
	soundSHA := sha256.Sum256([]byte("sound"))
	if err = patchOutgoingWebPSticker(context.Background(), file, content, soundSHA[:]); err != nil {
		t.Fatal(err)
	}
	if !content.Info.IsAnimated {
		t.Error("IsAnimated not set for animated webp")
	}
	got, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	want := addStickerSoundEXIF(context.Background(), orig, content, soundSHA[:])
	if bytes.Equal(want, orig) || !bytes.Equal(got, want) {
		t.Fatalf("file not rewritten with the patched webp (got %d bytes, want %d)", len(got), len(want))
	}

	// Without a sound hash the file is left untouched.
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if err = patchOutgoingWebPSticker(context.Background(), file, content, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ = io.ReadAll(file); !bytes.Equal(got, want) {
		t.Fatal("file changed without a sound hash")
	}
}
