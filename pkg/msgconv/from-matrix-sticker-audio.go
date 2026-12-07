// mautrix-whatsapp - A Matrix-WhatsApp puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package msgconv

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const stickerAudioMimeType = "audio/ogg; codecs=opus"

var errInvalidStickerAudio = errors.New("invalid " + StickerAudioField + " content")

// matrixStickerAudio is the content of the StickerAudioField key on an outgoing m.sticker.
type matrixStickerAudio struct {
	URL  id.ContentURIString      `json:"url,omitempty"`
	File *event.EncryptedFileInfo `json:"file,omitempty"`
	Info struct {
		MimeType string `json:"mimetype,omitempty"`
		Size     int    `json:"size,omitempty"`
		Duration int    `json:"duration,omitempty"` // milliseconds
	} `json:"info"`
}

type outgoingStickerAudioDeps struct {
	download func(ctx context.Context, uri id.ContentURIString, file *event.EncryptedFileInfo) ([]byte, error)
	// toOggOpus converts arbitrary audio to Ogg/Opus.
	toOggOpus func(ctx context.Context, data []byte) ([]byte, error)
	upload    func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error)
	now       func() time.Time
}

// prepareOutgoingStickerAudio uploads the audio track from the Matrix event for an outgoing
// sticker, before the sticker image itself, so the image can carry the audio's hash. It
// returns nil if there is no audio. Any failure is only logged: the sticker is still sent, silently.
func (mc *MessageConverter) prepareOutgoingStickerAudio(ctx context.Context, raw map[string]any) *waE2E.AudioMessage {
	client := getClient(ctx)
	return buildOutgoingStickerAudioFromRaw(ctx, raw, outgoingStickerAudioDeps{
		download:  mc.Bridge.Bot.DownloadMedia,
		toOggOpus: convertStickerAudioToOggOpus,
		upload: func(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error) {
			return client.Upload(ctx, data, whatsmeow.MediaAudio)
		},
		now: time.Now,
	})
}

// attachOutgoingStickerAudio sets the prepared audio on the outgoing sticker.
func attachOutgoingStickerAudio(ctx context.Context, sticker *waE2E.StickerMessage, audio *waE2E.AudioMessage) {
	if sticker == nil || audio == nil {
		return
	}
	sticker.Audio = &waE2E.StickerMessage_AudioMessage{AudioMessage: audio}
	zerolog.Ctx(ctx).Debug().
		Uint32("audio_seconds", audio.GetSeconds()).
		Uint64("audio_file_length", audio.GetFileLength()).
		Msg("Attached audio to outgoing sticker")
}

// addStickerSoundEXIF writes the WhatsApp sticker EXIF with sound-sha256 (the base64 SHA-256
// of the plaintext audio file, as in AudioMessage.FileSHA256) into the WebP. Phones use it
// to play the animation and the sound in sync. On failure the WebP is returned unchanged.
func addStickerSoundEXIF(ctx context.Context, data []byte, content *event.MessageEventContent, soundSHA256 []byte) []byte {
	log := zerolog.Ctx(ctx)
	soundHash := base64.StdEncoding.EncodeToString(soundSHA256)
	patched, err := setWebPStickerSoundHash(data, soundHash, outgoingStickerPackMeta(content))
	if err != nil {
		log.Warn().Err(err).Msg("Failed to add sound-sha256 EXIF to outgoing sticker, sending it without")
		return data
	}
	log.Debug().
		Str("sound_sha256", soundHash).
		Int("webp_size_before", len(data)).
		Int("webp_size_after", len(patched)).
		Msg("Added sound-sha256 EXIF to outgoing sticker")
	return patched
}

// patchOutgoingWebPSticker sets content.Info.IsAnimated from the WebP in file and, if
// soundSHA256 is set, rewrites the file with the sound-sha256 EXIF, so the upload's hashes
// cover the patched bytes. The file is left seeked to the start.
func patchOutgoingWebPSticker(ctx context.Context, file *os.File, content *event.MessageEventContent, soundSHA256 []byte) error {
	data, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("%w (reading webp sticker): %w", bridgev2.ErrMediaConvertFailed, err)
	}
	content.Info.IsAnimated = isAnimatedWebP(data)
	if len(soundSHA256) > 0 {
		if patched := addStickerSoundEXIF(ctx, data, content, soundSHA256); !bytes.Equal(patched, data) {
			if err = file.Truncate(0); err != nil {
				return fmt.Errorf("%w (truncating webp sticker): %w", bridgev2.ErrMediaConvertFailed, err)
			}
			if _, err = file.WriteAt(patched, 0); err != nil {
				return fmt.Errorf("%w (writing webp sticker): %w", bridgev2.ErrMediaConvertFailed, err)
			}
		}
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("failed to seek file after patching webp sticker: %w", err)
	}
	return nil
}

const defaultOutgoingStickerPackID = "run.pedro.matrix"

// outgoingStickerPackMeta is the WA sticker JSON used when the WebP has none: the original
// WhatsApp pack ID for a bridged WhatsApp sticker, else a fixed ID.
func outgoingStickerPackMeta(content *event.MessageEventContent) stickerPackMeta {
	meta := stickerPackMeta{ID: defaultOutgoingStickerPackID, Name: content.Body}
	if bs := content.GetInfo().BridgedSticker; bs != nil && strings.HasPrefix(bs.PackURL, StickerPackURLPrefix) {
		if packID := strings.TrimPrefix(bs.PackURL, StickerPackURLPrefix); packID != "" {
			meta.ID = packID
		}
	}
	return meta
}

func convertStickerAudioToOggOpus(ctx context.Context, data []byte) ([]byte, error) {
	if !ffmpeg.Supported() {
		return nil, errors.New("ffmpeg is not available")
	}
	// No input mime: the temp input then has no extension, so an Ogg input can't
	// collide with the .opus output path, and ffmpeg probes the format itself.
	return ffmpeg.ConvertBytes(ctx, data, ".opus", nil, []string{
		"-vn", "-map_metadata", "-1",
		"-c:a", "libopus", "-b:a", "64k", "-ac", "1", "-ar", "48000", "-f", "ogg",
	}, "")
}

func buildOutgoingStickerAudioFromRaw(ctx context.Context, raw map[string]any, deps outgoingStickerAudioDeps) *waE2E.AudioMessage {
	rawAudio, ok := raw[StickerAudioField]
	if !ok || rawAudio == nil {
		return nil
	}
	log := zerolog.Ctx(ctx)
	parsed, err := parseMatrixStickerAudio(rawAudio)
	if err != nil {
		log.Warn().Err(err).Msg("Ignoring malformed sticker audio, sending sticker without it")
		return nil
	}
	audio, err := buildOutgoingStickerAudio(ctx, parsed, deps)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to bridge sticker audio, sending sticker without it")
		return nil
	}
	return audio
}

func parseMatrixStickerAudio(rawAudio any) (*matrixStickerAudio, error) {
	data, err := json.Marshal(rawAudio)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidStickerAudio, err)
	}
	var parsed matrixStickerAudio
	if err = json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidStickerAudio, err)
	}
	if parsed.File != nil && parsed.File.URL == "" {
		return nil, fmt.Errorf("%w: file has no url", errInvalidStickerAudio)
	} else if parsed.File == nil && parsed.URL == "" {
		return nil, fmt.Errorf("%w: neither url nor file is set", errInvalidStickerAudio)
	}
	return &parsed, nil
}

func buildOutgoingStickerAudio(ctx context.Context, sa *matrixStickerAudio, deps outgoingStickerAudioDeps) (*waE2E.AudioMessage, error) {
	if sa.Info.Size > maxStickerAudioSize {
		return nil, fmt.Errorf("audio too large (%d bytes)", sa.Info.Size)
	}
	uri := sa.URL
	if sa.File != nil {
		uri = sa.File.URL
	}
	data, err := deps.download(ctx, uri, sa.File)
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	} else if len(data) == 0 {
		return nil, errors.New("downloaded audio is empty")
	} else if len(data) > maxStickerAudioSize {
		return nil, fmt.Errorf("audio too large (%d bytes)", len(data))
	}
	if !isOggOpus(data) {
		zerolog.Ctx(ctx).Debug().Str("audio_mimetype", sa.Info.MimeType).Msg("Converting sticker audio to Ogg/Opus")
		data, err = deps.toOggOpus(ctx, data)
		if err != nil {
			return nil, fmt.Errorf("convert to ogg/opus: %w", err)
		} else if !isOggOpus(data) {
			return nil, errors.New("converted audio is not ogg/opus")
		}
	}
	seconds := uint32((max(sa.Info.Duration, 0) + 999) / 1000)
	if seconds == 0 {
		seconds = oggOpusSeconds(data)
	}
	uploaded, err := deps.upload(ctx, data)
	if err != nil {
		return nil, fmt.Errorf("upload: %w", err)
	}
	return &waE2E.AudioMessage{
		URL:               proto.String(uploaded.URL),
		DirectPath:        proto.String(uploaded.DirectPath),
		MediaKey:          uploaded.MediaKey,
		FileEncSHA256:     uploaded.FileEncSHA256,
		FileSHA256:        uploaded.FileSHA256,
		FileLength:        proto.Uint64(uploaded.FileLength),
		Mimetype:          proto.String(stickerAudioMimeType),
		MediaKeyTimestamp: proto.Int64(deps.now().Unix()),
		Seconds:           proto.Uint32(seconds),
		PTT:               proto.Bool(false),
	}, nil
}

// isOggOpus reports whether data is an Ogg stream whose first packet is an Opus header.
func isOggOpus(data []byte) bool {
	return bytes.HasPrefix(data, []byte("OggS")) && bytes.Contains(data[:min(len(data), 512)], []byte("OpusHead"))
}

// oggOpusSeconds returns the duration of an Ogg/Opus stream rounded up to whole seconds,
// from the granule position of the last page minus the pre-skip. It returns 0 if unknown.
func oggOpusSeconds(data []byte) uint32 {
	last := bytes.LastIndex(data, []byte("OggS"))
	head := bytes.Index(data, []byte("OpusHead"))
	if last < 0 || head < 0 || len(data) < last+14 || len(data) < head+12 || data[last+4] != 0 {
		return 0
	}
	granule := binary.LittleEndian.Uint64(data[last+6 : last+14])
	preSkip := uint64(binary.LittleEndian.Uint16(data[head+10 : head+12]))
	if granule == ^uint64(0) || granule <= preSkip {
		return 0
	}
	const opusRate = 48000
	return uint32((granule - preSkip + opusRate - 1) / opusRate)
}

// isAnimatedWebP reports whether data is an animated WebP (VP8X animation flag or an ANIM chunk).
func isAnimatedWebP(data []byte) bool {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return false
	}
	for pos := 12; pos+8 <= len(data); {
		fourCC := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		switch fourCC {
		case "VP8X":
			if pos+8 < len(data) && data[pos+8]&0x02 != 0 {
				return true
			}
		case "ANIM", "ANMF":
			return true
		}
		if size < 0 || size > len(data) {
			return false
		}
		pos += 8 + size + size&1
	}
	return false
}

func animatedStickerFlag(animated bool) *bool {
	if !animated {
		return nil
	}
	return proto.Bool(true)
}
