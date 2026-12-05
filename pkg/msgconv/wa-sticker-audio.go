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
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmime"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// StickerAudioField is the unstable content key that carries the audio track of a
// WhatsApp "sticker with sound" on the m.sticker event.
const StickerAudioField = "run.pedro.sticker_audio"

// maxStickerAudioSize caps the in-memory download of a sticker's audio track.
const maxStickerAudioSize = uploadFileThreshold

type stickerAudioDownloadFunc func(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error)
type stickerAudioUploadFunc func(ctx context.Context, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error)

// addStickerAudio downloads the audio track of a sound sticker and adds it to the
// part's extra content. Failures are only logged: the sticker is still bridged silently.
func (mc *MessageConverter) addStickerAudio(ctx context.Context, sticker *waE2E.StickerMessage, part *PreparedMedia) {
	audio := sticker.GetAudioMessage()
	if audio == nil {
		return
	}
	client := getClient(ctx)
	intent := getIntent(ctx)
	var roomID id.RoomID
	if portal := getPortal(ctx); portal != nil {
		roomID = portal.MXID
	}
	bridgeStickerAudio(ctx, audio, part.Extra, client.Download, func(ctx context.Context, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
		return intent.UploadMedia(ctx, roomID, data, fileName, mimeType)
	})
}

func bridgeStickerAudio(
	ctx context.Context,
	audio *waE2E.AudioMessage,
	extra map[string]any,
	download stickerAudioDownloadFunc,
	upload stickerAudioUploadFunc,
) {
	log := zerolog.Ctx(ctx)
	log.Debug().
		Str("audio_mimetype", audio.GetMimetype()).
		Uint32("audio_seconds", audio.GetSeconds()).
		Bool("audio_ptt", audio.GetPTT()).
		Uint64("audio_file_length", audio.GetFileLength()).
		Bool("audio_has_direct_path", audio.GetDirectPath() != "").
		Msg("Sticker has an audio track")
	content, err := reuploadStickerAudio(ctx, audio, download, upload)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to bridge sticker audio, sending sticker without it")
		return
	}
	extra[StickerAudioField] = content
}

func reuploadStickerAudio(
	ctx context.Context,
	audio *waE2E.AudioMessage,
	download stickerAudioDownloadFunc,
	upload stickerAudioUploadFunc,
) (map[string]any, error) {
	if audio.GetDirectPath() == "" {
		return nil, whatsmeow.ErrNoURLPresent
	}
	if audio.GetFileLength() > maxStickerAudioSize {
		return nil, fmt.Errorf("audio too large (%d bytes)", audio.GetFileLength())
	}
	data, err := download(ctx, audio)
	if errors.Is(err, whatsmeow.ErrInvalidMediaSHA256) {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Mismatching sticker audio checksum. Ignoring because WhatsApp seems to ignore them too")
	} else if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("downloaded audio is empty")
	}
	mimeType := audio.GetMimetype()
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	url, file, err := upload(ctx, data, "sticker-audio"+exmime.ExtensionFromMimetype(mimeType), mimeType)
	if err != nil {
		return nil, fmt.Errorf("upload: %w", err)
	}
	info := map[string]any{
		"mimetype": mimeType,
		"size":     len(data),
	}
	if seconds := audio.GetSeconds(); seconds > 0 {
		info["duration"] = int(seconds) * 1000
	}
	content := map[string]any{"info": info}
	if file != nil {
		content["file"] = file
	} else if url != "" {
		content["url"] = url
	} else {
		return nil, errors.New("upload returned neither url nor file")
	}
	return content, nil
}
