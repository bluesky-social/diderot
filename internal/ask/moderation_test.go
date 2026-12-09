package ask

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/diderot/internal/authorization"
)

func TestModerationToolAudiencePolicy(t *testing.T) {
	ctx := context.Background()
	require.False(t, askToolAllowed(ctx, authorization.ModerationLookupToolName))
	require.False(t, askToolAllowed(ctx, "example_"+authorization.ModerationLookupToolName))
	require.True(t, askToolAllowed(ctx, "web_search"))

	state := &moderationTurn{}
	reader := context.WithValue(ctx, moderationTurnKey{}, state)
	require.True(t, askToolAllowed(reader, authorization.ModerationLookupToolName))
	require.False(t, askToolAllowed(withCorpusOnly(reader, true), authorization.ModerationLookupToolName))
	require.True(t, askToolAllowed(reader, "web_search"))
	state.protected.Store(true)
	require.True(t, askToolAllowed(reader, authorization.ModerationLookupToolName))
	require.False(t, askToolAllowed(reader, "web_search"))
	require.False(t, askToolAllowed(reader, InvestigateToolName))

	// A forged call is refused before it can mark the session or invoke MCP.
	middleware := newAgenticToolPolicyMiddleware()
	endpoint, err := middleware.WrapInvokableToolCall(ctx, func(context.Context, string, ...tool.Option) (string, error) {
		t.Fatal("unauthorized call reached the tool")
		return "", nil
	}, &adk.ToolContext{Name: authorization.ModerationLookupToolName})
	require.NoError(t, err)
	out, err := endpoint(ctx, `{"endpoint":"events.list","params":{"subject":["did:plc:subject"]}}`)
	require.NoError(t, err)
	require.JSONEq(t, toolAccessDenied, out)

	enhanced, err := middleware.WrapEnhancedInvokableToolCall(ctx, func(context.Context, *schema.ToolArgument, ...tool.Option) (*schema.ToolResult, error) {
		t.Fatal("unauthorized namespaced tool reached the tool")
		return nil, nil
	}, &adk.ToolContext{Name: "example_" + authorization.ModerationLookupToolName})
	require.NoError(t, err)
	result, err := enhanced(ctx, &schema.ToolArgument{})
	require.NoError(t, err)
	require.Len(t, result.Parts, 1)
	require.JSONEq(t, toolAccessDenied, result.Parts[0].Text)
}

func TestModerationConversationRemainsProtected(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	mgr := NewManager(pool, nil)
	session, err := mgr.CreateOwned(ctx, "reader@example.test")
	require.NoError(t, err)
	reader := WithModerationAccess(ctx)
	require.NoError(t, mgr.RecordSessionProvenance(reader, session.ID, AskRunSurfaceHTTP, "model", 0, []string{"public"}))
	state, err := mgr.newModerationTurn(reader, session.ID)
	require.NoError(t, err)
	require.False(t, state.protected.Load())
	require.NoError(t, state.mark(reader))

	owned, err := PersonalSessionOwnedBy(ctx, pool, session.ID, "reader@example.test")
	require.NoError(t, err)
	require.False(t, owned)
	owned, err = PersonalSessionOwnedBy(reader, pool, session.ID, "reader@example.test")
	require.NoError(t, err)
	require.True(t, owned)
	require.Error(t, mgr.RecordSessionProvenance(ctx, session.ID, AskRunSurfaceHTTP, "model", 0, []string{"public"}))
	require.NoError(t, mgr.RecordSessionProvenance(reader, session.ID, AskRunSurfaceHTTP, "model", 0, []string{"public"}))
	_, _, _, err = mgr.InspectWindow(ctx, session.ID, nil, nil)
	require.ErrorIs(t, err, ErrSessionNotFound)
	_, _, _, err = mgr.InspectWindow(reader, session.ID, nil, nil)
	require.NoError(t, err)
	resumed, err := mgr.newModerationTurn(reader, session.ID)
	require.NoError(t, err)
	require.True(t, resumed.protected.Load())
}

func TestAskReadsModerationAndAnswersFromProtectedEvidence(t *testing.T) {
	for _, name := range []string{authorization.ModerationLookupToolName, "example_" + authorization.ModerationLookupToolName} {
		t.Run(name, func(t *testing.T) {
			testAskReadsModerationAndAnswers(t, name)
		})
	}
}

func testAskReadsModerationAndAnswers(t *testing.T, toolName string) {
	t.Helper()
	pool := testPool(t)
	mgr := NewManager(pool, nil)
	ctx := WithModerationAccess(t.Context())
	session, err := mgr.CreateOwned(ctx, "reader@example.test")
	require.NoError(t, err)
	var remoteCalls atomic.Int32
	type input struct {
		Endpoint string              `json:"endpoint"`
		Params   map[string][]string `json:"params,omitempty"`
	}
	arguments := input{Endpoint: "events.list", Params: map[string][]string{
		"subject": {"https://social.example/profile/example.test"}, "types": {"takedown", "reversal"},
	}}
	rawArguments, err := json.Marshal(arguments)
	require.NoError(t, err)
	type output struct {
		Data map[string]any `json:"data"`
	}
	nonDestructive := false
	remote := mcp.NewServer(&mcp.Implementation{Name: "test-moderation", Version: "1"}, nil)
	mcp.AddTool(remote, &mcp.Tool{
		Name: toolName, Description: "Read moderation events for one account.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &nonDestructive},
	}, func(callCtx context.Context, _ *mcp.CallToolRequest, in input) (*mcp.CallToolResult, output, error) {
		remoteCalls.Add(1)
		require.Equal(t, arguments, in)
		var protected bool
		require.NoError(t, pool.QueryRow(callCtx, "SELECT moderation_protected FROM ask_sessions WHERE id = $1", session.ID).Scan(&protected))
		require.True(t, protected, "Ask must protect its conversation before the MCP request")
		return nil, output{Data: map[string]any{"events": []map[string]string{
			{"url": "https://mod.example/events/42", "policy": "spam", "actor": "reviewer.example"},
		}}}, nil
	})
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return remote },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer synthetic-token", r.Header.Get("Authorization"))
		transport.ServeHTTP(w, r)
	}))
	defer server.Close()
	connection, err := ConnectMCPToolServer(ctx, MCPToolServerOptions{
		Name: "moderation", Kind: MCPServerGeneric, Endpoint: server.URL, Token: "synthetic-token", Tools: []string{toolName},
	})
	require.NoError(t, err)
	defer func() { _ = connection.Close() }()

	const answer = "The event records that reviewer.example took down the account on December 1 under the spam policy. [View the moderation event](https://mod.example/events/42)"
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		serialized, err := json.Marshal(body)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			require.Contains(t, string(serialized), toolName)
			require.Contains(t, string(serialized), `"name":"web_search"`)
			writeResponsesFixture(t, w, map[string]any{
				"id": "moderation_read", "object": "response", "created_at": 1, "status": "completed", "model": "test",
				"output": []any{map[string]any{"type": "function_call", "id": "fc_moderation", "call_id": "call_moderation",
					"name": toolName, "arguments": string(rawArguments), "status": "completed"}},
				"usage": responsesUsage(10, 3, 1),
			})
		case 2:
			require.Contains(t, string(serialized), "https://mod.example/events/42")
			require.NotContains(t, string(serialized), `"name":"web_search"`)
			writeRespondFixture(t, w, "moderation_answer", answer)
		default:
			t.Error("unexpected model call")
		}
	}))
	defer model.Close()

	web := &countingWebClient{}
	services := []tool.BaseTool{
		connection.Tools()[0].Tool,
		NewEinoWebSearchTool(fixedWeb(web)).Tool,
	}
	asker := newServiceForTest(t, mgr, model.URL+"/v1", services, time.Now())
	got, err := executeHTTPTestTurn(ctx, asker, session.ID, "Why was https://social.example/profile/example.test taken down?")
	require.NoError(t, err)
	require.Equal(t, answer, got.Reply)
	require.Zero(t, web.calls.Load())
	require.EqualValues(t, 1, remoteCalls.Load())

	_, err = executeHTTPTestTurn(t.Context(), asker, session.ID, "Repeat the reason")
	require.Error(t, err)
	require.EqualValues(t, 2, calls.Load(), "a revoked reader cannot replay moderation history")
}
