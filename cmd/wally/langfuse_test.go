package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/config"
)

type cliRTFunc func(*http.Request) (*http.Response, error)

func (f cliRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAgentOneShotExportsLangfuseTraces(t *testing.T) {
	e := newTestEnv(t)
	cfg := config.Default()
	cfg.Agents.Defaults.Workspace = e.workspace
	cfg.Langfuse.Enabled = true
	cfg.Langfuse.Host = "https://langfuse.test"
	cfg.Langfuse.PublicKey = "pk-lf-cli"
	cfg.Langfuse.SecretKey = "sk-lf-cli"
	cfg.Langfuse.Environment = "test"
	if err := cfg.Save(e.configPath); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var gotAuth, gotURL string
	var spanNames []string
	httpClient := &http.Client{Transport: cliRTFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []struct {
						Name string `json:"name"`
					} `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotURL = r.URL.String()
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					spanNames = append(spanNames, sp.Name)
				}
			}
		}
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}

	a := e.app(strings.NewReader(""))
	a.langfuseHTTPClient = httpClient
	if code := a.run(context.Background(), []string{"agent", "-m", "hello langfuse"}); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, e.stderr.String())
	}
	if !strings.Contains(e.stdout.String(), "echo: hello langfuse") {
		t.Errorf("stdout = %q", e.stdout.String())
	}

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-cli:sk-lf-cli"))
	if gotURL != "https://langfuse.test/api/public/otel/v1/traces" || gotAuth != wantAuth {
		t.Errorf("langfuse request url=%q auth=%q", gotURL, gotAuth)
	}
	joined := strings.Join(spanNames, ",")
	if !strings.Contains(joined, "wally.turn") || !strings.Contains(joined, "fake.chat") {
		t.Errorf("exported spans = %v, want wally.turn and fake.chat", spanNames)
	}
}

func TestAgentFailsFastWhenLangfuseEnabledWithoutKeys(t *testing.T) {
	e := newTestEnv(t)
	cfg := config.Default()
	cfg.Agents.Defaults.Workspace = e.workspace
	cfg.Langfuse.Enabled = true
	if err := cfg.Save(e.configPath); err != nil {
		t.Fatal(err)
	}
	if code := e.run(t, nil, "agent", "-m", "hi"); code == 0 {
		t.Fatalf("expected non-zero exit when langfuse keys missing")
	}
	if !strings.Contains(e.stderr.String(), "publicKey") {
		t.Errorf("stderr = %q, want publicKey error", e.stderr.String())
	}
}

func TestStatusShowsLangfuseWithoutLeakingKeys(t *testing.T) {
	e := newTestEnv(t)
	cfg := config.Default()
	cfg.Agents.Defaults.Workspace = e.workspace
	cfg.Langfuse.Enabled = true
	cfg.Langfuse.Host = "https://us.cloud.langfuse.com"
	cfg.Langfuse.SecretKey = "sk-lf-file-secret"
	cfg.Langfuse.Environment = "production"
	if err := cfg.Save(e.configPath); err != nil {
		t.Fatal(err)
	}
	e.env["LANGFUSE_PUBLIC_KEY"] = "pk-lf-env-secret"

	if code := e.run(t, nil, "status"); code != 0 {
		t.Fatalf("status exit %d, stderr=%s", code, e.stderr.String())
	}
	out := e.stdout.String()
	for _, want := range []string{
		"Langfuse:",
		"on, host https://us.cloud.langfuse.com, env production",
		"publicKey set (env)",
		"secretKey set (config)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{"pk-lf-env-secret", "sk-lf-file-secret"} {
		if strings.Contains(out, leak) {
			t.Errorf("status leaked %q:\n%s", leak, out)
		}
	}
}

func TestWebStatusReportsLangfuseWithoutLeakingKeys(t *testing.T) {
	cfg := config.Default()
	cfg.Langfuse.Enabled = true
	cfg.Langfuse.PublicKey = "pk-lf-secret"
	cfg.Langfuse.SecretKey = "sk-lf-secret"

	st := webStatus(cfg, time.Now(), func() []string { return nil })()
	if !st.LangfuseEnabled {
		t.Fatal("expected LangfuseEnabled=true")
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"pk-lf-secret", "sk-lf-secret"} {
		if strings.Contains(string(data), leak) {
			t.Errorf("webStatus leaked %q: %s", leak, data)
		}
	}
}
