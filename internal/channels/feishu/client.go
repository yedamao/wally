package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

func (c *client) sendCard(ctx context.Context, chatID, replyTo, markdown string) error {
	card, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"body": map[string]any{
			"elements": []map[string]any{
				{"tag": "markdown", "content": markdown},
			},
		},
	})
	var endpoint string
	var payload map[string]any
	if replyTo != "" {
		endpoint = c.apiBase + "/open-apis/im/v1/messages/" + url.PathEscape(replyTo) + "/reply"
		payload = map[string]any{
			"msg_type": "interactive",
			"content":  string(card),
		}
	} else {
		endpoint = c.apiBase + "/open-apis/im/v1/messages?receive_id_type=chat_id"
		payload = map[string]any{
			"receive_id": chatID,
			"msg_type":   "interactive",
			"content":    string(card),
		}
	}
	body, _ := json.Marshal(payload)

	for attempt := range 2 {
		tok, err := c.tenantToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		resp, err := c.http.Do(req)
		if err != nil {
			return err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rerr != nil {
			return rerr
		}
		var res struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			if resp.StatusCode >= 400 {
				return &apiError{Status: resp.StatusCode, Message: string(raw)}
			}
			return nil
		}
		if res.Code == 0 {
			return nil
		}
		ae := &apiError{Code: res.Code, Message: res.Msg, Status: resp.StatusCode}
		if ae.tokenExpired() && attempt == 0 {
			continue
		}
		return ae
	}
	return errors.New("feishu: send failed")
}
