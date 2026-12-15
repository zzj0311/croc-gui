package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"strconv"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	_ "golang.org/x/image/webp"
)

const (
	previewMB        = 1_000_000
	defaultPreviewMB = 10
	maxPreviewMB     = 50
	previewChunkSize = 512 << 10
	maxPreviewPixels = 32_000_000
)

var (
	errPreviewDenied      = errors.New("this device has not granted you full read access")
	errPreviewUnsupported = errors.New("preview is available for supported images and UTF-8 or UTF-16 text")
	errPreviewTooLarge    = errors.New("this file is too large to preview")
	errPreviewDisabled    = errors.New("file previews are turned off in Settings")
	errPreviewChanged     = errors.New("the file changed while opening the preview")
)

func (cfg settings) previewLimitMB() int {
	if cfg.PreviewLimitMB == nil {
		return defaultPreviewMB
	}
	return min(max(*cfg.PreviewLimitMB, 0), maxPreviewMB)
}

type previewRequest struct {
	File   fileRef `json:"file"`
	Stamp  string  `json:"stamp,omitempty"`
	Offset int64   `json:"offset,omitempty"`
}

type previewInfo struct {
	Stamp string `json:"stamp"`
	Size  int64  `json:"size"`
}

type filePreview struct {
	media string
	data  []byte
}

func previewKey(value any) string {
	data, _ := json.Marshal(value)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func previewFileInfo(file *os.File, info os.FileInfo) (previewInfo, error) {
	if !info.Mode().IsRegular() {
		return previewInfo{}, errors.New("choose a regular file to preview")
	}
	size := info.Size()
	if size < 0 || size >= maxPreviewMB*previewMB {
		return previewInfo{}, errPreviewTooLarge
	}
	identity, err := sourceFileIdentity(file, info)
	if err != nil {
		return previewInfo{}, errPreviewChanged
	}
	return previewInfo{
		Size: size,
		Stamp: previewKey(struct {
			Identity sourceIdentity
			Size     int64
			Mode     os.FileMode
			Modified time.Time
		}{identity, size, info.Mode(), info.ModTime()}),
	}, nil
}

func (m *jobs) previewRead(peer, method string, req previewRequest) (any, error) {
	if !m.store.snapshot().Peers[peer].Read {
		return nil, errPreviewDenied
	}
	if method == "preview-chunk" && (req.Offset < 0 || req.Offset%previewChunkSize != 0 || !validHex(req.Stamp, 64)) {
		return nil, errors.New("invalid preview range")
	}
	file, info, _, err := m.tree.open(req.File)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	current, err := previewFileInfo(file, info)
	if err != nil {
		return nil, err
	}
	if method == "preview-info" {
		if !m.store.snapshot().Peers[peer].Read {
			return nil, errPreviewDenied
		}
		return current, nil
	}
	if req.Stamp != current.Stamp || req.Offset >= current.Size {
		return nil, errPreviewChanged
	}
	dataFile, err := openSourceData(file, info)
	if err != nil {
		return nil, errors.New("could not read preview data")
	}
	file = dataFile
	chunk := make([]byte, min(previewChunkSize, current.Size-req.Offset))
	prefix := chunk[:min(len(chunk), 512)]
	if req.Offset != 0 {
		prefix = make([]byte, min(current.Size, 512))
		if _, err := file.ReadAt(prefix, 0); err != nil {
			return nil, errPreviewChanged
		}
	}
	if _, err := file.ReadAt(chunk, req.Offset); err != nil {
		return nil, errPreviewChanged
	}
	if previewType(prefix, int64(len(prefix)) == current.Size) == "" {
		return nil, errPreviewUnsupported
	}
	after, err := readableFileStat(file)
	if err != nil {
		return nil, errPreviewChanged
	}
	updated, err := previewFileInfo(file, after)
	if err != nil || updated != current {
		return nil, errPreviewChanged
	}
	if !m.store.snapshot().Peers[peer].Read {
		return nil, errPreviewDenied
	}
	return chunk, nil
}

func (m *jobs) previewFor(ctx context.Context, peer string, ref fileRef) (filePreview, error) {
	if m.store.snapshot().previewLimitMB() == 0 {
		return filePreview{}, errPreviewDisabled
	}
	key := previewKey(struct {
		Peer string
		File fileRef
	}{peer, ref})
	result, err := m.previews.fetch(ctx, m.ctx, peer, key, func(ctx context.Context) (filePreview, error) {
		return m.loadPreview(ctx, peer, key, ref)
	})
	if err == nil {
		switch limit := m.store.snapshot().previewLimitMB(); {
		case limit == 0:
			return filePreview{}, errPreviewDisabled
		case len(result.data) >= limit*previewMB:
			return filePreview{}, errPreviewTooLarge
		}
	}
	return result, err
}

func (m *jobs) loadPreview(ctx context.Context, peer, key string, ref fileRef) (filePreview, error) {
	request := previewRequest{File: ref}
	call := func(method string, out any) error {
		timeout, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		err := m.callReadPeer(timeout, peer, method, request, out)
		switch {
		case previewAccessDenied(err):
			return errPreviewDenied
		case err == peerError("unsupported peer operation"):
			return errors.New("update the sharing device to preview files")
		default:
			return err
		}
	}
	var info previewInfo
	if err := call("preview-info", &info); err != nil {
		return filePreview{}, err
	}
	if !validHex(info.Stamp, 64) || info.Size < 0 || info.Size >= maxPreviewMB*previewMB {
		return filePreview{}, errors.New("the device returned an invalid preview size or snapshot")
	}
	limit := m.store.snapshot().previewLimitMB()
	if limit == 0 {
		return filePreview{}, errPreviewDisabled
	}
	if info.Size >= int64(limit)*previewMB {
		return filePreview{}, errPreviewTooLarge
	}
	if result, ok := m.previews.load(key, peer, info, time.Now()); ok {
		return result, ctx.Err()
	}
	data := make([]byte, 0, info.Size)
	request.Stamp = info.Stamp
	for request.Offset < info.Size {
		var chunk []byte
		if err := call("preview-chunk", &chunk); err != nil {
			return filePreview{}, err
		}
		if int64(len(chunk)) != min(previewChunkSize, info.Size-request.Offset) {
			return filePreview{}, errors.New("the device returned an invalid preview chunk")
		}
		data = append(data, chunk...)
		request.Offset += int64(len(chunk))
	}
	request.Stamp, request.Offset = "", 0
	var last previewInfo
	if err := call("preview-info", &last); err != nil {
		return filePreview{}, err
	}
	if last != info {
		return filePreview{}, errPreviewChanged
	}
	media, err := validatePreview(data)
	if err != nil {
		return filePreview{}, err
	}
	result := filePreview{media: media, data: data}
	m.previews.save(ctx, key, peer, info, result, time.Now())
	return result, ctx.Err()
}

func previewAccessDenied(err error) bool {
	return err == peerError(errPreviewDenied.Error()) || err == peerError("full read access was revoked") ||
		err == peerError("device is no longer paired") || err == peerError(errCopyRead.Error()) ||
		err == peerError("the sharing device must grant Full read access")
}

func (m *jobs) callReadPeer(ctx context.Context, peer, method string, in, out any) error {
	err := m.links.call(ctx, peer, method, in, out)
	if previewAccessDenied(err) {
		m.previews.purge(peer)
	}
	return err
}

func (a *api) filePreview(w http.ResponseWriter, r *http.Request) {
	var ref fileRef
	if !decode(w, r, &ref) {
		return
	}
	result, err := a.jobs.previewFor(r.Context(), r.PathValue("id"), ref)
	if err != nil {
		reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", result.media)
	w.Header().Set("Content-Length", strconv.Itoa(len(result.data)))
	_, _ = w.Write(result.data)
}

func previewType(data []byte, complete bool) string {
	switch kind := http.DetectContentType(data); kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return kind
	}
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) {
		if validUTF16Text(data[2:], binary.LittleEndian, complete) {
			return "text/plain; charset=utf-16le"
		}
		return ""
	}
	if bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		if validUTF16Text(data[2:], binary.BigEndian, complete) {
			return "text/plain; charset=utf-16be"
		}
		return ""
	}
	for len(data) != 0 {
		if !complete && !utf8.FullRune(data) {
			break
		}
		ch, size := utf8.DecodeRune(data)
		if ch == utf8.RuneError && size == 1 || !previewTextRune(ch) {
			return ""
		}
		data = data[size:]
	}
	return "text/plain; charset=utf-8"
}

func previewTextRune(ch rune) bool {
	return !unicode.IsControl(ch) || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f'
}

func validUTF16Text(data []byte, order binary.ByteOrder, complete bool) bool {
	for len(data) >= 2 {
		ch := rune(order.Uint16(data))
		data = data[2:]
		if utf16.IsSurrogate(ch) {
			if len(data) < 2 {
				return !complete
			}
			ch = utf16.DecodeRune(ch, rune(order.Uint16(data)))
			data = data[2:]
			if ch == utf8.RuneError {
				return false
			}
		}
		if !previewTextRune(ch) {
			return false
		}
	}
	return !complete || len(data) == 0
}

func validatePreview(data []byte) (string, error) {
	media := previewType(data, true)
	switch media {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		dimensions, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || dimensions.Width < 1 || dimensions.Height < 1 ||
			dimensions.Width > maxPreviewPixels/dimensions.Height {
			return "", errors.New("this image is damaged or its dimensions are too large to preview")
		}
	case "":
		return "", errPreviewUnsupported
	}
	return media, nil
}
