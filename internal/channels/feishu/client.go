package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	apiTimeout   = 30 * time.Second
	maxChunkSize = 4000
)

// ErrCredentialsRejected is returned by CheckCredentials when Feishu
// rejects the appId or appSecret.
var ErrCredentialsRejected = errors.New("feishu credentials rejected")

// CheckCredentials verifies cfg.AppID and cfg.AppSecret by requesting a
// tenant_access_token from the Feishu/Lark Open Platform.
func CheckCredentials(ctx context.Context, cfg Config, hc *http.Client) error {
	c := newClient(cfg, hc)
	_, err := c.tenantToken(ctx, true)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.authRejected() {
			return fmt.Errorf("%w: %v", ErrCredentialsRejected, ae)
		}
		return err
	}
	return nil
}

type apiError struct {
	Code    int
	Message string
	Status  int
}

func (e *apiError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("feishu api error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("feishu http %d: %s", e.Status, e.Message)
}

func (e *apiError) authRejected() bool {
	// 10003: invalid app_id, 10014: invalid app_secret, 20001/20002: bad credentials.
	return e.Code == 10003 || e.Code == 10014 || e.Code == 20001 || e.Code == 20002 || e.Status == http.StatusUnauthorized
}

func (e *apiError) tokenExpired() bool {
	return e.Code == 99991663 || e.Code == 99991661
}

type wsClientConfig struct {
	ReconnectCount    int `json:"ReconnectCount"`
	ReconnectInterval int `json:"ReconnectInterval"`
	ReconnectNonce    int `json:"ReconnectNonce"`
	PingInterval      int `json:"PingInterval"`
}

type wsEndpoint struct {
	URL          string         `json:"URL"`
	ClientConfig wsClientConfig `json:"ClientConfig"`
}

type client struct {
	apiBase   string
	appID     string
	appSecret string
	http      *http.Client

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

func newClient(cfg Config, hc *http.Client) *client {
	if hc == nil {
		hc = &http.Client{Timeout: apiTimeout}
	}
	return &client{
		apiBase:   cfg.APIBase,
		appID:     cfg.AppID,
		appSecret: cfg.AppSecret,
		http:      hc,
	}
}

func (c *client) tenantToken(ctx context.Context, forceRefresh bool) (string, error) {
	c.mu.Lock()
	if !forceRefresh && c.token != "" && time.Now().Before(c.expiresAt) {
		tok := c.token
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()

	body, _ := json.Marshal(map[string]string{
		"app_id":     c.appID,
		"app_secret": c.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var res struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int    `json:"expire"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		if resp.StatusCode >= 400 {
			return "", &apiError{Status: resp.StatusCode, Message: string(raw)}
		}
		return "", fmt.Errorf("feishu: decode token response: %w", err)
	}
	if res.Code != 0 || res.TenantAccessToken == "" {
		return "", &apiError{Code: res.Code, Message: res.Msg, Status: resp.StatusCode}
	}
	ttl := time.Duration(res.Expire) * time.Second
	if ttl > 5*time.Minute {
		ttl -= 5 * time.Minute
	} else if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	c.mu.Lock()
	c.token = res.TenantAccessToken
	c.expiresAt = time.Now().Add(ttl)
	c.mu.Unlock()
	return res.TenantAccessToken, nil
}

func (c *client) getWSEndpoint(ctx context.Context) (wsEndpoint, error) {
	body, _ := json.Marshal(map[string]string{
		"AppID":     c.appID,
		"AppSecret": c.appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/callback/ws/endpoint", bytes.NewReader(body))
	if err != nil {
		return wsEndpoint{}, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("locale", "zh")
	resp, err := c.http.Do(req)
	if err != nil {
		return wsEndpoint{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return wsEndpoint{}, err
	}
	var res struct {
		Code int        `json:"code"`
		Msg  string     `json:"msg"`
		Data wsEndpoint `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return wsEndpoint{}, &apiError{Status: resp.StatusCode, Message: string(raw)}
	}
	if res.Code != 0 || res.Data.URL == "" {
		return wsEndpoint{}, &apiError{Code: res.Code, Message: res.Msg, Status: resp.StatusCode}
	}
	return res.Data, nil
}

func (c *client) sendCard(ctx context.Context, chatID, replyTo, markdown string) (string, error) {
	return c.sendCardJSON(ctx, chatID, replyTo, buildCardJSON(markdown, nil, ""))
}

func (c *client) sendCardJSON(ctx context.Context, chatID, replyTo, cardJSON string) (string, error) {
	return c.sendMessage(ctx, chatID, replyTo, "interactive", cardJSON)
}

func (c *client) patchCardJSON(ctx context.Context, messageID, cardJSON string) error {
	endpoint := c.apiBase + "/open-apis/im/v1/messages/" + url.PathEscape(messageID)
	body, _ := json.Marshal(map[string]any{
		"msg_type": "interactive",
		"content":  cardJSON,
	})
	_, err := c.doAuthedJSON(ctx, http.MethodPatch, endpoint, body)
	return err
}

func (c *client) sendImage(ctx context.Context, chatID, replyTo, imageKey string) error {
	content, _ := json.Marshal(map[string]string{"image_key": imageKey})
	_, err := c.sendMessage(ctx, chatID, replyTo, "image", string(content))
	return err
}

func (c *client) sendFile(ctx context.Context, chatID, replyTo, fileKey string) error {
	content, _ := json.Marshal(map[string]string{"file_key": fileKey})
	_, err := c.sendMessage(ctx, chatID, replyTo, "file", string(content))
	return err
}

func (c *client) sendMessage(ctx context.Context, chatID, replyTo, msgType, content string) (string, error) {
	var endpoint string
	var payload map[string]any
	if replyTo != "" {
		endpoint = c.apiBase + "/open-apis/im/v1/messages/" + url.PathEscape(replyTo) + "/reply"
		payload = map[string]any{
			"msg_type": msgType,
			"content":  content,
		}
	} else {
		endpoint = c.apiBase + "/open-apis/im/v1/messages?receive_id_type=chat_id"
		payload = map[string]any{
			"receive_id": chatID,
			"msg_type":   msgType,
			"content":    content,
		}
	}
	body, _ := json.Marshal(payload)
	raw, err := c.doAuthedJSON(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return "", err
	}
	var res struct {
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &res)
	return res.Data.MessageID, nil
}

// doAuthedJSON executes a JSON request with tenant_access_token auth,
// refreshing the token once if Feishu reports it expired, and returns the
// raw response body on code == 0.
func (c *client) doAuthedJSON(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	for attempt := range 2 {
		tok, err := c.tenantToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		var res struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			if resp.StatusCode >= 400 {
				return nil, &apiError{Status: resp.StatusCode, Message: string(raw)}
			}
			return raw, nil
		}
		if res.Code == 0 {
			return raw, nil
		}
		ae := &apiError{Code: res.Code, Message: res.Msg, Status: resp.StatusCode}
		if ae.tokenExpired() && attempt == 0 {
			continue
		}
		return nil, ae
	}
	return nil, errors.New("feishu: request failed")
}

// downloadResource fetches an inbound image or file attached to messageID
// (GET /open-apis/im/v1/messages/:message_id/resources/:file_key?type=...).
func (c *client) downloadResource(ctx context.Context, messageID, fileKey, resourceType string, maxBytes int64) ([]byte, string, error) {
	endpoint := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/resources/%s?type=%s",
		c.apiBase, url.PathEscape(messageID), url.PathEscape(fileKey), url.QueryEscape(resourceType))
	for attempt := range 2 {
		tok, err := c.tenantToken(ctx, attempt > 0)
		if err != nil {
			return nil, "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, "", err
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		resp.Body.Close()
		if rerr != nil {
			return nil, "", rerr
		}
		if resp.StatusCode >= 400 {
			var res struct {
				Code int    `json:"code"`
				Msg  string `json:"msg"`
			}
			if json.Unmarshal(data, &res) == nil && res.Code != 0 {
				ae := &apiError{Code: res.Code, Message: res.Msg, Status: resp.StatusCode}
				if ae.tokenExpired() && attempt == 0 {
					continue
				}
				return nil, "", ae
			}
			return nil, "", &apiError{Status: resp.StatusCode, Message: string(data)}
		}
		if int64(len(data)) > maxBytes {
			return nil, "", fmt.Errorf("%w (limit %d bytes)", errTooLarge, maxBytes)
		}
		return data, resp.Header.Get("Content-Type"), nil
	}
	return nil, "", errors.New("feishu: resource download failed")
}

// getMessage fetches one message by ID (used to resolve quoted parent_id
// messages).
func (c *client) getMessage(ctx context.Context, messageID string) (msgType, content string, err error) {
	endpoint := c.apiBase + "/open-apis/im/v1/messages/" + url.PathEscape(messageID)
	raw, err := c.doAuthedJSON(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", err
	}
	var res struct {
		Data struct {
			Items []struct {
				MsgType string `json:"msg_type"`
				Body    struct {
					Content string `json:"content"`
				} `json:"body"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", "", err
	}
	if len(res.Data.Items) == 0 {
		return "", "", errors.New("feishu: message not found")
	}
	return res.Data.Items[0].MsgType, res.Data.Items[0].Body.Content, nil
}

// addReaction attaches an emoji reaction (such as "Typing") to messageID
// and returns the reaction_id so it can be removed when the reply is sent.
func (c *client) addReaction(ctx context.Context, messageID, emojiType string) (string, error) {
	endpoint := c.apiBase + "/open-apis/im/v1/messages/" + url.PathEscape(messageID) + "/reactions"
	body, _ := json.Marshal(map[string]any{
		"reaction_type": map[string]string{"emoji_type": emojiType},
	})
	raw, err := c.doAuthedJSON(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return "", err
	}
	var res struct {
		Data struct {
			ReactionID string `json:"reaction_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	return res.Data.ReactionID, nil
}

// deleteReaction removes a reaction previously added by the bot.
func (c *client) deleteReaction(ctx context.Context, messageID, reactionID string) error {
	endpoint := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/reactions/%s",
		c.apiBase, url.PathEscape(messageID), url.PathEscape(reactionID))
	_, err := c.doAuthedJSON(ctx, http.MethodDelete, endpoint, nil)
	return err
}

// uploadImage uploads an image via POST /open-apis/im/v1/images and returns
// its image_key.
func (c *client) uploadImage(ctx context.Context, filename string, data []byte) (string, error) {
	raw, err := c.uploadMultipart(ctx, c.apiBase+"/open-apis/im/v1/images",
		map[string]string{"image_type": "message"}, "image", filename, data)
	if err != nil {
		return "", err
	}
	var res struct {
		Data struct {
			ImageKey string `json:"image_key"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Data.ImageKey == "" {
		return "", errors.New("feishu: upload image returned no image_key")
	}
	return res.Data.ImageKey, nil
}

// uploadFile uploads a file via POST /open-apis/im/v1/files and returns its
// file_key.
func (c *client) uploadFile(ctx context.Context, fileType, filename string, data []byte) (string, error) {
	raw, err := c.uploadMultipart(ctx, c.apiBase+"/open-apis/im/v1/files",
		map[string]string{"file_type": fileType, "file_name": filename}, "file", filename, data)
	if err != nil {
		return "", err
	}
	var res struct {
		Data struct {
			FileKey string `json:"file_key"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Data.FileKey == "" {
		return "", errors.New("feishu: upload file returned no file_key")
	}
	return res.Data.FileKey, nil
}

func (c *client) uploadMultipart(ctx context.Context, endpoint string, fields map[string]string, fileField, filename string, data []byte) ([]byte, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	fw, err := mw.CreateFormFile(fileField, filename)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	contentType := mw.FormDataContentType()
	payload := buf.Bytes()

	for attempt := range 2 {
		tok, err := c.tenantToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", contentType)
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		var res struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			if resp.StatusCode >= 400 {
				return nil, &apiError{Status: resp.StatusCode, Message: string(raw)}
			}
			return raw, nil
		}
		if res.Code == 0 {
			return raw, nil
		}
		ae := &apiError{Code: res.Code, Message: res.Msg, Status: resp.StatusCode}
		if ae.tokenExpired() && attempt == 0 {
			continue
		}
		return nil, ae
	}
	return nil, errors.New("feishu: multipart upload failed")
}
