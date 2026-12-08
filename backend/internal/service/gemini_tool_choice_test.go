package service

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const tcTestClaudeTools = `"tools":[{"name":"record_dump","description":"d","input_schema":{"type":"object","properties":{"note":{"type":"string"}}}},{"name":"get_time","input_schema":{"type":"object","properties":{}}}]`

func claudeToGeminiForTest(t *testing.T, body string) gjson.Result {
	t.Helper()
	out, err := convertClaudeMessagesToGeminiGenerateContent([]byte(body))
	require.NoError(t, err)
	return gjson.ParseBytes(out)
}

func TestConvertClaudeToolChoiceToGemini(t *testing.T) {
	msgs := `"messages":[{"role":"user","content":"hi"}]`

	g := claudeToGeminiForTest(t, `{"model":"m",`+msgs+`,`+tcTestClaudeTools+`,"tool_choice":{"type":"any"}}`)
	require.Equal(t, "ANY", g.Get("toolConfig.functionCallingConfig.mode").String())
	require.False(t, g.Get("toolConfig.functionCallingConfig.allowedFunctionNames").Exists())

	g = claudeToGeminiForTest(t, `{"model":"m",`+msgs+`,`+tcTestClaudeTools+`,"tool_choice":{"type":"tool","name":"record_dump"}}`)
	require.Equal(t, "ANY", g.Get("toolConfig.functionCallingConfig.mode").String())
	require.Equal(t, `["record_dump"]`, g.Get("toolConfig.functionCallingConfig.allowedFunctionNames").Raw)

	for _, body := range []string{
		`{"model":"m",` + msgs + `,` + tcTestClaudeTools + `,"tool_choice":{"type":"auto"}}`,
		`{"model":"m",` + msgs + `,` + tcTestClaudeTools + `,"tool_choice":{"type":"none"}}`,
		`{"model":"m",` + msgs + `,` + tcTestClaudeTools + `}`,
		// 指定的工具没声明：不转（ANY + 不存在的函数名上游会 400）。
		`{"model":"m",` + msgs + `,` + tcTestClaudeTools + `,"tool_choice":{"type":"tool","name":"nope"}}`,
		// 没有函数声明（只有搜索 / 没有工具）：不转。
		`{"model":"m",` + msgs + `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"any"}}`,
		`{"model":"m",` + msgs + `,"tool_choice":{"type":"any"}}`,
	} {
		require.False(t, claudeToGeminiForTest(t, body).Get("toolConfig").Exists(), body)
	}
}

func TestConvertChatDirectToolChoiceToGemini(t *testing.T) {
	conv := func(body string) gjson.Result {
		var req apicompat.ChatCompletionsRequest
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		out, err := convertChatCompletionsToGeminiGenerateContent(&req)
		require.NoError(t, err)
		return gjson.ParseBytes(out)
	}
	tools := `"tools":[{"type":"function","function":{"name":"record_dump","parameters":{"type":"object","properties":{}}}}]`
	msgs := `"messages":[{"role":"user","content":"hi"}]`

	g := conv(`{"model":"m",` + msgs + `,` + tools + `,"tool_choice":"required"}`)
	require.Equal(t, "ANY", g.Get("toolConfig.functionCallingConfig.mode").String())

	g = conv(`{"model":"m",` + msgs + `,` + tools + `,"tool_choice":{"type":"function","function":{"name":"record_dump"}}}`)
	require.Equal(t, `["record_dump"]`, g.Get("toolConfig.functionCallingConfig.allowedFunctionNames").Raw)

	g = conv(`{"model":"m",` + msgs + `,"functions":[{"name":"record_dump","parameters":{"type":"object","properties":{}}}],"function_call":{"name":"record_dump"}}`)
	require.Equal(t, `["record_dump"]`, g.Get("toolConfig.functionCallingConfig.allowedFunctionNames").Raw)

	for _, choice := range []string{`"auto"`, `"none"`, `{"type":"function","function":{"name":"nope"}}`} {
		require.False(t, conv(`{"model":"m",`+msgs+`,`+tools+`,"tool_choice":`+choice+`}`).Get("toolConfig").Exists(), choice)
	}
	require.False(t, conv(`{"model":"m",`+msgs+`,"tool_choice":"required"}`).Get("toolConfig").Exists(), "no functions declared")
}

// 旧链路 chat → Responses → Claude → Gemini：以前 required / 指定函数在这一路上被丢掉。
func TestChatViaResponsesAndClaudeKeepsForcedToolChoice(t *testing.T) {
	for choice, wantAllowed := range map[string]string{
		`"required"`: ``,
		`{"type":"function","function":{"name":"record_dump"}}`: `["record_dump"]`,
	} {
		var cc apicompat.ChatCompletionsRequest
		require.NoError(t, json.Unmarshal([]byte(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"record_dump","parameters":{"type":"object","properties":{"note":{"type":"string"}}}}}],"tool_choice":`+choice+`}`), &cc))
		resp, err := apicompat.ChatCompletionsToResponses(&cc)
		require.NoError(t, err)
		anth, err := apicompat.ResponsesToAnthropicRequest(resp)
		require.NoError(t, err)
		claudeBody, err := json.Marshal(anth)
		require.NoError(t, err)
		g := claudeToGeminiForTest(t, string(claudeBody))
		require.Equal(t, "ANY", g.Get("toolConfig.functionCallingConfig.mode").String(), choice)
		require.Equal(t, wantAllowed, g.Get("toolConfig.functionCallingConfig.allowedFunctionNames").Raw, choice)
	}
}

func TestDropGeminiForcedToolChoiceFor(t *testing.T) {
	req := []byte(`{"contents":[],"tools":[{"functionDeclarations":[{"name":"f"}]},{"googleSearch":{}}],"toolConfig":{"includeServerSideToolInvocations":true,"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f"]}}}`)

	hoyo := &Account{ID: 1142, Extra: map[string]any{AccountRouteMissingCapsExtraKey: []any{RouteCapForcedToolCall}}}
	out := gjson.ParseBytes(dropGeminiForcedToolChoiceFor(hoyo, "gemini-4-hydrogen", req))
	require.False(t, out.Get("toolConfig.functionCallingConfig").Exists())
	require.True(t, out.Get("toolConfig.includeServerSideToolInvocations").Bool(), "other toolConfig fields stay")
	require.Equal(t, 2, len(out.Get("tools").Array()))

	onlyFCC := []byte(`{"contents":[],"tools":[{"functionDeclarations":[{"name":"f"}]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}}`)
	require.False(t, gjson.GetBytes(dropGeminiForcedToolChoiceFor(hoyo, "m", onlyFCC), "toolConfig").Exists(), "empty toolConfig removed")

	vertex := &Account{ID: 1164}
	require.Equal(t, req, dropGeminiForcedToolChoiceFor(vertex, "gemini-4-hydrogen", req))
	require.Equal(t, req, dropGeminiForcedToolChoiceFor(nil, "gemini-4-hydrogen", req))

	scoped := &Account{ID: 9, Extra: map[string]any{AccountRouteMissingCapsExtraKey: "forced_tool_call@gemini-4-neon"}}
	require.Equal(t, req, dropGeminiForcedToolChoiceFor(scoped, "gemini-4-hydrogen", req), "flag scoped to another model")
	require.False(t, gjson.GetBytes(dropGeminiForcedToolChoiceFor(scoped, "gemini-4-neon", req), "toolConfig.functionCallingConfig").Exists())

	auto := []byte(`{"contents":[],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`)
	require.Equal(t, auto, dropGeminiForcedToolChoiceFor(hoyo, "m", auto), "non-forced modes untouched")
}

func TestParseChatRouteRequestLegacyFunctionCall(t *testing.T) {
	require.Equal(t, []string{RouteCapForcedToolCall},
		ParseChatCompletionsRouteRequest([]byte(`{"model":"m","function_call":{"name":"record_dump"}}`), false).Needs)
	require.Empty(t, ParseChatCompletionsRouteRequest([]byte(`{"model":"m","function_call":"auto"}`), false).Needs)
	require.Empty(t, ParseChatCompletionsRouteRequest([]byte(`{"model":"m","tool_choice":"auto","function_call":{"name":"x"}}`), false).Needs,
		"tool_choice wins over the legacy field")
}
