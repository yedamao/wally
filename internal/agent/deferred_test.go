package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/tools"
)

type fakeMCPTool struct {
	name   string
	server string
	remote string
	desc   string
	log    *execLog
}

func (f *fakeMCPTool) Name() string        { return f.name }
func (f *fakeMCPTool) Description() string { return f.desc }
func (f *fakeMCPTool) Parameters() map[string]any {
	return tools.Object(map[string]any{"id": tools.String("identifier")}, "id")
}
func (f *fakeMCPTool) ReadOnly() bool        { return true }
func (f *fakeMCPTool) MCPServer() string     { return f.server }
func (f *fakeMCPTool) MCPRemoteName() string { return f.remote }
func (f *fakeMCPTool) Execute(_ context.Context, args json.RawMessage) tools.Result {
	a, _ := tools.DecodeArgs[struct{ ID string }](args)
	if f.log != nil {
		f.log.add(f.name + ":" + a.ID)
	}
	return tools.Text("result:" + f.name + ":" + a.ID)
}

func toolDefNames(defs []providers.ToolDef) []string {
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.Name
	}
	return out
}

func TestRunnerDeferredMCPToolLoading(t *testing.T) {
	log := &execLog{}
	reg := tools.NewRegistry(tools.WithDeferredMCP(tools.DeferredPolicy{
		Mode:      tools.DeferredAuto,
		Threshold: 2,
	}))
	for _, tl := range []tools.Tool{
		&fakeTool{name: "read_file", readOnly: true, log: log},
		&fakeMCPTool{name: "mcp_weapons_lookup_order", server: "weapons", remote: "lookup_order", desc: "[MCP weapons] Look up an order by ID", log: log},
		&fakeMCPTool{name: "mcp_pudding_get_house", server: "pudding", remote: "get_house", desc: "[MCP pudding] Fetch house listing", log: log},
	} {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	prov := &scripted{steps: []step{
		// Iteration 0: model searches for the order tool.
		callTools(call("c1", tools.SearchToolsName, `{"query":"order"}`)),
		// Iteration 1: model invokes the newly activated MCP tool.
		callTools(call("c2", "mcp_weapons_lookup_order", `{"id":"ORD-42"}`)),
		// Iteration 2: final answer.
		reply("Order ORD-42 found."),
	}}

	res, err := NewRunner(prov).Run(context.Background(), RunSpec{
		Messages: []providers.Message{{Role: providers.RoleUser, Content: "Check order ORD-42"}},
		Tools:    reg,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.FinalContent != "Order ORD-42 found." {
		t.Fatalf("FinalContent = %q", res.FinalContent)
	}
	if len(prov.reqs) != 3 {
		t.Fatalf("provider calls = %d, want 3", len(prov.reqs))
	}

	// Iteration 0: only built-in + search_tools (NOT the deferred MCP tools).
	if got := toolDefNames(prov.reqs[0].Tools); !slices.Equal(got, []string{"read_file", tools.SearchToolsName}) {
		t.Fatalf("iter 0 tools = %v, want [read_file search_tools]", got)
	}
	// Iteration 1 & 2: mcp_weapons_lookup_order activated; pudding tool stays deferred.
	wantActivated := []string{"read_file", tools.SearchToolsName, "mcp_weapons_lookup_order"}
	if got := toolDefNames(prov.reqs[1].Tools); !slices.Equal(got, wantActivated) {
		t.Fatalf("iter 1 tools = %v, want %v", got, wantActivated)
	}
	if got := toolDefNames(prov.reqs[2].Tools); !slices.Equal(got, wantActivated) {
		t.Fatalf("iter 2 tools = %v, want %v", got, wantActivated)
	}
	if got := log.get(); !slices.Equal(got, []string{"mcp_weapons_lookup_order:ORD-42"}) {
		t.Fatalf("executed tools = %v", got)
	}
}

func TestRunnerSeedsDeferredToolsFromHistory(t *testing.T) {
	reg := tools.NewRegistry(tools.WithDeferredMCP(tools.DeferredPolicy{Mode: tools.DeferredOn}))
	_ = reg.Register(&fakeTool{name: "read_file", readOnly: true})
	_ = reg.Register(&fakeMCPTool{name: "mcp_weapons_lookup_order", server: "weapons", remote: "lookup_order", desc: "[MCP weapons] Look up order"})
	_ = reg.Register(&fakeMCPTool{name: "mcp_pudding_get_house", server: "pudding", remote: "get_house", desc: "[MCP pudding] Fetch house"})

	prov := &scripted{steps: []step{reply("done")}}
	history := []providers.Message{
		{Role: providers.RoleUser, Content: "check order 1"},
		{Role: providers.RoleAssistant, ToolCalls: []providers.ToolCall{call("old1", "mcp_weapons_lookup_order", `{"id":"1"}`)}},
		{Role: providers.RoleTool, ToolCallID: "old1", Name: "mcp_weapons_lookup_order", Content: "result"},
		{Role: providers.RoleAssistant, Content: "Order 1 is ready."},
		{Role: providers.RoleUser, Content: "Thanks"},
	}

	if _, err := NewRunner(prov).Run(context.Background(), RunSpec{Messages: history, Tools: reg}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{"read_file", tools.SearchToolsName, "mcp_weapons_lookup_order"}
	if got := toolDefNames(prov.reqs[0].Tools); !slices.Equal(got, want) {
		t.Fatalf("iter 0 tools = %v, want %v", got, want)
	}
}

func TestContextBuilderIncludesDeferredToolsSummary(t *testing.T) {
	reg := tools.NewRegistry(tools.WithDeferredMCP(tools.DeferredPolicy{Mode: tools.DeferredOn}))
	_ = reg.Register(&fakeMCPTool{name: "mcp_weapons_a", server: "weapons", remote: "a", desc: "[MCP weapons] a"})
	_ = reg.Register(&fakeMCPTool{name: "mcp_pudding_b", server: "pudding", remote: "b", desc: "[MCP pudding] b"})

	cb := NewContextBuilder(t.TempDir()).WithDeferredTools(reg.DeferredSummary)
	prompt := cb.SystemPrompt("feishu")
	for _, want := range []string{"# Deferred MCP Tools", "2 MCP tools across 2 servers", "- pudding (1 tool)", "- weapons (1 tool)", "`search_tools`"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("system prompt missing %q:\n%s", want, prompt)
		}
	}
}
