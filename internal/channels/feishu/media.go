package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yedamao/wally/internal/fsutil"
	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/security"
)

const (
	// MediaDir is the workspace directory where inbound Feishu media and
	// files are saved.
	MediaDir = "media/feishu"
	// maxImageBytes caps an inbound image at what providers inline.
	maxImageBytes = providers.MaxImageBytes
	// maxUploadImageBytes is Feishu's 10 MB limit for /im/v1/images; larger
	// images fall back to /im/v1/files.
	maxUploadImageBytes = 10 << 20
	// maxFileBytes caps inbound and outbound files at Feishu's 30 MB
	// /im/v1/files upload limit.
	maxFileBytes = 30 << 20
	// transcribeTimeout bounds audio transcription for one voice clip.
	transcribeTimeout = 60 * time.Second
	// replyContextMax caps quoted parent message text prepended to a turn.
	replyContextMax = 4000
	// replyFetchTimeout bounds fetching a quoted parent message.
	replyFetchTimeout = 10 * time.Second
	// maxFileExtLen caps extensions extracted from user-provided file names.
	maxFileExtLen = 32
)

var errTooLarge = errors.New("feishu: file too large")

// Transcriber transcribes inbound audio data; name is the saved file's path,
// whose extension identifies the format.
type Transcriber interface {
	Transcribe(ctx context.Context, name string, data []byte) (string, error)
}

var imageExts = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/gif":  ".gif",
	"image/webp": ".webp",
}

var audioExts = map[string]string{
	"audio/ogg":   ".ogg",
	"audio/opus":  ".opus",
	"audio/mpeg":  ".mp3",
	"audio/mp4":   ".m4a",
	"audio/x-m4a": ".m4a",
	"audio/wav":   ".wav",
	"audio/x-wav": ".wav",
	"audio/flac":  ".flac",
}

// resolveInboundMessage extracts text and downloads any inbound image, post
// image, file, audio (with optional transcription), or video attachments into
// the workspace.
func (c *Channel) resolveInboundMessage(ctx context.Context, msgID, msgType, raw string) (text string, media []string) {
	switch msgType {
	case "image":
		var body struct {
			ImageKey string `json:"image_key"`
		}
		if json.Unmarshal([]byte(raw), &body) == nil && body.ImageKey != "" {
			if rel, err := c.downloadInboundImage(ctx, msgID, body.ImageKey); err == nil {
				return "", []string{rel}
			} else {
				c.log.Warn("feishu: download inbound image failed", "message_id", msgID, "image_key", body.ImageKey, "error", err)
			}
		}
		return "[image]", nil

	case "post":
		txt, imgKeys := extractPostContent(raw)
		for _, key := range imgKeys {
			if rel, err := c.downloadInboundImage(ctx, msgID, key); err == nil {
				media = append(media, rel)
			} else {
				c.log.Warn("feishu: download post image failed", "message_id", msgID, "image_key", key, "error", err)
			}
		}
		return txt, media

	case "file":
		var body struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(raw), &body) == nil && body.FileKey != "" {
			if rel, err := c.downloadInboundFile(ctx, msgID, body.FileKey, body.FileName, ""); err == nil {
				return fmt.Sprintf("[file: %s]", rel), nil
			} else {
				c.log.Warn("feishu: download inbound file failed", "message_id", msgID, "file_key", body.FileKey, "error", err)
			}
			if body.FileName != "" {
				return "[file: " + body.FileName + "]", nil
			}
		}
		return "[file]", nil

	case "audio":
		var body struct {
			FileKey string `json:"file_key"`
		}
		if json.Unmarshal([]byte(raw), &body) == nil && body.FileKey != "" {
			rel, data, err := c.downloadInboundAudio(ctx, msgID, body.FileKey)
			if err != nil {
				c.log.Warn("feishu: download inbound audio failed", "message_id", msgID, "file_key", body.FileKey, "error", err)
				return "[audio]", nil
			}
			if c.transcriber != nil && len(data) > 0 {
				tctx, cancel := context.WithTimeout(ctx, transcribeTimeout)
				tr, terr := c.transcriber.Transcribe(tctx, rel, data)
				cancel()
				if terr != nil {
					c.log.Warn("feishu: audio transcription failed", "message_id", msgID, "error", terr)
				} else if tr = strings.TrimSpace(tr); tr != "" {
					return fmt.Sprintf("[voice transcript] %s\n[audio: %s]", tr, rel), nil
				}
			}
			return fmt.Sprintf("[audio: %s]", rel), nil
		}
		return "[audio]", nil

	case "media":
		var body struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(raw), &body) == nil && body.FileKey != "" {
			if rel, err := c.downloadInboundFile(ctx, msgID, body.FileKey, body.FileName, ".mp4"); err == nil {
				return fmt.Sprintf("[video: %s]", rel), nil
			} else {
				c.log.Warn("feishu: download inbound video failed", "message_id", msgID, "file_key", body.FileKey, "error", err)
			}
			if body.FileName != "" {
				return "[video: " + body.FileName + "]", nil
			}
		}
		return "[video]", nil

	default:
		return extractMessageContent(msgType, raw), nil
	}
}

func (c *Channel) downloadInboundImage(ctx context.Context, msgID, imageKey string) (string, error) {
	if c.workspace == "" {
		return "", errors.New("no workspace configured")
	}
	key := sanitizeKey(imageKey)
	if key == "" {
		return "", fmt.Errorf("unusable image_key %q", imageKey)
	}
	dctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	data, ct, err := c.api.downloadResource(dctx, msgID, imageKey, "image", maxImageBytes)
	if err != nil {
		return "", err
	}
	ext := imageExt(ct, data)
	if ext == "" {
		return "", errors.New("unsupported image format")
	}
	rel := path.Join(MediaDir, key+ext)
	if err := fsutil.WriteInRoot(c.workspace, rel, data); err != nil {
		return "", err
	}
	return rel, nil
}

func (c *Channel) downloadInboundFile(ctx context.Context, msgID, fileKey, fileName, fallbackExt string) (string, error) {
	if c.workspace == "" {
		return "", errors.New("no workspace configured")
	}
	key := sanitizeKey(fileKey)
	if key == "" {
		return "", fmt.Errorf("unusable file_key %q", fileKey)
	}
	dctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	data, ct, err := c.api.downloadResource(dctx, msgID, fileKey, "file", maxFileBytes)
	if err != nil {
		return "", err
	}
	ext := safeExt(fileName)
	if ext == "" {
		ext = extFromContentType(ct, data)
	}
	if ext == "" {
		ext = fallbackExt
	}
	rel := path.Join(MediaDir, key+ext)
	if err := fsutil.WriteInRoot(c.workspace, rel, data); err != nil {
		return "", err
	}
	return rel, nil
}

func (c *Channel) downloadInboundAudio(ctx context.Context, msgID, fileKey string) (string, []byte, error) {
	if c.workspace == "" {
		return "", nil, errors.New("no workspace configured")
	}
	key := sanitizeKey(fileKey)
	if key == "" {
		return "", nil, fmt.Errorf("unusable file_key %q", fileKey)
	}
	dctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	data, ct, err := c.api.downloadResource(dctx, msgID, fileKey, "file", maxFileBytes)
	if err != nil {
		return "", nil, err
	}
	ext := audioExt(ct, data)
	rel := path.Join(MediaDir, key+ext)
	if err := fsutil.WriteInRoot(c.workspace, rel, data); err != nil {
		return "", nil, err
	}
	return rel, data, nil
}

// fetchReplyContext fetches a quoted parent message (best-effort) and formats
// it as a leading context block.
func (c *Channel) fetchReplyContext(ctx context.Context, parentID string) string {
	if parentID == "" {
		return ""
	}
	rctx, cancel := context.WithTimeout(ctx, replyFetchTimeout)
	defer cancel()
	msgType, content, err := c.api.getMessage(rctx, parentID)
	if err != nil {
		c.log.Debug("feishu: fetch quoted parent message failed", "parent_id", parentID, "error", err)
		return ""
	}
	quoted := strings.TrimSpace(extractMessageContent(msgType, content))
	if quoted == "" {
		return ""
	}
	if utf8.RuneCountInString(quoted) > replyContextMax {
		runes := []rune(quoted)
		quoted = string(runes[:replyContextMax]) + "…"
	}
	return "[Replying to: " + quoted + "]"
}

// loadOutboundMedia loads a local/workspace file or downloads an SSRF-checked
// http(s) URL for upload to Feishu.
func (c *Channel) loadOutboundMedia(ctx context.Context, ref string) (name string, data []byte, err error) {
	if security.IsHTTPURL(ref) {
		u := strings.TrimSpace(ref)
		data, err = c.ssrf.Download(ctx, u, maxFileBytes)
		if err != nil {
			return "", nil, err
		}
		name = security.URLName(u)
		if name == "" {
			ext := extFromContentType("", data)
			if ext == "" {
				ext = ".bin"
			}
			name = "attachment" + ext
		}
		return name, data, nil
	}
	full := ref
	if !filepath.IsAbs(full) {
		if c.workspace == "" {
			return "", nil, errors.New("feishu: no workspace to resolve relative media path")
		}
		full = filepath.Join(c.workspace, filepath.FromSlash(ref))
	}
	data, err = fsutil.ReadRegularFile(full, maxFileBytes+1)
	if err != nil {
		return "", nil, err
	}
	if len(data) > maxFileBytes {
		return "", nil, fmt.Errorf("%w (limit %d bytes)", errTooLarge, maxFileBytes)
	}
	return filepath.Base(full), data, nil
}

// sendMedia uploads and sends one media/file attachment to a Feishu chat.
func (c *Channel) sendMedia(ctx context.Context, chatID, replyTo, ref string) error {
	name, data, err := c.loadOutboundMedia(ctx, ref)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("feishu: cannot send empty file %q", name)
	}
	if providers.IsImagePath(name) && len(data) <= maxUploadImageBytes {
		imgKey, err := c.api.uploadImage(ctx, name, data)
		if err != nil {
			return err
		}
		return c.api.sendImage(ctx, chatID, replyTo, imgKey)
	}
	fileKey, err := c.api.uploadFile(ctx, feishuFileType(name), name, data)
	if err != nil {
		return err
	}
	return c.api.sendFile(ctx, chatID, replyTo, fileKey)
}

// feishuFileType maps a filename extension to Feishu's /im/v1/files
// file_type enum.
func feishuFileType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".opus":
		return "opus"
	case ".mp4":
		return "mp4"
	case ".pdf":
		return "pdf"
	case ".doc", ".docx":
		return "doc"
	case ".xls", ".xlsx":
		return "xls"
	case ".ppt", ".pptx":
		return "ppt"
	default:
		return "stream"
	}
}

func extractPostContent(raw string) (text string, imageKeys []string) {
	var body struct {
		Title   string `json:"title"`
		Content [][]struct {
			Tag      string `json:"tag"`
			Text     string `json:"text"`
			Href     string `json:"href"`
			ImageKey string `json:"image_key"`
		} `json:"content"`
	}
	if json.Unmarshal([]byte(raw), &body) != nil {
		return "", nil
	}
	var lines []string
	if t := strings.TrimSpace(body.Title); t != "" {
		lines = append(lines, t)
	}
	for _, para := range body.Content {
		var b strings.Builder
		for _, el := range para {
			switch el.Tag {
			case "text", "at":
				b.WriteString(el.Text)
			case "a":
				if el.Href != "" {
					b.WriteString(fmt.Sprintf("[%s](%s)", el.Text, el.Href))
				} else {
					b.WriteString(el.Text)
				}
			case "img":
				if el.ImageKey != "" {
					imageKeys = append(imageKeys, el.ImageKey)
				}
			}
		}
		if line := strings.TrimSpace(b.String()); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), imageKeys
}

func sanitizeKey(k string) string {
	k = strings.TrimSpace(k)
	if k == "" || len(k) > 128 {
		return ""
	}
	var b strings.Builder
	for _, r := range k {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func safeExt(name string) string {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	if ext == "" || len(ext) > maxFileExtLen || strings.ContainsAny(ext, `/\`) {
		return ""
	}
	for _, r := range ext[1:] {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return ""
		}
	}
	return ext
}

func imageExt(contentType string, data []byte) string {
	if mt, _, err := mime.ParseMediaType(contentType); err == nil {
		if ext, ok := imageExts[strings.ToLower(mt)]; ok {
			return ext
		}
	}
	if ext, ok := imageExts[http.DetectContentType(data)]; ok {
		return ext
	}
	return ""
}

func audioExt(contentType string, data []byte) string {
	if mt, _, err := mime.ParseMediaType(contentType); err == nil {
		if ext, ok := audioExts[strings.ToLower(mt)]; ok {
			return ext
		}
	}
	if ext, ok := audioExts[http.DetectContentType(data)]; ok {
		return ext
	}
	return ".opus"
}

func extFromContentType(contentType string, data []byte) string {
	if ext := imageExt(contentType, data); ext != "" {
		return ext
	}
	if mt, _, err := mime.ParseMediaType(contentType); err == nil {
		if ext, ok := audioExts[strings.ToLower(mt)]; ok {
			return ext
		}
		if mt == "application/pdf" {
			return ".pdf"
		}
	}
	if http.DetectContentType(data) == "application/pdf" {
		return ".pdf"
	}
	return ""
}
