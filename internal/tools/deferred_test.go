package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

type stubMCPTool struct {
	name     string
	server   string
	remote   string
	desc     string
	params   map[string]any
	readOnly bool
	calls    int
}

func (s *stubMCPTool) Name() string        { return s.name }
func (s *stubMCPTool) Description() string { return s.desc }
func (s *stubMCPTool) Parameters() map[string]any {
	if s.params != nil {
		return s.params
	}
	return Object(map[string]any{})
}
func (s *stubMCPTool) ReadOnly() bool        { return s.readOnly }
func (s *stubMCPTool) MCPServer() string     { return s.server }
func (s *stubMCPTool) MCPRemoteName() string { return s.remote }
func (s *stubMCPTool) Execute(_ context.Context, _ json.RawMessage) Result {
	s.calls++
	return Text("ok:" + s.name)
}

func defNames(defs []Definition) []string {
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.Name
	}
	return out
}

func TestDeferredModesAndThreshold(t *testing.T) {
	reg := NewRegistry(WithDeferredMCP(DeferredPolicy{Mode: DeferredAuto, Threshold: 3}))
	if err := reg.Register(&fakeTool{name: "read_file"}); err != nil {
		t.Fatal(err)
	}
	// Below threshold (2 < 3): deferred loading stays off.
	for i := 1; i <= 2; i++ {
		if err := reg.Register(&stubMCPTool{
			name:   fmt.Sprintf("mcp_srv_tool_%d", i),
			server: "srv",
			remote: fmt.Sprintf("tool_%d", i),
			desc:   "[MCP srv] helper",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if reg.DeferredActive() {
		t.Fatal("DeferredActive() = true below threshold")
	}
	if got := defNames(reg.ActiveDefinitions(nil)); !slices.Equal(got, []string{"read_file", "mcp_srv_tool_1", "mcp_srv_tool_2"}) {
		t.Fatalf("below-threshold ActiveDefinitions = %v", got)
	}
	if _, ok := reg.Get(SearchToolsName); ok {
		t.Fatal("search_tools should not be exposed below threshold")
	}
	if s := reg.DeferredSummary(); s != "" {
		t.Fatalf("DeferredSummary() = %q, want empty", s)
	}

	// Crossing threshold (3 >= 3): deferred loading activates dynamically.
	if err := reg.Register(&stubMCPTool{
		name:   "mcp_srv_tool_3",
		server: "srv",
		remote: "tool_3",
		desc:   "[MCP srv] helper 3",
	}); err != nil {
		t.Fatal(err)
	}
	if !reg.DeferredActive() {
		t.Fatal("DeferredActive() = false at threshold")
	}
	if got := defNames(reg.ActiveDefinitions(nil)); !slices.Equal(got, []string{"read_file", SearchToolsName}) {
		t.Fatalf("active-deferred initial ActiveDefinitions = %v", got)
	}
	if st, ok := reg.Get(SearchToolsName); !ok || !st.ReadOnly() {
		t.Fatalf("Get(search_tools) = (%v, %t), want read-only tool", st, ok)
	}
	// Definitions() still returns every registered tool.
	if got := defNames(reg.Definitions()); len(got) != 4 {
		t.Fatalf("Definitions() count = %d, want 4", len(got))
	}
	if sum := reg.DeferredSummary(); !strings.Contains(sum, "3 MCP tools across 1 server") || !strings.Contains(sum, "- srv (3 tools)") {
		t.Fatalf("unexpected DeferredSummary:\n%s", sum)
	}

	// Mode off always exposes everything.
	reg.SetDeferredPolicy(DeferredPolicy{Mode: DeferredOff})
	if reg.DeferredActive() {
		t.Fatal("DeferredActive() = true for DeferredOff")
	}
	if got := defNames(reg.ActiveDefinitions(nil)); len(got) != 4 {
		t.Fatalf("DeferredOff ActiveDefinitions = %v", got)
	}

	// Unregistering back to 1 tool + DeferredOn keeps deferred active.
	reg.Unregister("mcp_srv_tool_2", "mcp_srv_tool_3")
	reg.SetDeferredPolicy(DeferredPolicy{Mode: DeferredOn})
	if !reg.DeferredActive() {
		t.Fatal("DeferredActive() = false for DeferredOn with 1 MCP tool")
	}
	// Unregistering the last MCP tool deactivates deferred loading.
	reg.Unregister("mcp_srv_tool_1")
	if reg.DeferredActive() {
		t.Fatal("DeferredActive() = true with 0 MCP tools")
	}
}

func TestSearchToolsActivationAndOrder(t *testing.T) {
	reg := NewRegistry(WithDeferredMCP(DeferredPolicy{Mode: DeferredOn}))
	_ = reg.Register(&fakeTool{name: "exec"})
	_ = reg.Register(&fakeTool{name: "read_file"})
	_ = reg.Register(&stubMCPTool{
		name:   "mcp_pudding-mcp-server_queryHouseDetail",
		server: "pudding-mcp-server",
		remote: "queryHouseDetail",
		desc:   "[MCP pudding-mcp-server] 查询房源详情和小区行情",
		params: Object(map[string]any{"housedel_code": String("房源编码")}, "housedel_code"),
	})
	_ = reg.Register(&stubMCPTool{
		name:   "mcp_weapons_get_weather",
		server: "weapons",
		remote: "get_weather",
		desc:   "[MCP weapons] Fetch current weather forecast by city",
		params: Object(map[string]any{"city": String("City name")}, "city"),
	})
	_ = reg.Register(&stubMCPTool{
		name:   "mcp_weapons_create_calendar_event",
		server: "weapons",
		remote: "create_calendar_event",
		desc:   "[MCP weapons] Schedule a meeting on the calendar",
		params: Object(map[string]any{"title": String("Event title")}, "title"),
	})

	ctx, activated := WithActivatedTools(context.Background())

	// Initial defs: built-ins + search_tools only.
	if got := defNames(reg.ActiveDefinitions(activated)); !slices.Equal(got, []string{"exec", "read_file", SearchToolsName}) {
		t.Fatalf("initial defs = %v", got)
	}

	// Search by English keyword -> activates weather tool only.
	res := reg.Execute(ctx, SearchToolsName, json.RawMessage(`{"query":"weather forecast"}`))
	if res.IsError {
		t.Fatalf("search_tools error: %s", res.Content)
	}
	if !strings.Contains(res.Content, "mcp_weapons_get_weather") || !strings.Contains(res.Content, "[required: city]") {
		t.Fatalf("unexpected search output:\n%s", res.Content)
	}
	if got := defNames(reg.ActiveDefinitions(activated)); !slices.Equal(got, []string{"exec", "read_file", SearchToolsName, "mcp_weapons_get_weather"}) {
		t.Fatalf("defs after weather search = %v", got)
	}

	// Search by CJK keyword -> appends pudding tool AFTER weather tool (append-only prefix!).
	res = reg.Execute(ctx, SearchToolsName, json.RawMessage(`{"query":"房源详情"}`))
	if res.IsError {
		t.Fatalf("CJK search_tools error: %s", res.Content)
	}
	if !strings.Contains(res.Content, "mcp_pudding-mcp-server_queryHouseDetail") {
		t.Fatalf("CJK search output missing expected tool:\n%s", res.Content)
	}
	wantAfter := []string{"exec", "read_file", SearchToolsName, "mcp_weapons_get_weather", "mcp_pudding-mcp-server_queryHouseDetail"}
	if got := defNames(reg.ActiveDefinitions(activated)); !slices.Equal(got, wantAfter) {
		t.Fatalf("defs after CJK search = %v, want %v (append-only order)", got, wantAfter)
	}

	// Search by camelCase tokens ("house detail").
	ctx2, act2 := WithActivatedTools(context.Background())
	res = reg.Execute(ctx2, SearchToolsName, json.RawMessage(`{"query":"house detail"}`))
	if res.IsError || !act2.Has("mcp_pudding-mcp-server_queryHouseDetail") {
		t.Fatalf("camelCase search failed: %s (act=%v)", res.Content, act2.Order())
	}

	// Direct activation via exact remote name + server filter.
	ctx3, act3 := WithActivatedTools(context.Background())
	res = reg.Execute(ctx3, SearchToolsName, json.RawMessage(`{"server":"weapons","names":["create_calendar_event"]}`))
	if res.IsError || !slices.Equal(act3.Order(), []string{"mcp_weapons_create_calendar_event"}) {
		t.Fatalf("names activation failed: %s (act=%v)", res.Content, act3.Order())
	}
}

func TestSearchToolsBrowseModeDoesNotDumpAllSchemas(t *testing.T) {
	reg := NewRegistry(WithDeferredMCP(DeferredPolicy{Mode: DeferredOn}))
	for i := 1; i <= 15; i++ {
		_ = reg.Register(&stubMCPTool{
			name:   fmt.Sprintf("mcp_big_tool_%02d", i),
			server: "big",
			remote: fmt.Sprintf("tool_%02d", i),
			desc:   fmt.Sprintf("[MCP big] action %d", i),
		})
	}
	ctx, activated := WithActivatedTools(context.Background())

	// Query "*" without server returns server overview and activates 0 tools.
	res := reg.Execute(ctx, SearchToolsName, json.RawMessage(`{"query":"*"}`))
	if res.IsError {
		t.Fatalf("browse error: %s", res.Content)
	}
	if !strings.Contains(res.Content, "big (15 tools)") {
		t.Fatalf("browse output missing server summary:\n%s", res.Content)
	}
	if activated.Len() != 0 {
		t.Fatalf("browse activated %d tools, want 0", activated.Len())
	}

	// Browse large server (> default limit 10) lists catalog without activating all 15.
	res = reg.Execute(ctx, SearchToolsName, json.RawMessage(`{"server":"big"}`))
	if res.IsError || !strings.Contains(res.Content, "not yet loaded") {
		t.Fatalf("large server browse output:\n%s", res.Content)
	}
	if activated.Len() != 0 {
		t.Fatalf("large server browse activated %d tools, want 0", activated.Len())
	}
}

func TestDirectMCPCallAutoActivatesTool(t *testing.T) {
	reg := NewRegistry(WithDeferredMCP(DeferredPolicy{Mode: DeferredOn}))
	mcpTool := &stubMCPTool{
		name:   "mcp_srv_ping",
		server: "srv",
		remote: "ping",
		desc:   "[MCP srv] ping",
		params: Object(map[string]any{"host": String("target")}, "host"),
	}
	_ = reg.Register(mcpTool)

	ctx, activated := WithActivatedTools(context.Background())

	// Even when parameter validation fails, calling a deferred MCP tool
	// directly activates it so the next iteration receives its schema.
	res := reg.Execute(ctx, "mcp_srv_ping", json.RawMessage(`{}`))
	if !res.IsError {
		t.Fatal("expected missing required parameter error")
	}
	if !activated.Has("mcp_srv_ping") {
		t.Fatal("expected direct MCP tool call to auto-activate mcp_srv_ping")
	}
	if got := defNames(reg.ActiveDefinitions(activated)); !slices.Equal(got, []string{SearchToolsName, "mcp_srv_ping"}) {
		t.Fatalf("ActiveDefinitions after direct call = %v", got)
	}
}

func TestCloneExceptPreservesDeferredPolicyAndRebindsSearchTools(t *testing.T) {
	reg := NewRegistry(WithDeferredMCP(DeferredPolicy{Mode: DeferredOn}))
	_ = reg.Register(&fakeTool{name: "spawn"})
	_ = reg.Register(&fakeTool{name: "read_file"})
	_ = reg.Register(&stubMCPTool{name: "mcp_srv_alpha", server: "srv", remote: "alpha", desc: "[MCP srv] alpha"})
	_ = reg.Register(&stubMCPTool{name: "mcp_srv_beta", server: "srv", remote: "beta", desc: "[MCP srv] beta"})

	cloned := reg.CloneExcept("spawn", "mcp_srv_beta")
	if !cloned.DeferredActive() {
		t.Fatal("cloned registry should inherit deferred policy")
	}
	ctx, activated := WithActivatedTools(context.Background())
	res := cloned.Execute(ctx, SearchToolsName, json.RawMessage(`{"query":"beta"}`))
	if res.IsError {
		t.Fatalf("search_tools error: %s", res.Content)
	}
	if activated.Has("mcp_srv_beta") {
		t.Fatal("cloned search_tools should not see excluded mcp_srv_beta")
	}

	// Excluding search_tools disables deferred mode on the clone.
	noSearch := reg.CloneExcept(SearchToolsName)
	if noSearch.DeferredActive() {
		t.Fatal("CloneExcept(search_tools) should disable deferred mode")
	}
}

func TestConcurrentSearchToolsActivation(t *testing.T) {
	reg := NewRegistry(WithDeferredMCP(DeferredPolicy{Mode: DeferredOn}))
	for i := 0; i < 10; i++ {
		_ = reg.Register(&stubMCPTool{
			name:     fmt.Sprintf("mcp_srv_item_%d", i),
			server:   "srv",
			remote:   fmt.Sprintf("item_%d", i),
			desc:     fmt.Sprintf("[MCP srv] worker item %d", i),
			readOnly: true,
		})
	}
	ctx, activated := WithActivatedTools(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Go(func() {
			q := fmt.Sprintf(`{"query":"item_%d"}`, i)
			res := reg.Execute(ctx, SearchToolsName, json.RawMessage(q))
			if res.IsError {
				t.Errorf("concurrent search_tools error: %s", res.Content)
			}
			_ = reg.ActiveDefinitions(activated)
		})
	}
	wg.Wait()
	if activated.Len() != 10 {
		t.Fatalf("activated count = %d, want 10", activated.Len())
	}
}
