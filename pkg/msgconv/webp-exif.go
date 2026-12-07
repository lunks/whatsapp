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
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// waStickerEXIFTag is the TIFF tag ("WA") under which WhatsApp stores its sticker JSON
// (sticker-pack-id, sticker-pack-name, sticker-pack-publisher, emojis, sound-sha256, ...).
const waStickerEXIFTag = 0x5741

const waStickerSoundSHA256Key = "sound-sha256"

const (
	vp8xFlagAnimation = 0x02
	vp8xFlagEXIF      = 0x08
	vp8xFlagAlpha     = 0x10
)

var errInvalidWebP = errors.New("invalid webp")

// stickerPackMeta is the WA sticker JSON written when the WebP has none yet.
type stickerPackMeta struct {
	ID, Name, Publisher string
}

type riffChunk struct {
	fourCC  string
	payload []byte
}

// setWebPStickerSoundHash returns a copy of the WebP with its WhatsApp sticker EXIF JSON
// carrying sound-sha256 = soundHash. An existing WA JSON keeps its other keys (in order);
// otherwise a new one is built from meta. Any other EXIF content is replaced. A simple
// (VP8/VP8L-only) WebP gets a VP8X header, which the EXIF chunk requires.
func setWebPStickerSoundHash(data []byte, soundHash string, meta stickerPackMeta) ([]byte, error) {
	chunks, err := parseWebPChunks(data)
	if err != nil {
		return nil, err
	}
	var exifIdx, vp8xIdx, xmpIdx = -1, -1, -1
	for i, c := range chunks {
		switch c.fourCC {
		case "EXIF":
			if exifIdx < 0 {
				exifIdx = i
			}
		case "VP8X":
			vp8xIdx = i
		case "XMP ":
			if xmpIdx < 0 {
				xmpIdx = i
			}
		}
	}
	var fields []jsonField
	if exifIdx >= 0 {
		if waJSON := findEXIFTag(chunks[exifIdx].payload, waStickerEXIFTag); waJSON != nil {
			fields, _ = parseJSONObjectOrdered(waJSON)
		}
	}
	if fields == nil {
		fields = []jsonField{
			{"sticker-pack-id", meta.ID},
			{"sticker-pack-name", meta.Name},
			{"sticker-pack-publisher", meta.Publisher},
		}
	}
	fields = setJSONField(fields, waStickerSoundSHA256Key, soundHash)
	waJSON, err := marshalWAStickerJSON(fields)
	if err != nil {
		return nil, err
	}
	exif := riffChunk{"EXIF", buildWAStickerEXIF(waJSON)}

	if vp8xIdx < 0 {
		vp8x, err := vp8xForSimpleWebP(chunks)
		if err != nil {
			return nil, err
		}
		chunks = append([]riffChunk{vp8x}, chunks...)
		vp8xIdx = 0
		if exifIdx >= 0 {
			exifIdx++
		}
		if xmpIdx >= 0 {
			xmpIdx++
		}
	}
	if len(chunks[vp8xIdx].payload) != 10 {
		return nil, fmt.Errorf("%w: VP8X chunk is %d bytes", errInvalidWebP, len(chunks[vp8xIdx].payload))
	}
	vp8x := bytes.Clone(chunks[vp8xIdx].payload)
	vp8x[0] |= vp8xFlagEXIF
	chunks[vp8xIdx].payload = vp8x

	out := make([]riffChunk, 0, len(chunks)+1)
	for i, c := range chunks {
		switch {
		case c.fourCC == "EXIF" && i == exifIdx:
			out = append(out, exif)
		case c.fourCC == "EXIF":
			// Drop duplicate EXIF chunks.
		case i == xmpIdx && exifIdx < 0:
			// Spec order: image data, EXIF, XMP, unknown chunks.
			out = append(out, exif, c)
		default:
			out = append(out, c)
		}
	}
	if exifIdx < 0 && xmpIdx < 0 {
		out = append(out, exif)
	}
	return serializeWebP(out), nil
}

func parseWebPChunks(data []byte) ([]riffChunk, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, fmt.Errorf("%w: not a RIFF WEBP file", errInvalidWebP)
	}
	end := 8 + int64(binary.LittleEndian.Uint32(data[4:8]))
	if end > int64(len(data)) {
		return nil, fmt.Errorf("%w: RIFF size %d exceeds file size %d", errInvalidWebP, end, len(data))
	}
	var chunks []riffChunk
	for pos := int64(12); pos < end; {
		if pos+8 > end {
			return nil, fmt.Errorf("%w: truncated chunk header at %d", errInvalidWebP, pos)
		}
		size := int64(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		if pos+8+size > end {
			return nil, fmt.Errorf("%w: chunk %q overruns file", errInvalidWebP, data[pos:pos+4])
		}
		chunks = append(chunks, riffChunk{string(data[pos : pos+4]), data[pos+8 : pos+8+size]})
		pos += 8 + size + size&1
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%w: no chunks", errInvalidWebP)
	}
	return chunks, nil
}

func serializeWebP(chunks []riffChunk) []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	for _, c := range chunks {
		body.WriteString(c.fourCC)
		_ = binary.Write(&body, binary.LittleEndian, uint32(len(c.payload)))
		body.Write(c.payload)
		if len(c.payload)%2 == 1 {
			body.WriteByte(0)
		}
	}
	out := make([]byte, 0, 8+body.Len())
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(body.Len()))
	return append(out, body.Bytes()...)
}

// vp8xForSimpleWebP builds the VP8X chunk for a simple-format WebP, whose only image
// chunk is VP8 (lossy, no alpha) or VP8L (lossless, alpha per its header bit).
func vp8xForSimpleWebP(chunks []riffChunk) (riffChunk, error) {
	var width, height uint32
	var flags byte
	switch img := chunks[0].payload; chunks[0].fourCC {
	case "VP8 ":
		// 3-byte frame tag, start code 9d 01 2a, then 14-bit width and height.
		if len(img) < 10 || img[0]&0x01 != 0 || !bytes.Equal(img[3:6], []byte{0x9d, 0x01, 0x2a}) {
			return riffChunk{}, fmt.Errorf("%w: bad VP8 key frame header", errInvalidWebP)
		}
		width = uint32(binary.LittleEndian.Uint16(img[6:8]) & 0x3fff)
		height = uint32(binary.LittleEndian.Uint16(img[8:10]) & 0x3fff)
	case "VP8L":
		// Signature 0x2f, then 14-bit width-1, 14-bit height-1, 1-bit alpha_is_used.
		if len(img) < 5 || img[0] != 0x2f {
			return riffChunk{}, fmt.Errorf("%w: bad VP8L header", errInvalidWebP)
		}
		bits := binary.LittleEndian.Uint32(img[1:5])
		width = bits&0x3fff + 1
		height = (bits>>14)&0x3fff + 1
		if bits&(1<<28) != 0 {
			flags |= vp8xFlagAlpha
		}
	default:
		return riffChunk{}, fmt.Errorf("%w: no VP8X and first chunk is %q", errInvalidWebP, chunks[0].fourCC)
	}
	if width == 0 || height == 0 {
		return riffChunk{}, fmt.Errorf("%w: zero image size", errInvalidWebP)
	}
	payload := []byte{flags, 0, 0, 0}
	payload = append(payload, byte(width-1), byte((width-1)>>8), byte((width-1)>>16))
	payload = append(payload, byte(height-1), byte((height-1)>>8), byte((height-1)>>16))
	return riffChunk{"VP8X", payload}, nil
}

// buildWAStickerEXIF returns a little-endian TIFF with one IFD0 entry: tag 0x5741, type 7
// (UNDEFINED), the JSON as its value at offset 0x1a. This is the layout WhatsApp writes.
func buildWAStickerEXIF(waJSON []byte) []byte {
	const dataOffset = 8 + 2 + 12 + 4 // header, entry count, one entry, next-IFD offset
	exif := []byte("II*\x00")
	exif = binary.LittleEndian.AppendUint32(exif, 8)
	exif = binary.LittleEndian.AppendUint16(exif, 1)
	exif = binary.LittleEndian.AppendUint16(exif, waStickerEXIFTag)
	exif = binary.LittleEndian.AppendUint16(exif, 7)
	exif = binary.LittleEndian.AppendUint32(exif, uint32(len(waJSON)))
	exif = binary.LittleEndian.AppendUint32(exif, dataOffset)
	exif = binary.LittleEndian.AppendUint32(exif, 0)
	return append(exif, waJSON...)
}

// findEXIFTag returns the value bytes of tag in IFD0 of a TIFF EXIF blob (with or
// without the "Exif\0\0" prefix), or nil if it isn't there or the blob is malformed.
func findEXIFTag(exif []byte, tag uint16) []byte {
	exif = bytes.TrimPrefix(exif, []byte("Exif\x00\x00"))
	if len(exif) < 8 {
		return nil
	}
	var bo binary.ByteOrder
	switch string(exif[0:4]) {
	case "II*\x00":
		bo = binary.LittleEndian
	case "MM\x00*":
		bo = binary.BigEndian
	default:
		return nil
	}
	ifd := int64(bo.Uint32(exif[4:8]))
	if ifd+2 > int64(len(exif)) {
		return nil
	}
	count := int64(bo.Uint16(exif[ifd : ifd+2]))
	for i := int64(0); i < count; i++ {
		e := ifd + 2 + 12*i
		if e+12 > int64(len(exif)) {
			return nil
		}
		if bo.Uint16(exif[e:e+2]) != tag {
			continue
		}
		var unit int64
		switch bo.Uint16(exif[e+2 : e+4]) {
		case 1, 2, 6, 7: // BYTE, ASCII, SBYTE, UNDEFINED
			unit = 1
		default:
			return nil
		}
		n := int64(bo.Uint32(exif[e+4:e+8])) * unit
		if n <= 4 {
			return exif[e+8 : e+8+n]
		}
		off := int64(bo.Uint32(exif[e+8 : e+12]))
		if off+n > int64(len(exif)) {
			return nil
		}
		return exif[off : off+n]
	}
	return nil
}

type jsonField struct {
	Key   string
	Value any
}

// parseJSONObjectOrdered decodes a JSON object keeping key order. Trailing bytes after the
// object (e.g. NUL padding) are ignored.
func parseJSONObjectOrdered(data []byte) ([]jsonField, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	fields := []jsonField{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("non-string key")
		}
		var value any
		if err = dec.Decode(&value); err != nil {
			return nil, err
		}
		fields = append(fields, jsonField{key, value})
	}
	if _, err := dec.Token(); err != nil && err != io.EOF {
		return nil, err
	}
	return fields, nil
}

func setJSONField(fields []jsonField, key string, value any) []jsonField {
	for i := range fields {
		if fields[i].Key == key {
			fields[i].Value = value
			return fields
		}
	}
	return append(fields, jsonField{key, value})
}

// marshalWAStickerJSON writes the fields as a JSON object, escaping "/" as "\/" like
// WhatsApp does. Go's encoder never emits "\/" or a "/" outside a string, so replacing
// every "/" afterwards is exact.
func marshalWAStickerJSON(fields []jsonField) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	encode := func(v any) error {
		if err := enc.Encode(v); err != nil {
			return err
		}
		buf.Truncate(buf.Len() - 1) // Encode appends a newline
		return nil
	}
	buf.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := encode(f.Key); err != nil {
			return nil, err
		}
		buf.WriteByte(':')
		if err := encode(f.Value); err != nil {
			return nil, err
		}
	}
	buf.WriteByte('}')
	return bytes.ReplaceAll(buf.Bytes(), []byte("/"), []byte(`\/`)), nil
}
